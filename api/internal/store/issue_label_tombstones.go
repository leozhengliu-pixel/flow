package store

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

const issueLabelTombstoneSchemaVersion = 51

func (s *SQLiteStore) createIssueLabelTombstoneSchema(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS issue_label_tombstones (
		workspace_key VARCHAR(191) NOT NULL, label_id VARCHAR(191) NOT NULL,
		first_label_value VARCHAR(191) NOT NULL, suggested_field VARCHAR(191) NOT NULL,
		PRIMARY KEY(workspace_key,label_id), UNIQUE(workspace_key,first_label_value), UNIQUE(workspace_key,suggested_field)
	)`)
	return err
}

func (s *SQLiteStore) dropLegacyIssueFirstLiveLabelView(ctx context.Context) {
	lookup := `SELECT 'main.issue_first_live_label' FROM main.sqlite_schema WHERE type='view' AND name='issue_first_live_label'`
	switch s.dialect {
	case "mysql":
		lookup = `SELECT 'issue_first_live_label' FROM information_schema.tables
			WHERE table_schema=DATABASE() AND table_name='issue_first_live_label' AND table_type='VIEW'`
	case "postgres":
		lookup = `SELECT quote_ident(schemaname) || '.issue_first_live_label' FROM pg_catalog.pg_views
			WHERE schemaname=current_schema() AND viewname='issue_first_live_label'`
	}
	var view string
	if err := s.db.QueryRowContext(ctx, lookup).Scan(&view); err == nil {
		// Only unreleased builds used the view. Leave it in place if the
		// database account cannot drop it.
		_, _ = s.db.ExecContext(ctx, "DROP VIEW IF EXISTS "+view)
	}
}

func issueAttributeTable(dialect, field string) string {
	if field != "firstLabel" {
		return "issue_attribute_records"
	}
	// The common case reads the indexed first label. Only issues whose first
	// label is being removed need to consult the original order in the array.
	payload := "COALESCE(i.list_data,i.data)"
	from, id, order := "json_each("+payload+",'$.labels') j", "json_extract(j.value,'$.id')", "j.key"
	labelKey, collation := id, ""
	switch dialect {
	case "mysql":
		from, id, order = `JSON_TABLE(CONVERT(`+payload+` USING utf8mb4),'$.labels[*]' COLUMNS(pos FOR ORDINALITY,label_id VARCHAR(191) PATH '$.id')) j`, "j.label_id", "j.pos"
		// JSON_TABLE's extracted strings and the database's indexed keys
		// need not have the same collation. Give the CASE result an explicit
		// collation and compare extracted label IDs by bytes.
		labelKey = "CAST(" + id + " AS BINARY)"
		collation = " COLLATE utf8mb4_bin"
	case "postgres":
		from, id, order = `jsonb_array_elements(flow_utf8(`+payload+`)::jsonb->'labels') WITH ORDINALITY j(value,pos)`, "j.value->>'id'", "j.pos"
		labelKey = id
	}
	return `(SELECT g.workspace_key,g.issue_id,g.field,
		CASE WHEN t.label_id IS NULL THEN g.value ELSE (
			SELECT ` + id + ` FROM issue_records i CROSS JOIN ` + from + `
			WHERE i.workspace_key=g.workspace_key AND i.id=g.issue_id AND ` + liveIssueLabelSQL("i.workspace_key", labelKey) + `
			ORDER BY ` + order + ` LIMIT 1) END` + collation + ` AS value
		FROM issue_attribute_records g LEFT JOIN issue_label_tombstones t
		ON t.workspace_key=g.workspace_key AND t.first_label_value=g.value WHERE g.field='firstLabel')`
}

func tombstoneIssueLabels(ctx context.Context, tx *sqlTx, workspace string, ids []string) error {
	for start := 0; start < len(ids); start += 100 {
		batch := ids[start:min(start+100, len(ids))]
		args := make([]any, 0, len(batch)*4)
		for _, id := range batch {
			args = append(args, workspace, id, indexKey(id), indexKey("suggestedLabel:"+id))
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO issue_label_tombstones(workspace_key,label_id,first_label_value,suggested_field) VALUES `+
			strings.Repeat("(?,?,?,?),", len(batch)-1)+`(?,?,?,?) ON CONFLICT DO NOTHING`, args...); err != nil {
			return err
		}
	}
	return nil
}

