package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

func (tx *sqlTx) labelIssueCascadeBatch() int {
	if tx.dialect == "mysql" {
		// Keep the number of equality ranges below MySQL's default index
		// dive limit. Larger lists can be costed as a whole-workspace scan.
		return 192
	}
	return contentRecordWriteBatchSize
}

func (s *SQLiteStore) dropIssueLabelReferences(ctx context.Context, tx *sqlTx, workspace string, ids []string, admit bool) error {
	deleted := make(map[string]bool, len(ids))
	fields := make([]string, len(ids))
	for i, id := range ids {
		deleted[id] = true
		fields[i] = indexKey("suggestedLabel:" + id)
	}
	applied, appliedArgs := bindList("label_id", ids)
	suggested, suggestedArgs := bindList("field", fields)
	appliedTable, suggestedTable := "issue_label_records", "issue_attribute_records"
	if tx.dialect == "mysql" && len(ids) == 1 {
		appliedTable += " FORCE INDEX (issue_labels_label_idx)"
		suggestedTable += " FORCE INDEX (issue_attributes_value_idx)"
	}
	appliedQuery := `SELECT DISTINCT issue_id FROM ` + appliedTable + ` WHERE workspace_key=? AND issue_id>? AND ` + applied + ` ORDER BY issue_id LIMIT ?`
	suggestedQuery := `SELECT DISTINCT issue_id FROM ` + suggestedTable + ` WHERE workspace_key=? AND issue_id>? AND value='true' AND ` + suggested + ` ORDER BY issue_id LIMIT ?`
	// A key outside the first page of either input cannot be in the first
	// page of their union. Avoid sorting all remaining matches on every page.
	query := `SELECT issue_id FROM (` + appliedQuery + `) applied
		UNION SELECT issue_id FROM (` + suggestedQuery + `) suggested ORDER BY issue_id LIMIT ?`
	limit := tx.labelIssueCascadeBatch()
	last := ""
	for {
		args := append([]any{workspace, last}, appliedArgs...)
		args = append(append(args, limit, workspace, last), suggestedArgs...)
		batch, err := labelReferenceIDs(ctx, tx, query, append(args, limit, limit)...)
		if err != nil || len(batch) == 0 {
			return err
		}
		tx.batchIssueJournal = true
		if err := s.dropIssueLabelBatch(ctx, tx, workspace, batch, deleted, ids, fields, admit); err != nil {
			return err
		}
		if len(batch) < limit {
			return nil
		}
		last = batch[len(batch)-1]
	}
}

