package store

import (
	"context"
	"errors"
)

// One private handoff between consecutive attempts in the same build slot.
// The installed source is only compared for identity, never borrowed.
type fullReloadRetry struct {
	known  coldPublishKnown
	base   *metadataLogicalSource
	stamp  copyStamp
	head   int64
	behind bool
	floor  copyStamp
}

// The private snapshot must precede the local commit. A new SQL
// transaction will prove the full interval up to at least current.
func canRetryAfterLocalInstall(snapshot, current, receipt, policy copyStamp, applied, head int64) bool {
	return metadataStampPrecedes(snapshot, receipt) && receipt.workspaceID == current.workspaceID &&
		receipt.revision <= current.revision && policy.workspaceID == current.workspaceID &&
		policy.revision >= -1 && policy.revision <= current.revision && applied >= 0 && applied <= head
}

func canRetryFullReload(ctx context.Context) bool {
	return ctx.Value(archiveCheckpointKey{}) == nil &&
		ctx.Value(documentSaveCatchUpKey{}) == nil && ctx.Value(authorizationSnapshotKey{}) == nil &&
		ctx.Value(metadataRecordScopeKey{}) == nil && !workspaceReadPinned(ctx)
}

func (r *fullReloadRetry) release() {
	if r.known.source != nil {
		r.known.source.Release()
		*r = fullReloadRetry{}
	}
}

func (s *SQLiteStore) retryFromFullReload(ctx context.Context, workspace string, retry *fullReloadRetry) error {
	err := s.installFromPublication(ctx, workspace, true, false, nil, retry.known, retry)
	if errors.Is(err, errResidentReloadRace) {
		if trace := workspaceReloadTrace(ctx); trace != nil {
			trace.DeltaRaces++
		}
	}
	return fullRetryResult(ctx, err)
}

func fullRetryResult(ctx context.Context, err error) error {
	// A patch can exceed the per-operation work limit even when the
	// streaming recovery fits. Keep its original final attempt.
	if errors.Is(err, errColdPublishInexact) || errors.Is(err, errMutationCopyStale) || errors.Is(err, ErrMetadataWorkBudget) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errResidentReloadRace
	}
	return err
}