func liveIssueLabelSQL(workspace, label string) string {
	return "NOT EXISTS (SELECT 1 FROM issue_label_tombstones lt WHERE lt.workspace_key=" + workspace + " AND lt.label_id=" + label + ")"
}

const liveIssueLabelRelation = "issue_label_records l WHERE l.workspace_key=i.workspace_key AND l.issue_id=i.id AND " + liveIssueLabelIndexRow

const liveIssueLabelIndexRow = "NOT EXISTS (SELECT 1 FROM issue_label_tombstones lt WHERE lt.workspace_key=l.workspace_key AND lt.label_id=l.label_id)"

const liveSuggestedLabelIndexRow = "NOT EXISTS (SELECT 1 FROM issue_label_tombstones lt WHERE lt.workspace_key=a.workspace_key AND lt.suggested_field=a.field)"

func liveIssueAttribute(field string) string {
	switch {
	case field == "firstLabel":
		return " AND a.value IS NOT NULL"
	case strings.HasPrefix(field, "suggestedLabel:"):
		return " AND " + liveSuggestedLabelIndexRow
	case field == "suggested:label":
		return ` AND EXISTS (SELECT 1 FROM issue_attribute_records h WHERE h.workspace_key=a.workspace_key AND h.issue_id=a.issue_id
			AND h.field LIKE 'suggestedLabel:%' AND h.value='true' AND NOT EXISTS (SELECT 1 FROM issue_label_tombstones lt
			WHERE lt.workspace_key=h.workspace_key AND lt.suggested_field=h.field))`
	}
	return ""
}

func issueLabelIDs(issue domain.Issue, add func(string) error) error {
	for _, label := range issue.Labels {
		if err := add(label.ID); err != nil {
			return err
		}
	}
	for _, id := range issue.SuggestedLabelIDs {
		if err := add(id); err != nil {
			return err
		}
	}
	return nil
}

