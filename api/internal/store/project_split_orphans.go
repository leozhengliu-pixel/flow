package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

const (
	projectOrphanComments = iota
	projectOrphanRevisions
	projectOrphanMilestones
	projectOrphanProgress
	projectOrphanEnd
)

// The zero value starts an offline sweep. Pass only an unmodified successful
// result back. A terminal cursor proves traversal, never permission to flip:
// verify every live parent too, then reconcile the continuous journal from
// the earlier sweep's start through a fenced final head. Unknown old/new
// ownership, invalidations, gaps or unsupported writers require a new sweep.
type projectOrphanCursor struct {
	workspace, workspaceID, generation string
	start, head                        int64
	source                             int
	parent, key                        string
}

func (c projectOrphanCursor) valid(workspace, id string) bool {
	if c == (projectOrphanCursor{}) {
		return true
	}
	if c.workspace != workspace || c.workspaceID != id || c.generation == "" || c.start < 0 || c.head < c.start || c.source < 0 || c.source >= projectOrphanEnd {
		return false
	}
	if c.key == "" {
		return c.parent == "" && c.source != projectOrphanComments
	}
	return validProjectChildID(c.key) && (c.source == projectOrphanMilestones && c.parent == "" || c.source != projectOrphanMilestones && validProjectChildID(c.parent))
}

