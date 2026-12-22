package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

var errProjectSplitMismatch = errors.New("project split does not match embedded project")

// verifyProjectSplit is a trusted, offline check of one live project in one
// phase-2 snapshot. Success neither authorizes reads nor proves absence of
// orphaned projects elsewhere. The caller must still fence any phase change.
func (s *SQLiteStore) verifyProjectSplit(ctx context.Context, workspace, workspaceID, project string) error {
	return s.verifyProjectSplitSnapshot(ctx, workspace, workspaceID, project, false)
}

func (s *SQLiteStore) verifyProjectSplitSnapshot(ctx context.Context, workspace, workspaceID, project string, serving bool) error {
	return s.checkProjectSplitSnapshot(ctx, workspace, workspaceID, project, serving, false)
}

// Offline only. Verify that storage wrappers and typed encoders did not
// discard original child fields. This does not authorize compaction or
// certify the parent format, count markers or write fences.
func (s *SQLiteStore) verifyProjectSplitExact(ctx context.Context, workspace, workspaceID, project string) error {
	return s.checkProjectSplitSnapshot(ctx, workspace, workspaceID, project, true, true)
}

func (s *SQLiteStore) checkProjectSplitSnapshot(ctx context.Context, workspace, workspaceID, project string, serving, lossless bool) error {
	if !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) || !validProjectChildID(project) {
		return ErrMetadataRecordQuery
	}
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var key, id string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?", workspace).Scan(&key, &id); err != nil {
		return err
	}
	if key != workspace || id != workspaceID {
		return ErrConcurrentWrite
	}
	state, err := readProjectSplitState(ctx, tx, workspaceID)
	if err != nil {
		return err
	}
	if state.phase != projectSplitBackfill {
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
	if generation == "" {
		return ErrRecordJournalCoverage
	}
	return s.checkProjectSplitParent(ctx, tx, workspace, project, serving, lossless)
}

// The caller binds the workspace, phase and journal in this snapshot.
func (s *SQLiteStore) checkProjectSplitParent(ctx context.Context, tx *sqlTx, workspace, project string, serving, lossless bool) error {
	var key, id string
	// Check the stored identity too. Older MySQL text keys may compare equal
	// despite different capitalization or trailing bytes.
	var field string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,field,record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, project).Scan(&key, &field, &id); err != nil {
		return err
	}
	if key != workspace || field != "projects" || id != project {
		return errProjectSplitMismatch
	}
	size, _, err := s.projectSplitParentHead(ctx, tx, workspace, project, "", "")
	if err != nil {
		return err
	}
	if size <= 0 || size > metadataLogicalFrameBytes {
		return ErrMetadataWorkBudget
	}
	// Release the serving projections before allocating the verifier's
	// spool. Both still see exactly the same parent and child rows.
	var projected projectSplitParentShape
	if serving || lossless {
		if err := s.projectSplitReadableShape(ctx, tx, workspace, project, &projected); err != nil {
			return err
		}
	}
	l := &largeProjectBackfill{workspace: workspace, owner: &ResourceRead{store: s}, child: domain.Project{ID: project}}
	defer l.close()
	release, err := l.owner.retain(ctx, 6<<20)
	if err != nil {
		return err
	}
	plan := legacyMetadataWritePlan{store: s, tx: tx, workspace: workspace}
	l.spool, err = plan.agentSessionCanonicalSpool(ctx, l.owner, project, "projects")
	release()
	if err != nil {
		return err
	}
	if l.spool.bytes != size {
		return errProjectSplitMismatch
	}
	var original map[string]legacySessionJSONPart
	if lossless {
		if err := l.owner.reserve(ctx, 64<<10); err != nil {
			return err
		}
		original, err = projectSplitExactParentFields(ctx, legacySessionSpoolPart(l.spool))
		if err != nil {
			return err
		}
	}
	if err := l.index(ctx); err != nil {
		return err
	}
	if lossless {
		shape, err := projectSplitExactParentShape(ctx, original, l.parts)
		if err != nil {
			return err
		}
		if shape != projected {
			return errProjectSplitMismatch
		}
	}
	for _, kind := range []string{projectCommentKind, projectRevisionKind, projectMilestoneField} {
		if err := l.verifyKind(ctx, tx, kind, lossless); err != nil {
			return fmt.Errorf("project split %s: %w", kind, err)
		}
	}
	if err := s.verifyProjectSplitProgress(ctx, tx, workspace, &l.child); err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errProjectSplitProgress) {
			err = errors.Join(errProjectSplitMismatch, err)
		}
		return fmt.Errorf("project split %s: %w", projectProgressKind, err)
	}
	if lossless {
		if _, err := projectSplitExactProgress(ctx, l.owner, original, &l.child); err != nil {
			return fmt.Errorf("project split exact progress: %w", err)
		}
	}
	return ctx.Err()
}