// A nil ID slice selects the workspace tombstones for a streaming snapshot.
func readIssueLabelTombstones(ctx context.Context, reader metadataReader, workspace string, ids []string, owner *ResourceRead, lock string) (map[string]bool, error) {
	var deleted map[string]bool
	pageSize := 250
	if ids == nil {
		pageSize = 1 // A streaming workspace read uses one statement for its snapshot.
	}
	for start := 0; start < len(ids) || ids == nil && start == 0; start += pageSize {
		where, args := "", []any{workspace}
		if ids != nil {
			clause, values := bindList("label_id", ids[start:min(start+pageSize, len(ids))])
			where, args = " AND "+clause, append(args, values...)
		}
		if owner != nil && owner.store != nil {
			var filter string
			filter, args = owner.store.deliveryOwnerFilter(ctx, workspace, args)
			where += filter
		}
		rows, err := reader.QueryContext(ctx, `SELECT label_id FROM issue_label_tombstones WHERE workspace_key=?`+where+lock, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			if owner != nil {
				err = owner.reserve(ctx, uint64(len(id))*2+128)
				if err != nil {
					break
				}
			}
			if deleted == nil {
				deleted = map[string]bool{}
			}
			deleted[id] = true
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return deleted, nil
}

func hideDeletedIssueLabels(issue domain.Issue, deleted map[string]bool) domain.Issue {
	if len(deleted) == 0 {
		return issue
	}
	removed := func(label domain.IssueLabel) bool { return deleted[label.ID] }
	if slices.ContainsFunc(issue.Labels, removed) {
		issue.Labels = slices.DeleteFunc(slices.Clone(issue.Labels), removed)
	}
	if slices.ContainsFunc(issue.SuggestedLabelIDs, func(id string) bool { return deleted[id] }) {
		issue.SuggestedLabelIDs = slices.DeleteFunc(slices.Clone(issue.SuggestedLabelIDs), func(id string) bool { return deleted[id] })
	}
	return issue
}

func filterDeletedLabelSuggestions(ctx context.Context, reader metadataReader, workspace string, suggestions []domain.IssueSuggestion, owner *ResourceRead) ([]domain.IssueSuggestion, error) {
	ids := []string{}
	for _, suggestion := range suggestions {
		if id := suggestion.SuggestedLabelID; id != "" {
			if err := owner.reserve(ctx, 32); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
	}
	deleted, err := readIssueLabelTombstones(ctx, reader, workspace, ids, owner, "")
	if err != nil || len(deleted) == 0 {
		return suggestions, err
	}
	return slices.DeleteFunc(suggestions, func(item domain.IssueSuggestion) bool { return deleted[item.SuggestedLabelID] }), nil
}

func (s *SQLiteStore) LiveIssueLabelSuggestions(ctx context.Context, workspace string, suggestions []domain.IssueSuggestion) ([]domain.IssueSuggestion, error) {
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	return filterDeletedLabelSuggestions(ctx, s.db, workspace, suggestions, owner)
}

// HideDeletedIssueLabels projects a write receipt against the label directory's
// committed deletions. Write callbacks still need the physical issue preimage.
func (s *SQLiteStore) HideDeletedIssueLabels(ctx context.Context, workspace string, issues []domain.Issue) error {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	return projectLiveIssueLabels(ctx, s.db, workspace, issues, owner)
}

func projectLiveIssueLabels(ctx context.Context, reader metadataReader, workspace string, issues []domain.Issue, owner *ResourceRead) error {
	ids := []string{}
	seen := map[string]bool{}
	for _, issue := range issues {
		if err := issueLabelIDs(issue, func(id string) error {
			if seen[id] {
				return nil
			}
			if owner != nil {
				if err := owner.reserve(ctx, uint64(len(id))*2+128); err != nil {
					return err
				}
			}
			seen[id] = true
			ids = append(ids, id)
			return nil
		}); err != nil {
			return err
		}
	}
	deleted, err := readIssueLabelTombstones(ctx, reader, workspace, ids, owner, "")
	if err != nil || len(deleted) == 0 {
		return err
	}
	// Batch replacements share one label slice, but suggestions belong to each issue.
	var previous, live []domain.IssueLabel
	for i, issue := range issues {
		labels := issue.Labels
		if len(labels) > 0 && len(labels) == len(previous) && cap(labels) == cap(previous) && &labels[0] == &previous[0] {
			issue.Labels = nil
			issues[i] = hideDeletedIssueLabels(issue, deleted)
			issues[i].Labels = live
			continue
		}
		issues[i] = hideDeletedIssueLabels(issue, deleted)
		previous, live = labels, issues[i].Labels
	}
	return nil
}

func rejectDeletedIssueLabelIDs(ctx context.Context, tx *sqlTx, workspace string, ids []string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " ORDER BY " + rowLockOrder(tx.dialect, "label_id") + " FOR SHARE"
	}
	deleted, err := readIssueLabelTombstones(ctx, tx, workspace, ids, nil, lock)
	if err == nil && len(deleted) != 0 {
		return fmt.Errorf("issue label was deleted: %w", ErrConcurrentWrite)
	}
	return err
}

// Existing references can survive a concurrent unrelated edit until their
// batch drains. A new reference must commit before deletion can take the
// label's exclusive lock, or see its tombstone and roll back with the issue.
func checkNewIssueLabelReferences(ctx context.Context, tx *sqlTx, workspace string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if tx.dialect != "sqlite" {
		missing := make([]string, 0, len(ids))
		for start := 0; start < len(ids); start += 250 {
			batch := ids[start:min(start+250, len(ids))]
			clause, args := bindList("record_key", batch)
			live, err := labelReferenceIDs(ctx, tx, `SELECT record_key FROM workspace_metadata_records
				WHERE workspace_key=? AND field='labels' AND `+clause+` ORDER BY `+rowLockOrder(tx.dialect, "record_key")+` FOR SHARE`, append([]any{workspace}, args...)...)
			if err != nil {
				return err
			}
			for _, id := range batch {
				if !slices.Contains(live, id) {
					missing = append(missing, id)
				}
			}
		}
		ids = missing
	}
	return rejectDeletedIssueLabelIDs(ctx, tx, workspace, ids)
}
