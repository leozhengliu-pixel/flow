package store

import (
	"context"
	"errors"
)

// The installed revision matched the snapshot, but its compact directory
// could not be reused. Preserve the underlying refusal for other callers.
type currentProjectReuseError struct{ error }

func (e *currentProjectReuseError) Unwrap() error { return e.error }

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
	initial := s.RefreshInstalledMetadataSource(ctx, workspace)
	if initial == nil || (!s.metadataResidency.requireCoverage && s.testViewOwner == nil) || ctx.Value(refreshWithoutWaitKey{}) != nil || errors.Is(initial, errResidentReloadRace) || !errors.Is(initial, errMutationCopyStale) {
		return initial
	}
	if err := ctx.Err(); err != nil {
		return err
	}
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
		if discussion && canRetryFullReload(ctx) && !coldIncrementalDisabled.Load() && ctx.Value(coldReloadFullKey{}) == nil {
			// The recheck no longer matches. The first refusal was about
			// a different observation, not a failed delta to this revision.
			// Reopen authorization or the mutation in its existing retry loop.
			var refused *currentProjectReuseError
			if errors.As(initial, &refused) {
				return errors.Join(errMutationCopyStale, errResidentReloadRace)
			}
			err = s.recoverDiscussionSource(ctx, workspace)
		} else {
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

// A peer can advance SQL while we normalize the private image. Patch it
// at most once before releasing the build slot. Keep writer admission and
// queue order, and never publish the intermediate image to other waiters.
func (s *SQLiteStore) recoverDiscussionSource(ctx context.Context, workspace string) error {
	var retry fullReloadRetry
	defer retry.release()
	full := context.WithValue(ctx, optimisticResidentReloadKey{}, true)
	err := s.recoverResidentWorkspace(full, workspace, false, &retry)
	if !errors.Is(err, errResidentReloadRace) || retry.known.source == nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	err = s.installFromPublication(ctx, workspace, false, true, nil, retry.known, &retry)
	return fullRetryResult(ctx, err)
}