// A short key starts with "<byte length>:<project>:", a long key with
// "h<project digest>:". Both prefixes end in ':', so changing only the
// final byte to ';' gives an exclusive bound independent of the suffix.
func projectVerifyRange(dialect, workspace, project, kind string) (string, string, []any) {
	if kind != projectMilestoneField {
		where, args := projectChildRowFilter(dialect, workspace, kind, project, nil)
		return "workspace_content_records", where, args
	}
	short := strconv.Itoa(len(project)) + ":" + project + ":"
	long := "h" + metadataFingerprint([]byte(project)) + ":"
	column := "record_key"
	if dialect == "postgres" {
		column += ` COLLATE "C"`
	}
	span := column + ">=? AND " + column + "<?"
	where := "workspace_key=? AND field=? AND ((" + span + ") OR (" + span + "))"
	args := []any{workspace, kind, short, short[:len(short)-1] + ";", long, long[:len(long)-1] + ";"}
	if dialect == "mysql" {
		where += " AND CAST(workspace_key AS BINARY)=? AND CAST(field AS BINARY)=?"
		args = append(args, workspace, kind)
	}
	if dialect == "sqlite" {
		// Older installations can contain BLOB keys alongside TEXT keys.
		// Reject a BLOB alias as an extra row instead of silently omitting it.
		where = "workspace_key=? AND field=? AND ((" + span + ") OR (" + span + ") OR (" + span + ") OR (" + span + "))"
		args = append(args, []byte(short), []byte(short[:len(short)-1]+";"), []byte(long), []byte(long[:len(long)-1]+";"))
	}
	return "workspace_metadata_records", where, args
}

func (l *largeProjectBackfill) verifyKind(ctx context.Context, tx *sqlTx, kind string, lossless bool) error {
	parts := l.parts[kind]
	table, where, args := projectVerifyRange(tx.dialect, l.workspace, l.child.ID, kind)
	// Include zero-length collections. Restrict the count so an arbitrary
	// number of stale rows cannot turn this into an unbounded materialization.
	var count int
	query := "SELECT COUNT(*) FROM (SELECT 1 FROM " + table + " WHERE " + where + " LIMIT " + strconv.Itoa(len(parts)+1) + ") AS project_rows"
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return err
	}
	if count != len(parts) {
		return fmt.Errorf("expected %d rows, observed %d within limit: %w", len(parts), count, errProjectSplitMismatch)
	}
	seen := make(map[string]bool, len(parts))
	for start := 0; start < len(parts); {
		end := start
		var size int64
		for end < len(parts) && end-start < MetadataRecordBatchMaxKeys && parts[end].size <= projectSplitBatchBytes-size {
			size += parts[end].size
			end++
		}
		if end == start {
			return fmt.Errorf("row %d (%d bytes): %w", start, parts[start].size, ErrMetadataWorkBudget)
		}
		if err := l.verifyGroup(ctx, tx, kind, start, end, seen, lossless); err != nil {
			return fmt.Errorf("rows [%d,%d): %w", start, end, err)
		}
		start = end
	}
	return nil
}

