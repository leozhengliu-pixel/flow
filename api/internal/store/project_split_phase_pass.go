package store

import (
	"context"
	"database/sql"
	"time"
)

// ProjectSplitStatus reports the durable cursor. A partial parent may have
// committed child rows beyond it. A cursor alone never certifies a switch.
type ProjectSplitStatus struct {
	Phase      int
	Checkpoint string
}

// ProjectSplitStatus observes identity and checkpoint in one SQL statement.
// No phase row is created for a workspace made by an older replica.
func (s *SQLiteStore) ProjectSplitStatus(ctx context.Context, workspace, workspaceID string) (ProjectSplitStatus, error) {
	var empty ProjectSplitStatus
	if !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) {
		return empty, ErrMetadataRecordQuery
	}
	var key, id string
	var phase sql.NullInt64
	var checkpoint sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT w.workspace_key,w.workspace_id,p.phase,p.checkpoint FROM workspace_states w
 LEFT JOIN project_split_state p ON p.workspace_id=w.workspace_id WHERE w.workspace_key=?`, workspace).Scan(&key, &id, &phase, &checkpoint)
	if err != nil {
		return empty, err
	}
	if key != workspace || id != workspaceID {
		return empty, ErrConcurrentWrite
	}
	if phase.Valid != checkpoint.Valid || phase.Int64 < projectSplitEmbedded || phase.Int64 > projectSplitComplete {
		return empty, ErrBoundedMetadataCoverage
	}
	state := projectSplitState{phase: int(phase.Int64), checkpoint: checkpoint.String}
	if !state.valid() {
		return empty, ErrBoundedMetadataCoverage
	}
	return ProjectSplitStatus{Phase: state.phase, Checkpoint: state.checkpoint}, nil
}

func (i *DatabaseInspection) ProjectSplitStatus(ctx context.Context, workspace, workspaceID string) (ProjectSplitStatus, error) {
	return i.store.ProjectSplitStatus(ctx, workspace, workspaceID)
}

func (m *DatabaseMaintenance) ProjectSplitStatus(ctx context.Context, workspace, workspaceID string) (ProjectSplitStatus, error) {
	return m.store.ProjectSplitStatus(ctx, workspace, workspaceID)
}

// ProjectSplitPass reports only batches known to have committed. After an
// error, use the database state when resuming, even if no batch was reported.
type ProjectSplitPass struct {
	Batches, Completed, Written int
	Exhausted                   bool
}

// RunProjectSplitPass performs bounded backfill on a serving pool. The
// deployment hold covers the existing phase, including pauses. A successful
// pass never advances a phase. An empty pass still requires the full scan.
func (s *SQLiteStore) RunProjectSplitPass(ctx context.Context, workspace, workspaceID string, maxBatches int, pause time.Duration, deployment ProjectSplitDeployment) (ProjectSplitPass, error) {
	return s.runHeldProjectPass(ctx, workspace, workspaceID, maxBatches, pause, deployment, projectSplitBackfill)
}

// RunProjectCompactPass converts a bounded number of phase 4 parents.
// Only the subsequent full scan can authorize advancing the phase.
func (s *SQLiteStore) RunProjectCompactPass(ctx context.Context, workspace, workspaceID string, maxBatches int, pause time.Duration, deployment ProjectSplitDeployment) (ProjectSplitPass, error) {
	return s.runHeldProjectPass(ctx, workspace, workspaceID, maxBatches, pause, deployment, projectSplitCompact)
}

func (s *SQLiteStore) runHeldProjectPass(ctx context.Context, workspace, workspaceID string, maxBatches int, pause time.Duration, deployment ProjectSplitDeployment, phase int) (ProjectSplitPass, error) {
	var empty ProjectSplitPass
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if deployment == nil || maxBatches < 1 || pause <= 0 || !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) {
		return empty, ErrMetadataRecordQuery
	}
	if !s.RecordJournalReady() {
		return empty, ErrRecordJournalUnavailable
	}
	if !s.db.projectSplitReads.Load() || !s.BoundedMetadataEnabled() || s.metadataResidency.work == nil {
		return empty, ErrBoundedMetadataCoverage
	}
	if err := checkMetadataSpoolSpace(0); err != nil {
		return empty, err
	}
	c := ProjectSplitChange{Workspace: workspace, WorkspaceID: workspaceID, From: phase, To: phase}
	release, err := deployment.HoldProjectSplit(ctx, s, c)
	if err != nil {
		return empty, err
	}
	if release == nil {
		return empty, ErrBoundedMetadataCoverage
	}
	defer release()
	var pass projectSplitPass
	switch phase {
	case projectSplitBackfill:
		pass, err = s.runProjectSplitPass(ctx, workspace, workspaceID, maxBatches, pause)
	case projectSplitCompact:
		pass, err = s.runProjectCompactPass(ctx, workspace, workspaceID, maxBatches, pause)
	default:
		return empty, ErrMetadataRecordQuery
	}
	return ProjectSplitPass{Batches: pass.batches, Completed: pass.completed, Written: pass.written, Exhausted: pass.exhausted}, err
}
