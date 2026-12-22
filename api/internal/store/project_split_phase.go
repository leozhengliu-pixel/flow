package store

import (
	"context"
	"database/sql"
	"errors"
)

// ProjectSplitChange names one adjacent transition for a stable workspace.
// RunProjectSplitPass requests a hold at From = To = 2 without a transition.
// Compact passes and display repairs request From = To = 4.
// 0 = embedded, 1 = dual writes, 2 = backfill, 3 = read child rows,
// 4 = compacting mixed parents, 5 = compact parents only.
type ProjectSplitChange struct {
	Workspace, WorkspaceID string
	From, To               int
}

// ProjectSplitDeployment must drain incompatible readers, writers and jobs
// for this database before returning a release function. For a switch to
// child reads this includes preparing every serving pool and draining reads
// that bypassed phase checks. Keep incompatible processes excluded through
// commit or rollback, even on cancellation. The minimum compatible version
// must survive release, restarts and an unknown commit outcome.
type ProjectSplitDeployment interface {
	HoldProjectSplit(context.Context, *SQLiteStore, ProjectSplitChange) (release func(), err error)
}

// PrepareProjectSplitReads arms a serving pool that predates backfill.
// Acknowledgement is local to this pool, never a deployment certificate.
func (s *SQLiteStore) PrepareProjectSplitReads(ctx context.Context, workspace, workspaceID string) error {
	if !s.RecordJournalReady() || !s.BoundedMetadataEnabled() || s.metadataResidency.work == nil {
		return ErrBoundedMetadataCoverage
	}
	status, err := s.ProjectSplitStatus(ctx, workspace, workspaceID)
	if err != nil {
		return err
	}
	if status.Phase != projectSplitBackfill && status.Phase != projectSplitReadRows {
		return ErrConcurrentWrite
	}
	s.db.projectSplitReads.Store(true)
	return ctx.Err()
}

// AdvanceProjectSplit is an explicit maintenance action. A repeat of a
// completed step conflicts, including when backfill has a saved checkpoint.
// The exact scan owns acquisition and release for the final transition.
func (s *SQLiteStore) AdvanceProjectSplit(ctx context.Context, change ProjectSplitChange, deployment ProjectSplitDeployment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deployment == nil || !validProjectChildID(change.Workspace) || !validProjectSplitWorkspace(change.WorkspaceID) ||
		change.From < projectSplitEmbedded || change.From >= projectSplitReadRows || change.To != change.From+1 {
		return ErrMetadataRecordQuery
	}
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	if change.To == projectSplitReadRows {
		if !s.db.projectSplitReads.Load() || !s.BoundedMetadataEnabled() || s.metadataResidency.work == nil {
			return ErrBoundedMetadataCoverage
		}
		if err := checkMetadataSpoolSpace(0); err != nil {
			return err
		}
		return s.switchProjectSplitReads(ctx, change.Workspace, change.WorkspaceID, projectSplitPhaseReaders{s, change, deployment})
	}
	release, err := deployment.HoldProjectSplit(ctx, s, change)
	if err != nil {
		return err
	}
	if release == nil {
		return ErrBoundedMetadataCoverage
	}
	defer release()
	before, err := s.projectSplitPhaseSnapshot(ctx, change)
	if err != nil {
		return err
	}
	return s.advanceProjectSplitInitial(ctx, change, before)
}

type projectSplitPhaseReaders struct {
	store      *SQLiteStore
	change     ProjectSplitChange
	deployment ProjectSplitDeployment
}

func (r projectSplitPhaseReaders) holdProjectSplitReaders(ctx context.Context, id string) (func(), error) {
	if id != r.change.WorkspaceID {
		return nil, ErrConcurrentWrite
	}
	return r.deployment.HoldProjectSplit(ctx, r.store, r.change)
}

// AdvanceProjectSplit can initiate dual writes and backfill on a schema
// maintenance handle. The scan for child reads needs a bounded serving pool.
func (m *DatabaseMaintenance) AdvanceProjectSplit(ctx context.Context, change ProjectSplitChange, deployment ProjectSplitDeployment) error {
	return m.store.AdvanceProjectSplit(ctx, change, deployment)
}

