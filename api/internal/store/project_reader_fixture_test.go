package store

import (
	"context"
	"database/sql"
	"errors"
)

// Offline only. The deployment owner must exclude old replicas, jobs and
// maintenance outside the dual-write protocol until release, even if ctx
// is cancelled. A version probe cannot implement this contract. There is
// deliberately no default provider or automatic phase change on startup.
type projectSplitDeployment interface {
	holdProjectSplitReaders(ctx context.Context, workspaceID string) (release func(), err error)
}

func (s *SQLiteStore) switchProjectSplitReads(ctx context.Context, workspace, workspaceID string, deployment projectSplitDeployment) error {
	if deployment == nil {
		return ErrMetadataRecordQuery
	}
	return s.scanProjectSplit(ctx, workspace, workspaceID, deployment)
}

// No page scans, remote readiness checks or retries while holding these
// locks. In particular, a repeatable read started at the root could miss
// the last writer to release a shared phase lock on PostgreSQL.
func (s *SQLiteStore) finishProjectSplitRead(ctx context.Context, scan projectSplitVerification) (err error) {
	c := scan.cursor
	if c.source != projectOrphanEnd || c.generation == "" || c.head != c.start || scan.from < projectSplitBackfill || scan.from > projectSplitCompact || scan.state.phase != scan.from {
		return ErrConcurrentWrite
	}
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	options := recordWriteTxOptions
	share, exclusive := " FOR SHARE NOWAIT", " FOR UPDATE NOWAIT"
	if s.dialect == "sqlite" {
		options = nil
		share, exclusive = "", ""
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	defer func() {
		if err != nil && !tx.commitStarted && (databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" || sqliteBusy(err) || databaseDeadlock(err) || errors.Is(err, sql.ErrNoRows)) {
			err = errors.Join(ErrConcurrentWrite, err)
		}
	}()
	if tx.dialect == "sqlite" {
		if _, err := tx.ExecContext(ctx, "UPDATE project_split_state SET phase=phase WHERE workspace_id=? AND phase=?", c.workspaceID, scan.from); err != nil {
			return err
		}
	}
	var key, id string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?"+share, c.workspace).Scan(&key, &id); err != nil {
		return err
	}
	if key != c.workspace || id != c.workspaceID {
		return ErrConcurrentWrite
	}
	state, err := queryProjectSplitState(ctx, tx, id, exclusive)
	if err != nil {
		return err
	}
	if state != scan.state {
		return ErrConcurrentWrite
	}
	var generation string
	if err := tx.QueryRowContext(ctx, projectBackfillGenerationSQL+share).Scan(&generation); err != nil {
		return err
	}
	if generation != c.generation {
		return ErrRecordJournalCoverage
	}
	if inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, key, "projects"); err != nil {
		return err
	} else if inline {
		return ErrMetadataFieldInline
	}

	// Sequencing can run independently. Observe coverage, pending writes
	// and the numbered head in ONE statement after obtaining the phase lock.
	coverage, args := recordJournalCoverageSQL(tx, key)
	var gaps, pending int
	var head, pruned int64
	query := "SELECT " + coverage + `,CASE WHEN EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL)
 OR EXISTS(SELECT 1 FROM record_journal_event_pending WHERE workspace_id=?) THEN 1 ELSE 0 END,
 COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?),0),
 COALESCE((SELECT pruned FROM workspace_record_journal_heads WHERE workspace_id=?),0)`
	if err := tx.QueryRowContext(ctx, query, append(args, id, id, id, id)...).Scan(&gaps, &pending, &head, &pruned); err != nil {
		return err
	}
	if gaps != 0 || pending != 0 || pruned < 0 || pruned > c.start {
		return ErrRecordJournalCoverage
	}
	if head != c.start {
		return ErrConcurrentWrite
	}
	if err := tx.advanceProjectSplitState(ctx, id, state, projectSplitState{phase: scan.from + 1}); err != nil {
		return err
	}
	return tx.Commit()
}

type testProjectDeployment struct {
	id       string
	held     bool
	released int
	reject   error
}

func (d *testProjectDeployment) holdProjectSplitReaders(ctx context.Context, id string) (func(), error) {
	if d.reject != nil {
		return nil, d.reject
	}
	if id != d.id || d.held {
		return nil, ErrConcurrentWrite
	}
	d.held = true
	return func() { d.held = false; d.released++ }, nil
}
