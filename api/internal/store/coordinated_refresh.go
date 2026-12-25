package store

import (
	"context"
	"errors"
	"strings"
)

// Refresh a coordinated writer before either lock is acquired. A missing
// publication or an unprovable delta may require full recovery. Share the
// build slot and recheck after waiting for it. Installation races and SQL
// failures must not be turned into a second, more expensive build.
func (s *SQLiteStore) refreshCoordinatedSource(ctx context.Context, workspace string) error {
	return s.refreshCoordinatedSourceWithRetry(ctx, workspace, false)
}

func (s *SQLiteStore) refreshCoordinatedSourceWithRetry(ctx context.Context, workspace string, discussion bool) error {
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx = wholeWorkspaceContext(context.WithValue(ctx, peerInstallKey{}, false))
	if discussion {
		ctx = withDiscussionBuild(ctx)
	}
	var refused *metadataLogicalSource
	if s.metadataResidency != nil {
		refused = s.publicationDirectory(workspace)
	}
	initial := s.RefreshInstalledMetadataSource(ctx, workspace)
	if initial == nil || (!s.metadataResidency.requireCoverage && s.testViewOwner == nil) || ctx.Value(refreshWithoutWaitKey{}) != nil || errors.Is(initial, errResidentReloadRace) || !errors.Is(initial, errMutationCopyStale) {
		return initial
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.recoverCoordinatedSource(ctx, workspace, discussion, refused, initial)
}

// publicationDirectory identifies the known directory, nil without one. Only
// compare the result: it is not retained.
func (s *SQLiteStore) publicationDirectory(workspace string) *metadataLogicalSource {
	coldPublishKnownMu.Lock()
	defer coldPublishKnownMu.Unlock()
	return coldPublishKnownStates[coldLabelCacheKey{s.metadataResidency, workspace}].source
}

// recoverCoordinatedSource takes the build slot after a delta was refused
// with initial, when the known directory was refused.
func (s *SQLiteStore) recoverCoordinatedSource(ctx context.Context, workspace string, discussion bool, refused *metadataLogicalSource, initial error) error {
	ctx, unlock, err := s.metadataResidency.reloadBuilds.acquireReload(ctx, workspace, reloadBuildRole(ctx, "coordinated"))
	if err != nil {
		return err
	}
	defer unlock()
	markBuildPhase(ctx, "recheck")
	if err := s.checkResidentMutationCopy(ctx, workspace); !errors.Is(err, errMutationCopyStale) {
		return err
	}
	if s.metadataResidency.requireCoverage {
		// Whoever held the slot may have rebuilt the directory, and another
		// write may have landed since. Catch up from that shared build. A
		// discussion reopens its authorization below instead.
		if known := s.publicationDirectory(workspace); !discussion && known != nil && known != refused &&
			!coldIncrementalDisabled.Load() && ctx.Value(coldReloadFullKey{}) == nil {
			err := s.reloadPublicationInSlot(ctx, workspace, true, false)
			if errors.Is(err, errResidentReloadRace) {
				return errors.Join(ErrDatabaseWriteBusy, errMutationCopyStale, err)
			}
			if !errors.Is(err, errMutationCopyStale) && !errors.Is(err, errColdPublishInexact) {
				return err
			}
			refused, initial = known, err
		}
		reason := refreshFallbackReason(refused != nil, initial)
		if discussion && canRetryFullReload(ctx) && !coldIncrementalDisabled.Load() && ctx.Value(coldReloadFullKey{}) == nil {
			noteColdPublishFallback(reason)
			err = s.recoverDiscussionSource(ctx, workspace)
		} else {
			noteColdPublishFallback(reason)
			_, err = s.reloadResidentWorkspaceOptimistic(ctx, workspace)
		}
	} else {
		// A selected test view has no coverage claim. Only recover a
		// logical source the view already owns, never a policy-only probe.
		r := s.metadataResidency
		r.mu.Lock()
		logical := r.logical[workspace] != nil
		r.mu.Unlock()
		if !logical {
			return errMutationCopyStale
		}
		err = s.reloadResidentWorkspaceLogical(context.WithValue(ctx, optimisticResidentReloadKey{}, true), workspace, true)
	}
	if errors.Is(err, errResidentReloadRace) {
		// Nothing was written. Keep the conflict and signal a safe retry.
		return errors.Join(ErrDatabaseWriteBusy, errMutationCopyStale, err)
	}
	return err
}

// refreshFallbackReason names why a refresh rebuilds in full. The counter
// keeps the part before the colon (coldPublishFallbacks).
func refreshFallbackReason(directory bool, err error) string {
	if !directory {
		return "refresh without directory"
	}
	if _, reason, ok := strings.Cut(err.Error(), errColdPublishInexact.Error()+": "); ok {
		reason, _, _ = strings.Cut(reason, "\n")
		return "refresh " + reason
	}
	return "refresh unusable directory"
}

func (s *SQLiteStore) recoverDiscussionSource(ctx context.Context, workspace string) error {
	full := context.WithValue(ctx, optimisticResidentReloadKey{}, true)
	return s.reloadResidentWorkspaceLogical(full, workspace, false)
}

func canRetryFullReload(ctx context.Context) bool {
	return ctx.Value(documentSaveCatchUpKey{}) == nil && ctx.Value(authorizationSnapshotKey{}) == nil &&
		ctx.Value(metadataRecordScopeKey{}) == nil && !workspaceReadPinned(ctx)
}