func labelReferenceIDs(ctx context.Context, tx *sqlTx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

type issueLabelPatch struct {
	id, json           string
	version            int64
	labelsJSON         string
	firstChanged       bool
	first              string
	suggestionsChanged bool
	clearSuggested     bool
	pendingTeam        string
}

func (s *SQLiteStore) dropIssueLabelBatch(ctx context.Context, tx *sqlTx, workspace string, batch []string, deleted map[string]bool, labels, suggested []string, admit bool) error {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	patches, now, err := s.readIssueLabelPatches(ctx, tx, workspace, batch, deleted, owner, admit)
	if err != nil {
		return err
	}
	if err := writeIssueLabelPatches(ctx, tx, workspace, patches, now); err != nil {
		return err
	}
	where, args := bindList("issue_id", batch)
	for _, index := range []struct {
		query, key string
		ids        []string
	}{
		{`DELETE FROM issue_label_records WHERE workspace_key=? AND `, "label_id", labels},
		{`DELETE FROM issue_attribute_records WHERE workspace_key=? AND `, "field", suggested},
	} {
		refs, refArgs := bindList(index.key, index.ids)
		if _, err := tx.ExecContext(ctx, index.query+where+` AND `+refs,
			append(append([]any{workspace}, args...), refArgs...)...); err != nil {
			return err
		}
	}
	return writeIssueLabelAttributes(ctx, tx, workspace, patches, now)
}

func (s *SQLiteStore) readIssueLabelPatches(ctx context.Context, tx *sqlTx, workspace string, batch []string, deleted map[string]bool, owner *ResourceRead, admit bool) ([]issueLabelPatch, time.Time, error) {
	patches := make([]issueLabelPatch, 0, len(batch))
	var fallbackIDs []string
	var now time.Time
	query := func(ids []string, fallback bool) error {
		rows, err := s.lockIssueLabelProjections(ctx, tx, workspace, ids, fallback)
		if err != nil {
			return fmt.Errorf("lock issue label projections: %w", err)
		}
		defer rows.Close()
		if now.IsZero() {
			now = time.Now().UTC()
		}
		for rows.Next() {
			var row issueLabelPatch
			var applied, hints sql.RawBytes
			if tx.dialect == "mysql" && !fallback {
				var raw sql.RawBytes
				if err := rows.Scan(&row.id, &row.version, &raw, &row.pendingTeam); err != nil {
					return err
				}
				if raw == nil {
					fallbackIDs = append(fallbackIDs, row.id)
					continue
				}
				applied, hints, err = s.decodeIssueLabelProjection(ctx, &row, raw, admit)
				if err != nil {
					return err
				}
			} else if err := rows.Scan(&row.id, &row.version, &applied, &hints, &row.pendingTeam); err != nil {
				return err
			}
			if admit {
				if err := owner.reserve(ctx, 6*uint64(len(applied)+len(hints))+2048); err != nil {
					return err
				}
			}
			if row.version == 0 {
				row.version = 1
			}
			if err := row.removeReferences(applied, hints, deleted, now); err != nil {
				return err
			}
			if row.json != "" {
				patches = append(patches, row)
			}
		}
		return rows.Err()
	}
	if err := query(batch, false); err != nil {
		return nil, now, err
	}
	if len(fallbackIDs) != 0 {
		if err := query(fallbackIDs, true); err != nil {
			return nil, now, err
		}
		slices.SortFunc(patches, func(a, b issueLabelPatch) int { return strings.Compare(a.id, b.id) })
	}
	return patches, now, nil
}

func (s *SQLiteStore) decodeIssueLabelProjection(ctx context.Context, row *issueLabelPatch, raw []byte, admit bool) ([]byte, []byte, error) {
	if admit {
		work := &ResourceRead{store: s}
		defer work.Close()
		if err := work.reserve(ctx, 2*uint64(len(raw))); err != nil {
			return nil, nil, err
		}
	}
	var projection struct {
		Labels        json.RawMessage  `json:"labels"`
		Suggestions   json.RawMessage  `json:"suggestedLabelIds"`
		TriagedAt     *json.RawMessage `json:"triagedAt"`
		SuggestionsAt *json.RawMessage `json:"suggestionsGeneratedAt"`
	}
	if err := json.Unmarshal(raw, &projection); err != nil {
		return nil, nil, err
	}
	if projection.TriagedAt != nil || projection.SuggestionsAt != nil {
		row.pendingTeam = ""
	}
	return projection.Labels, projection.Suggestions, nil
}

func (s *SQLiteStore) lockIssueLabelProjections(ctx context.Context, tx *sqlTx, workspace string, ids []string, fallback bool) (*sql.Rows, error) {
	where, args := bindList("id", ids)
	args = append([]any{workspace}, args...)
	if tx.dialect == "mysql" {
		const eligible = `i.state_type='backlog' AND i.archived=0 AND i.creator_id<>''`
		if !fallback {
			// Decode small list projections in Go. Extract only the arrays
			// at SQL for wide and legacy rows to cap the locking read size.
			return tx.QueryContext(ctx, `SELECT i.id,i.version,
				CASE WHEN OCTET_LENGTH(i.list_data)<=8192 THEN i.list_data END,
				CASE WHEN `+eligible+` THEN i.team_id ELSE '' END
				FROM issue_records i FORCE INDEX (PRIMARY)
				WHERE i.workspace_key=? AND `+where+` ORDER BY i.id FOR UPDATE`, args...)
		}
		return tx.QueryContext(ctx, `SELECT i.id,i.version,p.labels,p.hints,
			CASE WHEN `+eligible+` AND p.triaged_at IS NULL AND p.suggestions_at IS NULL THEN i.team_id ELSE '' END
			FROM issue_records i FORCE INDEX (PRIMARY)
			LEFT JOIN JSON_TABLE(CONVERT(COALESCE(i.list_data,i.data) USING utf8mb4),'$' COLUMNS(
				labels JSON PATH '$.labels', hints JSON PATH '$.suggestedLabelIds',
				triaged_at JSON PATH '$.triagedAt', suggestions_at JSON PATH '$.suggestionsGeneratedAt')) p ON TRUE
			WHERE i.workspace_key=? AND `+where+` ORDER BY i.id FOR UPDATE OF i`, args...)
	}
	table, lock := "issue_records", " FOR UPDATE"
	if tx.dialect == "sqlite" {
		lock = ""
	}
	// The list projection carries the same labels and suggestion state
	// without the issue body. Older rows can lack a list projection.
	payload := "COALESCE(list_data,data)"
	applied, hints := s.jsonText(payload, "labels"), s.jsonText(payload, "suggestedLabelIds")
	triaged, generated := s.jsonText(payload, "triagedAt"), s.jsonText(payload, "suggestionsGeneratedAt")
	columns := "id,version," + applied + "," + hints + `,
		CASE WHEN state_type='backlog' AND archived=0 AND creator_id<>'' AND ` + triaged + ` IS NULL AND ` +
		generated + ` IS NULL THEN team_id ELSE '' END`
	return tx.QueryContext(ctx, `SELECT `+columns+` FROM `+table+` WHERE workspace_key=? AND `+where+` ORDER BY id`+lock, args...)
}

func (p *issueLabelPatch) removeReferences(applied, hints []byte, deleted map[string]bool, now time.Time) error {
	var labels []json.RawMessage
	if len(applied) != 0 {
		if err := json.Unmarshal(applied, &labels); err != nil {
			return err
		}
	}
	var previousFirst string
	kept := make([]json.RawMessage, 0, len(labels))
	for i, label := range labels {
		var key struct{ ID string }
		if err := json.Unmarshal(label, &key); err != nil {
			return err
		}
		if i == 0 {
			previousFirst = key.ID
		}
		if !deleted[key.ID] {
			if len(kept) == 0 {
				p.first = key.ID
			}
			kept = append(kept, label)
		}
	}
	var suggestions []string
	if len(hints) != 0 {
		if err := json.Unmarshal(hints, &suggestions); err != nil {
			return err
		}
	}
	previousHints := len(suggestions)
	suggestions = slices.DeleteFunc(suggestions, func(id string) bool { return deleted[id] })
	p.firstChanged = p.first != previousFirst
	p.suggestionsChanged = len(suggestions) != previousHints
	if len(kept) == len(labels) && !p.suggestionsChanged {
		return nil
	}
	patch := map[string]any{"version": p.version + 1, "updatedAt": now}
	if len(kept) != len(labels) {
		raw, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		p.labelsJSON = string(raw)
		patch["labels"] = json.RawMessage(raw)
	}
	if p.suggestionsChanged {
		p.clearSuggested = !slices.ContainsFunc(suggestions, func(id string) bool { return id != "" })
		if len(suggestions) == 0 {
			suggestions = nil // SQL removes the omitted field.
		}
		patch["suggestedLabelIds"] = suggestions
	}
	raw, err := json.Marshal(patch)
	p.json = string(raw)
	return err
}

// Patch the two issue projections in place. Issue bodies and unrelated
// index entries stay in SQL, and each changed issue advances once.
func writeIssueLabelPatches(ctx context.Context, tx *sqlTx, workspace string, patches []issueLabelPatch, now time.Time) error {
	if len(patches) == 0 {
		return nil
	}
	ids := make([]string, 0, len(patches))
	byPatch := make(map[string][]string)
	labelsOnly := tx.dialect == "mysql" && !slices.ContainsFunc(patches, func(p issueLabelPatch) bool {
		return p.suggestionsChanged || p.labelsJSON == ""
	})
	for _, row := range patches {
		ids = append(ids, row.id)
		value := row.json
		if labelsOnly {
			value = row.labelsJSON
		}
		byPatch[value] = append(byPatch[value], row.id)
	}
	// Rows losing their only label often have identical patches. Bind that
	// patch once per projection and only evaluate CASE for distinct results.
	patch := "?"
	var args []any
	if len(byPatch) == 1 {
		for value := range byPatch {
			args = []any{value}
		}
	} else {
		var expr strings.Builder
		expr.WriteString("CASE")
		for _, value := range sortedKeys(byPatch) {
			where, keys := bindList("id", byPatch[value])
			expr.WriteString(" WHEN " + where + " THEN ?")
			args = append(append(args, keys...), value)
		}
		expr.WriteString(" END")
		patch = expr.String()
	}
	apply := func(column string) string {
		switch tx.dialect {
		case "mysql":
			if labelsOnly {
				return "JSON_SET(CONVERT(" + column + " USING utf8mb4),'$.labels',CAST(" + patch + " AS JSON),'$.version',IF(version=0,2,version+1),'$.updatedAt',?)"
			}
			return "JSON_MERGE_PATCH(CONVERT(" + column + " USING utf8mb4)," + patch + ")"
		case "postgres":
			return "convert_to(((flow_utf8(" + column + ")::jsonb || (" + patch + ")::jsonb) - CASE WHEN (" + patch + ")::jsonb -> 'suggestedLabelIds' = 'null'::jsonb THEN ARRAY['suggestedLabelIds'] ELSE ARRAY[]::text[] END)::text,'UTF8')"
		default:
			return "CAST(json_patch(" + column + "," + patch + ") AS BLOB)"
		}
	}
	where, idArgs := bindList("id", ids)
	if labelsOnly {
		args = append(args, now.Format(time.RFC3339Nano))
	}
	updateArgs := slices.Concat(args, args)
	if tx.dialect == "postgres" {
		updateArgs = slices.Concat(updateArgs, args, args)
	}
	updateArgs = append(append(updateArgs, now.Format(issueRecordTimestamp), workspace), idArgs...)
	// Capture analysis reads the target and first assignment from each literal.
	query := `UPDATE issue_records SET data=`
	if tx.dialect == "mysql" {
		// The chosen rows are already locked by primary key. A workspace
		// index scan here can touch and wait on unrelated issues.
		query = `UPDATE issue_records AS issue_records FORCE INDEX (PRIMARY) SET data=`
	}
	result, err := tx.ExecContext(ctx, query+apply("data")+`,list_data=`+apply("list_data")+`,
		version=CASE WHEN version=0 THEN 2 ELSE version+1 END,updated_at=? WHERE workspace_key=? AND `+where, updateArgs...)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected != int64(len(patches)) {
		return fmt.Errorf("label cascade updated %d of %d issues: %w", affected, len(patches), ErrConcurrentWrite)
	}
	queueIssueCountRevision(ctx, tx, workspace)
	if tx.dialect == "mysql" {
		return writeMySQLIssueLabelHistory(ctx, tx, workspace, patches, now)
	}
	// Load the history after locking the issues. A concurrent issue writer
	// may have changed the history while this batch waited for its row locks.
	histories, err := scopedContentChunked[issueFieldHistory](ctx, tx, workspace, issueFieldHistoryKind, ids)
	if err != nil {
		return err
	}
	rows := make([]contentRecordRow, 0, len(patches))
	for _, patch := range patches {
		history := nextIssueFieldHistory(patch.id, now, patch.version, patch.version+1, histories[patch.id])
		if patch.labelsJSON != "" {
			history.Fields["labelIds"] = history.Version
		}
		row, err := contentRecordRowFor(workspace, issueFieldHistoryKind, patch.id, history)
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	return writeContentRecordRows(ctx, tx, rows)
}

func writeMySQLIssueLabelHistory(ctx context.Context, tx *sqlTx, workspace string, patches []issueLabelPatch, now time.Time) error {
	tuples := make([]string, 0, len(patches))
	args := make([]any, 0, len(patches)*10)
	for _, patch := range patches {
		history := nextIssueFieldHistory(patch.id, now, patch.version, patch.version+1, nil)
		if patch.labelsJSON != "" {
			history.Fields["labelIds"] = history.Version
		}
		raw, err := json.Marshal(history)
		if err != nil {
			return err
		}
		row := contentRecordRow{workspace: workspace, kind: issueFieldHistoryKind, resource: patch.id, id: patch.id,
			created: now.Format(issueRecordTimestamp), raw: raw}
		tuples = append(tuples, contentRecordTuple)
		args = append(args, row.args()...)
	}
	// The issue locks already order history writers. Merge a matching
	// checkpoint as part of the upsert, without reading it back into Go.
	const stored = "CONVERT(data USING utf8mb4)"
	const incoming = "CONVERT(VALUES(data) USING utf8mb4)"
	const version = "JSON_EXTRACT(" + stored + ", '$.version')"
	const base = "JSON_EXTRACT(" + incoming + ", '$.baseVersion')"
	const storedBase = "COALESCE(CAST(JSON_UNQUOTE(JSON_EXTRACT(" + stored + ", '$.baseVersion')) AS SIGNED), 0)"
	const fields = "JSON_MERGE_PATCH(COALESCE(JSON_EXTRACT(" + stored + ", '$.fields'), JSON_OBJECT()), JSON_EXTRACT(" + incoming + ", '$.fields'))"
	_, err := tx.ExecContext(ctx, contentRecordUpsertPrefix+strings.Join(tuples, ",")+` ON DUPLICATE KEY UPDATE
		created_at=VALUES(created_at), owner_id='', parent_id='', status='', next_attempt_at='', record_version=1,
		data=CASE WHEN `+version+`=`+base+` THEN JSON_SET(`+incoming+`, '$.baseVersion', `+storedBase+`, '$.fields', `+fields+`)
		ELSE VALUES(data) END`, args...)
	return err
}

func writeIssueLabelAttributes(ctx context.Context, tx *sqlTx, workspace string, patches []issueLabelPatch, now time.Time) error {
	var noFirst, noSuggestions []string
	var values []string
	var args []any
	add := func(id, field, value string) {
		values = append(values, "(?,?,?,?)")
		args = append(args, workspace, id, indexKey(field), indexKey(value))
	}
	for _, patch := range patches {
		if patch.firstChanged {
			if patch.first == "" {
				noFirst = append(noFirst, patch.id)
			} else {
				add(patch.id, "firstLabel", patch.first)
			}
		}
		if patch.clearSuggested {
			noSuggestions = append(noSuggestions, patch.id)
		}
		if patch.pendingTeam != "" {
			add(patch.id, triageRecoveryField(patch.pendingTeam, true), now.Format(issueRecordTimestamp))
		}
	}
	for _, drop := range []struct {
		field string
		ids   []string
	}{{"firstLabel", noFirst}, {"suggested:label", noSuggestions}} {
		if len(drop.ids) == 0 {
			continue
		}
		where, args := bindList("issue_id", drop.ids)
		if _, err := tx.ExecContext(ctx, `DELETE FROM issue_attribute_records WHERE workspace_key=? AND field=? AND `+where, append([]any{workspace, drop.field}, args...)...); err != nil {
			return err
		}
	}
	if len(values) > 0 {
		_, err := tx.ExecContext(ctx, `INSERT INTO issue_attribute_records(workspace_key,issue_id,field,value) VALUES `+strings.Join(values, ",")+
			` ON CONFLICT(workspace_key,issue_id,field) DO UPDATE SET value=excluded.value`, args...)
		return err
	}
	return nil
}
