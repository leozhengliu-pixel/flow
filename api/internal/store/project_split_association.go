package store

import (
	"context"

	"flow/api/internal/domain"
)

// The event has no progress series. A partial install replaces the whole
// project and needs the series too. Choose the install path just once.
type projectResourceAssociation struct {
	exact, compact bool
	image          projectResourceImage
	marker         projectSplitCompactMarker
	progress       *domain.Project
	display        *projectSplitDisplayRefs
	usersVersion   int64
}

// Size probes and batched child fetches must share a snapshot. End each
// transaction before beginning the next so a single connection suffices.
// The returned patch uses a.tx at execution, after the normal writer fences.
func (r *projectResourceAssociation) prepare(ctx context.Context, a *smallRecordAttempt, f *projectResourceFence, updated domain.Project, phase int) (func() error, error) {
	if !a.store.db.projectSplitReads.Load() {
		return nil, errProjectChildRows
	}
	if a.tx.dialect != "sqlite" {
		if err := a.restartResourceTx(ctx, true); err != nil {
			return nil, err
		}
	}
	id := f.project.ID
	patch, err := a.splitResourcePatch(ctx, id, updated, phase, r)
	if err != nil {
		return nil, err
	}
	if r.image.version != f.version || r.image.generation != f.generation {
		return nil, ErrConcurrentWrite
	}
	if r.display != nil {
		// Bind both event images to the same directory snapshot as the
		// parent. Its version is pinned again in the write transaction.
		if r.display.leadID != "" || r.display.creator {
			r.usersVersion, err = displayDirectoryVersion(ctx, a.tx, a.workspace, "")
			if err != nil {
				return nil, err
			}
			if r.usersVersion <= 0 {
				return nil, ErrRecordJournalCoverage
			}
		}
		if err := r.display.restore(ctx, a.owner, a.tx, a.workspace, &f.project); err != nil {
			return nil, err
		}
	}
	if r.compact {
		shape := r.marker.shape
		comments, revisions, err := a.owner.readProjectSplitContent(ctx, a.tx, a.workspace, id, shape.projectSplitContentShape)
		if err != nil {
			return nil, err
		}
		milestones, err := a.owner.readProjectSplitMilestones(ctx, a.tx, a.workspace, id, shape.milestones, shape.milestonesNil)
		if err != nil {
			return nil, err
		}
		f.project.Comments, f.project.DescriptionRevisions, f.project.Milestones = comments, revisions, milestones
	}
	if !r.exact {
		progress, err := a.store.readProjectSplitProgress(ctx, a.tx, a.owner, a.workspace, id)
		if err != nil {
			return nil, err
		}
		if err := a.store.verifyProjectSplitProgress(ctx, a.tx, a.workspace, progress); err != nil {
			return nil, err
		}
		if r.compact && progressPresence(progress)&^r.marker.mask != 0 {
			return nil, errProjectSplitMismatch
		}
		r.progress = progress
	}
	if a.tx.dialect != "sqlite" {
		if err := a.restartResourceTx(ctx, false); err != nil {
			return nil, err
		}
	}
	return patch, nil
}

func (a *smallRecordAttempt) restartResourceTx(ctx context.Context, snapshot bool) error {
	if err := a.tx.Rollback(); err != nil {
		return err
	}
	options := a.store.recordTxOptions()
	if snapshot {
		options = metadataReadOptions(a.tx.dialect)
	}
	tx, err := a.store.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	a.tx = tx
	return nil
}