// Match full binary payloads on the server. An unexpectedly huge stored
// row never crosses the wire. Primary-key equality makes each term unique.
// Distinct expected keys and equal cardinality then exclude any extra row.
func (l *largeProjectBackfill) verifyGroup(ctx context.Context, tx *sqlTx, kind string, start, end int, seen map[string]bool, lossless bool) error {
	owner := &ResourceRead{store: l.owner.store}
	defer owner.Close()
	if err := owner.reserve(ctx, uint64(end-start)*4096+16384); err != nil {
		return err
	}
	table, where, args := projectVerifyRange(tx.dialect, l.workspace, l.child.ID, kind)
	var rows []contentRecordRow
	if lossless {
		rows = make([]contentRecordRow, 0, end-start)
	}
	terms := make([]string, 0, end-start)
	ids := make([]string, 0, end-start)
	var bytes int
	exact := func(column string) string { return recordJournalIdentitySQL(tx.dialect, column) + "=?" }
	for i := start; i < end; i++ {
		row, err := l.expectedRow(ctx, kind, i, owner)
		if err != nil {
			return err
		}
		if seen[row.id] {
			return errProjectSplitMismatch
		}
		seen[row.id] = true
		if lossless {
			rows = append(rows, row)
		}
		ids = append(ids, row.id)
		bytes += len(row.raw)
		if bytes > 2*projectSplitBatchBytes {
			return ErrMetadataWorkBudget
		}
		if kind == projectMilestoneField {
			terms = append(terms, "(record_key=? AND collection_order=? AND data=?)")
			args = append(args, row.id, i, row.raw)
			continue
		}
		term := "(id=? AND " + exact("created_at") + " AND " + exact("owner_id") + " AND " + exact("parent_id") + " AND data=?"
		args = append(args, row.id, row.created, row.owner, row.parent, row.raw)
		if tx.dialect == "mysql" {
			term += " AND " + exact("id")
			args = append(args, row.id)
		}
		terms = append(terms, term+")")
	}
	// Pin the primary-key suffix explicitly. Otherwise a planner may scan the
	// entire project for every group of disjunctive payload comparisons.
	column := "id"
	if kind == projectMilestoneField {
		column = "record_key"
	} else {
		where += " AND " + owner.projectSplitContentColumns()
	}
	clause, values := bindList(column, ids)
	var matches int
	query := "SELECT COUNT(*) FROM " + table + " WHERE " + where + " AND (" + strings.Join(terms, " OR ") + ") AND " + clause
	args = append(args, values...)
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&matches); err != nil {
		return err
	}
	if matches != end-start {
		return errProjectSplitMismatch
	}
	// SQL proved equality for every row in this bounded group. The row
	// buffers still belong to owner. Never fetch them in a second snapshot.
	for i, row := range rows {
		if err := l.verifyExactChild(ctx, kind, start+i, row); err != nil {
			return err
		}
	}
	return nil
}

// Decode exactly one typed child. The group's owner retains only encoded
// bytes and index columns. The body and typed decoding lease end here.
func (l *largeProjectBackfill) expectedRow(ctx context.Context, kind string, i int, group *ResourceRead) (contentRecordRow, error) {
	var empty contentRecordRow
	owner := &ResourceRead{store: l.owner.store}
	defer owner.Close()
	raw, err := largeRowPartBytes(ctx, owner, l.parts[kind][i], 2)
	if err != nil {
		return empty, err
	}
	var comment domain.Comment
	var revision domain.ProjectDescriptionRevision
	var milestone domain.ProjectMilestone
	var dst any
	switch kind {
	case projectCommentKind:
		dst = &comment
	case projectRevisionKind:
		dst = &revision
	case projectMilestoneField:
		dst = &milestone
	default:
		return empty, errProjectSplitMismatch
	}
	cost, err := largeRowTypedJSONWork(ctx, owner, raw, reflect.TypeOf(dst).Elem())
	if err != nil {
		return empty, err
	}
	if err := projectSplitChildKeys(ctx, owner, raw, reflect.TypeOf(dst).Elem()); err != nil {
		return empty, err
	}
	if err := owner.reserve(ctx, cost+4096); err != nil {
		return empty, err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return empty, err
	}
	p := &l.child
	var expected any
	var previous string
	switch kind {
	case projectCommentKind:
		if comment.ID != p.Comments[i].ID || comment.ParentID != nil && *comment.ParentID != "" && !validProjectChildID(*comment.ParentID) || comment.User.ID != "" && !validProjectChildID(comment.User.ID) {
			return empty, errProjectSplitMismatch
		}
		if i > 0 {
			previous = p.Comments[i-1].ID
		}
		expected = projectCommentRow{comment, previous}
	case projectRevisionKind:
		if revision.ID != p.DescriptionRevisions[i].ID || revision.Author.ID != "" && !validProjectChildID(revision.Author.ID) {
			return empty, errProjectSplitMismatch
		}
		if i+1 < len(p.DescriptionRevisions) {
			previous = p.DescriptionRevisions[i+1].ID
		}
		expected = projectRevisionRow{revision, previous}
	case projectMilestoneField:
		if milestone.ID != p.Milestones[i].ID {
			return empty, errProjectSplitMismatch
		}
		expected = projectMilestoneRow{p.ID, milestone}
	}
	encoded, err := encodeOwnedMetadataValue(ctx, group, expected)
	if err != nil {
		return empty, err
	}
	if err := group.reserve(ctx, uint64(len(encoded))*2+1024); err != nil {
		return empty, err
	}
	if len(StripJSONNUL(encoded)) != len(encoded) {
		return empty, errProjectSplitMismatch
	}
	if kind == projectMilestoneField {
		return contentRecordRow{id: projectMilestoneKey(p.ID, milestone.ID).ID, raw: encoded}, nil
	}
	row, err := buildContentRecordRow(l.workspace, kind, p.ID, encoded)
	if kind == projectRevisionKind {
		row.owner = revision.Author.ID
	}
	return row, err
}
