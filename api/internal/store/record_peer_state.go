package store

import (
	"context"
	"strconv"
)

// PeerWorkspaceState is a SQL authority check, including writes that committed
// before their event was sequenced or their Redis notification was published.
type PeerWorkspaceState struct {
	WorkspaceID         string
	Head                int64
	EventHead           int64
	MetadataRevision    int64
	InstalledRevision   int64 // -1 if unknown
	InstalledPolicyHead int64 // -1 if unknown
	Current             bool
	AuthzEpoch          string
	Pending             bool
	generation          string
	logical             copyStamp
}

func (s *SQLiteStore) WorkspacePeerState(ctx context.Context, workspace string) (PeerWorkspaceState, error) {
	var result PeerWorkspaceState
	if _, pinned := ctx.Value(workspaceReadKey{}).(workspaceRead); pinned {
		// This context routes SQL through an older read transaction. Its
		// caller must release it before making a new authorization decision.
		return result, ErrPeerSnapshotRequired
	}
	var stamp copyStamp
	var epoch int64
	err := s.db.QueryRowContext(ctx, `SELECT w.workspace_id,(SELECT COALESCE(SUM(r.revision),0) FROM workspace_cache_revisions r WHERE r.workspace_key=w.workspace_key AND r.kind=?),COALESCE(j.head,0),COALESCE(e.head,0),COALESCE(a.epoch,0),EXISTS(SELECT 1 FROM domain_event_sequencing q WHERE q.workspace_id=w.workspace_id),COALESCE((SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1),'') FROM workspace_states w LEFT JOIN workspace_record_journal_heads j ON j.workspace_id=w.workspace_id LEFT JOIN workspace_event_seq e ON e.workspace_id=w.workspace_id LEFT JOIN workspace_authz_epochs a ON a.workspace_id=w.workspace_id WHERE w.workspace_key=?`, cacheKindMetadata, workspace).Scan(&stamp.workspaceID, &stamp.revision, &result.Head, &result.EventHead, &epoch, &result.Pending, &result.generation)
	if err != nil {
		return result, err
	}
	result.WorkspaceID = stamp.workspaceID
	result.AuthzEpoch = strconv.FormatInt(epoch, 10)
	result.MetadataRevision, result.InstalledRevision, result.InstalledPolicyHead = stamp.revision, -1, -1
	copy, ok := s.copyRevisionOf(workspace)
	if ok && copy.workspaceID == stamp.workspaceID {
		result.InstalledRevision = copy.revision
	}
	result.Current = ok && copy.workspaceID == stamp.workspaceID && copy.revision == stamp.revision
	if s.metadataResidency != nil {
		policy, head, known := s.residentStamp(workspace)
		if known && policy.workspaceID == stamp.workspaceID {
			result.InstalledRevision, result.InstalledPolicyHead = policy.revision, head
		}
		result.Current = known && policy == stamp
		if !result.Current {
			// HOT bounded writers can install an exact logical generation
			// without rebuilding the resident policy projection. The
			// logical source is still the installed metadata that bounded
			// readers use, so its exact stamp is sufficient for freshness.
			s.metadataResidency.mu.Lock()
			source := s.metadataResidency.logical[workspace]
			if source != nil && !source.behind.Load() {
				logical := source.Stamp()
				if logical.workspaceID == stamp.workspaceID {
					result.logical = logical
					result.InstalledRevision = max(result.InstalledRevision, logical.revision)
				}
				result.Current = logical == stamp
			}
			s.metadataResidency.mu.Unlock()
		}
	}
	return result, nil
}

// SameAccess reports whether the request can still use its original target.
func (first PeerWorkspaceState) SameAccess(now PeerWorkspaceState) bool {
	return first.WorkspaceID != "" && first.WorkspaceID == now.WorkspaceID &&
		first.generation != "" && first.generation == now.generation &&
		first.AuthzEpoch == now.AuthzEpoch && first.MetadataRevision <= now.MetadataRevision
}

// Covers requires an exact logical copy that includes the request's first
// revision. InstalledRevision alone can describe just the policy projection.
func (now PeerWorkspaceState) Covers(first PeerWorkspaceState) bool {
	return first.SameAccess(now) && now.logical.workspaceID == first.WorkspaceID &&
		now.logical.revision >= first.MetadataRevision && now.logical.revision <= now.MetadataRevision
}
