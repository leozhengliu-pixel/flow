package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"flow/api/internal/coordination"
	"flow/api/internal/store"
)

var errSyncPageUncacheable = errors.New("sync page could not be cached")

const syncIssueHistoryKind = "issue_field_history"

func cacheableSyncPage(page store.CommittedPage) bool {
	if len(page.Transactions) == 0 {
		return false
	}
	for _, change := range page.Transactions {
		if len(change.Records) == 0 || len(change.Invalidations) != 0 {
			return false
		}
		for _, record := range change.Records {
			// Issue upserts are projected from canonical SQL. Metadata reads
			// can depend on a local installed view, and deletion events can
			// be pruned separately from the record journal.
			if record.Deleted || record.Key.Kind != "issues" && record.Key.Kind != syncIssueHistoryKind {
				return false
			}
		}
	}
	return true
}

func (s *server) sharedSyncPage(ctx context.Context, access store.EventAccess, page store.CommittedPage, after string, limit int, encoding *realtimeJSONEncoding, project func(context.Context) (syncV2ChangesResponse, error)) (syncV2ChangesResponse, error) {
	fingerprint := access.PermissionFingerprint()
	pageInput, release, err := s.marshalSyncJSON(ctx, page)
	if release != nil {
		defer release()
	}
	if err != nil || fingerprint == "" {
		return project(ctx)
	}
	version := access.SourceVersion()
	stamp := fmt.Sprintf("1.%s.%d.%d", page.Head, version.Metadata, version.Issues)
	if pinnedSyncChanges(ctx) {
		// Keep snapshot projections separate from live readers during rollout.
		stamp = "snapshot." + stamp
		ctx = coordination.WithoutCacheFillWait(ctx)
	}
	key := s.coordinator.SharedCacheKey(access.WorkspaceKey(), "sync-page", stamp, version.WorkspaceID,
		access.AuthzEpoch, access.PrincipalID, access.CredentialScope, fingerprint, after, strconv.Itoa(limit), string(pageInput))
	var result syncV2ChangesResponse
	computed := false
	// The cache consumes the encoded page after its compute callback returns.
	var releasePage func()
	defer func() {
		if releasePage != nil {
			releasePage()
		}
	}()
	raw, _, err := s.coordinator.SharedCacheDo(ctx, key, func(ctx context.Context) ([]byte, error) {
		var err error
		result, err = project(ctx)
		computed = true
		if err != nil {
			return nil, err
		}
		for _, transaction := range result.Transactions {
			// Issue field history always produces an invalidation. Any other
			// invalidation could be a fallback for transient budget pressure.
			if len(transaction.Invalidations) != 0 && !slices.Contains(transaction.Invalidations, syncIssueHistoryKind) {
				return nil, errSyncPageUncacheable
			}
		}
		raw, release, err := s.marshalSyncJSON(ctx, result)
		releasePage = release
		if errors.Is(err, store.ErrMetadataWorkBudget) {
			return nil, errSyncPageUncacheable
		}
		return raw, err
	})
	if errors.Is(err, errSyncPageUncacheable) {
		if computed {
			return result, nil
		}
		return project(ctx)
	}
	if err != nil {
		return result, err
	}
	if !computed {
		if len(raw) > syncV2DeltaBytes {
			return project(ctx)
		}
		if encoding.budget != nil {
			work, err := store.MetadataJSONDecodeWork(ctx, raw)
			if err != nil || !encoding.budget.acquire(int64(work)) {
				return project(ctx)
			}
			encoding.held += int64(work)
		}
		if json.Unmarshal(raw, &result) != nil || pinnedSyncChanges(ctx) && !syncCacheMatchesPage(result, page) {
			result = syncV2ChangesResponse{}
			encoding.close()
			return project(ctx)
		}
	}
	// Check again at delivery, including after a leader's Redis write.
	return result, s.validateSyncProjection(ctx, access)
}

// The cache key includes the principal, permission fingerprint, source
// version, requested cursor and exact input page. The returned cursor must
// end on that page, even if invisible changes were scanned or encoding
// stopped at a transaction boundary.
func syncCacheMatchesPage(result syncV2ChangesResponse, page store.CommittedPage) bool {
	if result.ResyncRequired || result.Head != page.Head || result.AuthzEpoch != page.AuthzEpoch {
		return false
	}
	visible := 0
	for _, change := range page.Transactions {
		if visible < len(result.Transactions) && result.Transactions[visible].Seq == change.Seq {
			if result.Transactions[visible].TxID != change.TxID {
				return false
			}
			visible++
		}
		if result.Next == change.Seq {
			return visible == len(result.Transactions) && result.HasMore == (page.HasMore || result.Next != page.Next)
		}
	}
	return visible == len(result.Transactions) && result.Next == page.Next && result.HasMore == page.HasMore
}