// One short, read-only snapshot per page. A failed page returns no progress.
// The caller must not interpret a zero cursor on error as an empty workspace.
func (s *SQLiteStore) checkProjectSplitOrphans(ctx context.Context, workspace, workspaceID string, after projectOrphanCursor, limit int) (projectOrphanCursor, error) {
	var zero projectOrphanCursor
	if !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) || !after.valid(workspace, workspaceID) || limit < 1 || limit > MetadataRecordBatchMaxKeys {
		return zero, ErrMetadataRecordQuery
	}
	if !s.RecordJournalReady() {
		return zero, ErrRecordJournalUnavailable
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 256<<10+uint64(limit)*32768); err != nil {
		return zero, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	next := after
	if err := next.bindSnapshot(ctx, tx, workspace, workspaceID, projectSplitBackfill, nil); err != nil {
		return zero, err
	}
	if err := next.scanChildren(ctx, tx, limit); err != nil {
		return zero, fmt.Errorf("project split reverse scan source %d: %w", after.source, err)
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	return next, nil
}

func (c *projectOrphanCursor) bindSnapshot(ctx context.Context, tx *sqlTx, workspace, id string, phase int, observed *projectSplitState) error {
	var key, stable string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?", workspace).Scan(&key, &stable); err != nil {
		return err
	}
	if key != workspace || stable != id {
		return ErrConcurrentWrite
	}
	state, err := readProjectSplitState(ctx, tx, id)
	if err != nil {
		return err
	}
	if state.phase != phase {
		return ErrConcurrentWrite
	}
	if inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, "projects"); err != nil {
		return err
	} else if inline {
		return ErrMetadataFieldInline
	}
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		return err
	}
	var generation string
	if err := tx.QueryRowContext(ctx, projectBackfillGenerationSQL).Scan(&generation); err != nil {
		return err
	}
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL)
        OR EXISTS(SELECT 1 FROM record_journal_event_pending WHERE workspace_id=?) THEN 1 ELSE 0 END`, id, id).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 || generation == "" {
		return ErrRecordJournalCoverage
	}
	var head, pruned int64
	if err := tx.QueryRowContext(ctx, "SELECT head,pruned FROM workspace_record_journal_heads WHERE workspace_id=?", id).Scan(&head, &pruned); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if c.generation == "" {
		c.workspace, c.workspaceID, c.generation, c.start = workspace, id, generation, head
	}
	if generation != c.generation || head < c.head || pruned < 0 || pruned > c.start {
		return ErrRecordJournalCoverage
	}
	c.head = head
	if observed != nil {
		*observed = state
	}
	return nil
}

func projectOrphanOrder(dialect, column string) string {
	if dialect == "postgres" {
		return column + ` COLLATE "C"`
	}
	return recordJournalIdentitySQL(dialect, column)
}

// SQLite considers TEXT and BLOB distinct primary-key values. Probe all
// three non-text forms of the fixed prefix separately, before any seek.
func rejectProjectBlobPrefix(ctx context.Context, tx *sqlTx, table, column, workspace, kind string) error {
	if tx.dialect != "sqlite" {
		return nil
	}
	query := "SELECT 1 FROM " + table + " WHERE workspace_key=? AND " + column + "=? LIMIT 1"
	for _, pair := range [][2]any{{[]byte(workspace), kind}, {workspace, []byte(kind)}, {[]byte(workspace), []byte(kind)}} {
		var found int
		err := tx.QueryRowContext(ctx, query, pair[0], pair[1]).Scan(&found)
		if err == nil {
			return errProjectSplitMismatch
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

// The prefix includes at most three JSON strings of 191 bytes, escaped to
// at most six bytes per input byte, plus the fixed S2 property names.
const projectOrphanPrefixBytes = 3600

func (c *projectOrphanCursor) scanChildren(ctx context.Context, tx *sqlTx, limit int) error {
	return c.scanChildPage(ctx, tx, limit, false)
}

func (c *projectOrphanCursor) scanChildPage(ctx context.Context, tx *sqlTx, limit int, primaryOrder bool) error {
	table, field, kind := "workspace_content_records", "kind", projectCommentKind
	milestone := c.source == projectOrphanMilestones
	if milestone {
		table, field, kind = "workspace_metadata_records", "field", projectMilestoneField
	} else if c.source == projectOrphanRevisions {
		kind = projectRevisionKind
	} else if c.source == projectOrphanProgress {
		kind = projectProgressKind
	}
	if err := rejectProjectBlobPrefix(ctx, tx, table, field, c.workspace, kind); err != nil {
		return err
	}
	where := "workspace_key=? AND " + field + "=?"
	args := []any{c.workspace, kind}
	if tx.dialect == "mysql" {
		where += " AND CAST(workspace_key AS BINARY)=? AND CAST(" + field + " AS BINARY)=?"
		args = append(args, c.workspace, kind)
	}
	columns := []string{"resource_id", "id"}
	if milestone {
		columns = []string{"record_key"}
	}
	// With workspace and kind fixed, the remaining primary key is unique
	// in its own column order. Use that order for both the seek and the
	// sort. Even byte-distinct parents may compare equal on MySQL, in
	// which case id breaks the tie. Identity checks still use exact bytes.
	orderColumn := func(column string) string {
		if primaryOrder {
			return column
		}
		return projectOrphanOrder(tx.dialect, column)
	}
	selection, order := "", ""
	for i, column := range columns {
		name := orderColumn(column)
		if i != 0 {
			order += ","
		}
		order += name
		valid := metadataByteLength(tx.dialect, column) + " BETWEEN 1 AND 191"
		if tx.dialect == "sqlite" {
			valid += " AND typeof(" + column + ")='text'"
		}
		selection += "CASE WHEN " + valid + " THEN " + column + " ELSE '' END,"
	}
	if c.key != "" {
		if milestone {
			where += " AND " + order + ">?"
			args = append(args, c.key)
		} else {
			parent, key := orderColumn("resource_id"), orderColumn("id")
			where += " AND (" + parent + ">? OR (" + parent + "=? AND " + key + ">?))"
			args = append(args, c.parent, c.parent, c.key)
		}
	}
	if milestone {
		selection += "collection_order,"
	}
	data := "data"
	if tx.dialect == "sqlite" {
		data = "CAST(data AS BLOB)"
	}
	query := "SELECT " + selection + "SUBSTR(" + data + ",1," + strconv.Itoa(projectOrphanPrefixBytes) + ") FROM " + table + " WHERE " + where + " ORDER BY " + order + " LIMIT " + strconv.Itoa(limit)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	parents := make(map[string]bool, limit)
	n := 0
	for rows.Next() {
		var parent, key string
		var ordinal int64
		var raw []byte
		if milestone {
			err = rows.Scan(&key, &ordinal, &raw)
		} else {
			err = rows.Scan(&parent, &key, &raw)
		}
		if err != nil {
			return err
		}
		if ordinal < 0 || !validProjectChildID(key) || !milestone && !validProjectChildID(parent) {
			return errProjectSplitMismatch
		}
		// MySQL content keys can advance in collation order while moving
		// backwards in bytes. Milestone record_key is VARBINARY.
		if primaryOrder && !milestone {
			if parent == c.parent && key == c.key {
				return errProjectSplitMismatch
			}
		} else if parent < c.parent || parent == c.parent && key <= c.key {
			return errProjectSplitMismatch
		}
		owner, err := projectOrphanOwner(kind, parent, key, raw)
		if err != nil {
			return fmt.Errorf("row %d: %w", n, err)
		}
		parents[owner] = true
		c.parent, c.key = parent, key
		n++
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := checkProjectOrphanParents(ctx, tx, c.workspace, parents); err != nil {
		return err
	}
	if n < limit {
		c.source++
		c.parent, c.key = "", ""
	}
	return nil
}

func projectOrphanOwner(kind, parent, key string, raw []byte) (string, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if first, err := d.Token(); err != nil || first != json.Delim('{') {
		return "", errProjectSplitMismatch
	}
	read := func(name string) (string, bool) {
		k, err := d.Token()
		if err != nil || k != name {
			return "", false
		}
		token, err := d.Token()
		value, ok := token.(string)
		return value, ok && err == nil
	}
	if kind == projectMilestoneField {
		var ok bool
		parent, ok = read("milestoneProjectId")
		if !ok || !validProjectChildID(parent) {
			return "", errProjectSplitMismatch
		}
	}
	id, ok := read("id")
	if !ok || !validProjectChildID(id) {
		return "", errProjectSplitMismatch
	}
	expected := id
	if kind == projectMilestoneField {
		expected = projectMilestoneKey(parent, id).ID
	}
	if key != expected || kind == projectProgressKind && id != projectProgressRowID(parent) {
		return "", errProjectSplitMismatch
	}
	if kind != projectCommentKind {
		project, ok := read("projectId")
		if !ok || (kind == projectProgressKind || project != "") && project != parent {
			return "", errProjectSplitMismatch
		}
	}
	return parent, nil
}

func checkProjectOrphanParents(ctx context.Context, tx *sqlTx, workspace string, parents map[string]bool) error {
	if len(parents) == 0 {
		return nil
	}
	if err := rejectProjectBlobPrefix(ctx, tx, "workspace_metadata_records", "field", workspace, "projects"); err != nil {
		return err
	}
	ids := make([]string, 0, len(parents))
	for id := range parents {
		ids = append(ids, id)
	}
	clause, args := bindBootstrapRecordKeys("p.record_key", ids, tx.dialect == "sqlite")
	storage := "1"
	if tx.dialect == "sqlite" {
		storage = "CASE WHEN typeof(p.record_key)='text' THEN 1 ELSE 0 END"
	}
	query := `SELECT p.workspace_key,p.field,p.record_key,` + storage + `,v.version FROM workspace_metadata_records p
        LEFT JOIN record_versions v ON v.workspace_key=p.workspace_key AND v.field=p.field AND v.record_key=p.record_key AND v.deleted=0
        WHERE p.workspace_key=? AND p.field='projects' AND ` + clause + " LIMIT " + strconv.Itoa(len(ids)+1)
	rows, err := tx.QueryContext(ctx, query, append([]any{workspace}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, field, project string
		var valid int
		var version sql.NullInt64
		if err := rows.Scan(&key, &field, &project, &valid, &version); err != nil {
			return err
		}
		if valid != 1 || !version.Valid || version.Int64 <= 0 || key != workspace || field != "projects" || !parents[project] {
			return errProjectSplitMismatch
		}
		delete(parents, project)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(parents) != 0 {
		return fmt.Errorf("%d missing parent(s): %w", len(parents), errProjectSplitMismatch)
	}
	return nil
}
