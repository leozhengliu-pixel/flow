package store

import "context"

// RepairProjectSplitDisplay upgrades one visited parent under the same
// deployment hold as a compact pass. A lost acknowledgement is safe to
// retry. An already verified row incurs no write or cursor change.
func (s *SQLiteStore) RepairProjectSplitDisplay(ctx context.Context, workspace, workspaceID, id string, deployment ProjectSplitDeployment) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if deployment == nil || !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) || !validProjectChildID(id) {
		return false, ErrMetadataRecordQuery
	}
	if !s.RecordJournalReady() {
		return false, ErrRecordJournalUnavailable
	}
	if !s.db.projectSplitReads.Load() || !s.BoundedMetadataEnabled() || s.metadataResidency.work == nil {
		return false, ErrBoundedMetadataCoverage
	}
	if err := checkMetadataSpoolSpace(0); err != nil {
		return false, err
	}
	release, err := deployment.HoldProjectSplit(ctx, s, ProjectSplitChange{workspace, workspaceID, projectSplitCompact, projectSplitCompact})
	if err != nil {
		return false, err
	}
	if release == nil {
		return false, ErrBoundedMetadataCoverage
	}
	defer release()
	b, err := s.prepareCompactTarget(ctx, workspace, workspaceID, id)
	if err != nil {
		return false, err
	}
	defer b.owner.Close()
	if b.verified {
		return false, ctx.Err()
	}
	if err := s.applyProjectCompact(ctx, b); err != nil {
		return false, err
	}
	return true, nil
}
