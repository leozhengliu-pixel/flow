package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"flow/api/internal/domain"
)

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

func (c *projectOrphanCursor) scanChildren(ctx context.Context, tx *sqlTx, limit int) error {
	return c.scanChildPage(ctx, tx, limit, false)
}

const projectBackfillGenerationSQL = "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1"

func verifiedProjectFixture(t *testing.T, projects ...domain.Project) scaleFixture {
	t.Helper()
	f := projectBackfillFixture(t, projects...)
	ctx, w := t.Context(), f.data.Workspace
	for _, p := range projects {
		page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
		if err != nil || page.completed != 1 {
			t.Fatalf("backfill %+v err=%v", page, err)
		}
		if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	return f
}