type projectSplitPhaseStamp struct {
	generation string
	head       int64
}

func (s *SQLiteStore) projectSplitPhaseSnapshot(ctx context.Context, c ProjectSplitChange) (projectSplitPhaseStamp, error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return projectSplitPhaseStamp{}, err
	}
	defer tx.Rollback()
	return tx.projectSplitPhaseStamp(ctx, c, false)
}

// Check the root before the phase, and the journal generation after the
// phase. READ COMMITTED lets the last statement see a writer that released
// its shared phase lock while we were waiting for a connection.
func (tx *sqlTx) projectSplitPhaseStamp(ctx context.Context, c ProjectSplitChange, lock bool) (projectSplitPhaseStamp, error) {
	var stamp projectSplitPhaseStamp
	share, exclusive := "", ""
	if lock {
		if tx.dialect == "sqlite" {
			if _, err := tx.ExecContext(ctx, "UPDATE project_split_state SET phase=phase WHERE workspace_id=? AND phase=?", c.WorkspaceID, c.From); err != nil {
				return stamp, err
			}
		} else {
			share, exclusive = " FOR SHARE NOWAIT", " FOR UPDATE NOWAIT"
		}
	}
	var key, id string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?"+share, c.Workspace).Scan(&key, &id); err != nil {
		return stamp, err
	}
	if key != c.Workspace || id != c.WorkspaceID {
		return stamp, ErrConcurrentWrite
	}
	state, err := queryProjectSplitState(ctx, tx, id, exclusive)
	if errors.Is(err, sql.ErrNoRows) && c.From == projectSplitEmbedded {
		// Older replicas could create a workspace without a state row.
		// Materialize and lock the row before checking the journal.
		if lock {
			if err := tx.ensureProjectSplitState(ctx, id); err != nil {
				return stamp, err
			}
			state, err = queryProjectSplitState(ctx, tx, id, exclusive)
		} else {
			state, err = projectSplitState{}, nil
		}
	}
	if err != nil {
		return stamp, err
	}
	if state != (projectSplitState{phase: c.From}) {
		return stamp, ErrConcurrentWrite
	}
	if err := tx.QueryRowContext(ctx, projectBackfillGenerationSQL+share).Scan(&stamp.generation); err != nil {
		return stamp, err
	}
	if inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, key, "projects"); err != nil {
		return stamp, err
	} else if inline {
		return stamp, ErrMetadataFieldInline
	}
	coverage, args := recordJournalCoverageSQL(tx, key)
	query := "SELECT " + coverage + `,CASE WHEN EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL)
 OR EXISTS(SELECT 1 FROM record_journal_event_pending WHERE workspace_id=?) THEN 1 ELSE 0 END,
 COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?),0),
 COALESCE((SELECT pruned FROM workspace_record_journal_heads WHERE workspace_id=?),0)`
	var gaps, pending int
	var pruned int64
	if err := tx.QueryRowContext(ctx, query, append(args, id, id, id, id)...).Scan(&gaps, &pending, &stamp.head, &pruned); err != nil {
		return stamp, err
	}
	if stamp.generation == "" || gaps != 0 || pending != 0 || pruned < 0 || pruned > stamp.head {
		return stamp, ErrRecordJournalCoverage
	}
	return stamp, ctx.Err()
}

func (s *SQLiteStore) advanceProjectSplitInitial(ctx context.Context, c ProjectSplitChange, before projectSplitPhaseStamp) (err error) {
	options := recordWriteTxOptions
	if s.dialect == "sqlite" {
		options = nil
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
	after, err := tx.projectSplitPhaseStamp(ctx, c, true)
	if err != nil {
		return err
	}
	if before.generation != after.generation {
		return ErrRecordJournalCoverage
	}
	if before.head != after.head {
		return ErrConcurrentWrite
	}
	if err := tx.advanceProjectSplitState(ctx, c.WorkspaceID, projectSplitState{phase: c.From}, projectSplitState{phase: c.To}); err != nil {
		return err
	}
	return tx.Commit()
}
