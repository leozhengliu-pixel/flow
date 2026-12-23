package store

import (
	"context"
	"io"

	"flow/api/internal/domain"
)

// Diagnostics never return a reusable scan. Under a deployment hold,
// every parent mutation and child mutation must be journaled and fenced
// by the phase row. Each snapshot has the same generation, head and
// checkpoint with no unnumbered writes. A phase-exclusive recheck thus
// either excludes the last writer or sees its commit and rejects the scan.
// Untracked maintenance, even a same-size edit, invalidates this proof.
func (s *SQLiteStore) verifyProjectSplitFinal(ctx context.Context, change ProjectSplitChange) error {
	if !validProjectFinalChange(change) {
		return ErrMetadataRecordQuery
	}
	return s.scanProjectSplitPhase(ctx, change.Workspace, change.WorkspaceID, change.From, nil)
}

func validProjectFinalChange(c ProjectSplitChange) bool {
	return (c.From == projectSplitReadRows || c.From == projectSplitCompact) && c.To == c.From+1 &&
		validProjectChildID(c.Workspace) && validProjectSplitWorkspace(c.WorkspaceID)
}

// AdvanceProjectSplitFinal performs one of the two final transitions
// under an external deployment hold. Neither a completed pass nor a
// locally prepared reader pool is a deployment certificate.
func (s *SQLiteStore) AdvanceProjectSplitFinal(ctx context.Context, change ProjectSplitChange, deployment ProjectSplitDeployment) error {
	return s.switchProjectSplitFinal(ctx, change, deployment)
}

func (s *SQLiteStore) switchProjectSplitFinal(ctx context.Context, change ProjectSplitChange, deployment ProjectSplitDeployment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deployment == nil || !validProjectFinalChange(change) {
		return ErrMetadataRecordQuery
	}
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	if !s.db.projectSplitReads.Load() || !s.BoundedMetadataEnabled() || s.metadataResidency.work == nil {
		return ErrBoundedMetadataCoverage
	}
	if err := checkMetadataSpoolSpace(0); err != nil {
		return err
	}
	return s.scanProjectSplitPhase(ctx, change.Workspace, change.WorkspaceID, change.From, projectSplitPhaseReaders{s, change, deployment})
}

func (s *SQLiteStore) checkFinalProject(ctx context.Context, tx *sqlTx, workspace, id string, from int) error {
	size, _, err := s.projectSplitParentHead(ctx, tx, workspace, id, "", "")
	if err != nil {
		return err
	}
	if size <= 0 || size > metadataLogicalFrameBytes {
		return ErrMetadataWorkBudget
	}
	b := projectCompactAttempt{workspace: workspace, project: id}
	if _, err := b.progressVersion(ctx, tx, ""); err != nil {
		return err
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if from == projectSplitCompact {
		// Only this sentinel certifies a verified expansion. A nil error
		// describes a legacy parent that could still be compacted.
		err := owner.writeCompactProject(ctx, tx, workspace, id, io.Discard)
		if err == errProjectAlreadyCompact {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		return errProjectSplitMismatch
	}
	if from != projectSplitReadRows {
		return ErrConcurrentWrite
	}
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return err
	}
	if tx.dialect == "sqlite" {
		if err := rejectCompactProjectAliases(ctx, tx, workspace, id); err != nil {
			return err
		}
	}
	release, err := owner.retain(ctx, 6<<20)
	if err != nil {
		return err
	}
	plan := legacyMetadataWritePlan{store: s, tx: tx, workspace: workspace}
	spool, err := plan.agentSessionCanonicalSpool(ctx, owner, id, "projects")
	release()
	if err != nil {
		return err
	}
	defer spool.Close()
	if spool.bytes != size {
		return errProjectSplitMismatch
	}
	// Simulate the exact next-phase codec on this same immutable spool.
	// Reject a marker in phase 3 even when it could be expanded successfully.
	index, err := projectSplitCompactHeader(ctx, legacySessionSpoolPart(spool), id, projectSplitCompact)
	if err != nil {
		return err
	}
	if index.compact {
		return errProjectSplitMismatch
	}
	l := largeProjectBackfill{owner: owner, spool: spool, workspace: workspace, child: domain.Project{ID: id}}
	marker, err := l.compactProjectEvidence(ctx, tx, index)
	if err != nil {
		return err
	}
	if err := checkProjectSplitDisplay(ctx, tx, workspace, index, marker); err != nil {
		return err
	}
	// Count the real encoder output without retaining another project.
	w := projectSplitCompactWriter{ctx: ctx, out: io.Discard}
	if err := w.compact(index, marker); err != nil {
		return err
	}
	expected, err := index.compactBytes(marker)
	if err != nil {
		return err
	}
	if w.written != int64(expected) {
		return errProjectSplitMismatch
	}
	if w.written <= 0 || w.written > projectSplitBatchBytes {
		return ErrMetadataWorkBudget
	}
	return ctx.Err()
}
