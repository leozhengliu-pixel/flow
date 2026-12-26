package store

import "context"

type lastPeerBuildKey struct{}

// RefreshProgress belongs to one load. A later request must take its own sample.
type RefreshProgress struct {
	mark, next *unpublishedWrite
	stamp      copyStamp
	access     string
}

func (p *RefreshProgress) Covers(s *SQLiteStore, workspace string) bool {
	return p.next != nil && s.metadataResidency.pending(workspace) == p.next && !s.installedBehind(workspace)
}

// Probe again before the last snapshot. The earlier builds can have raced
// with another miss, or with an access change this one will contain.
// An unanswered COMMIT ends with this sample too, as in an exact refresh. Its
// workspace keeps a pending mark until a quiet refresh compares SQL again.
func (s *SQLiteStore) withLastPeerBuild(ctx context.Context, workspace string, full bool) context.Context {
	if !PeerInstall(ctx) || workspaceReadPinned(ctx) {
		return ctx
	}
	p, _ := ctx.Value(settlingWriteKey{}).(*RefreshProgress)
	m := s.metadataResidency.pending(workspace)
	if m == nil || m.optional() {
		p = &RefreshProgress{mark: m}
	} else if p == nil || m.rebuild && !full || p.sample(ctx, s, workspace) != nil {
		return ctx
	} else {
		p.mark = m
	}
	return context.WithValue(ctx, lastPeerBuildKey{}, p)
}

func (p *RefreshProgress) sample(ctx context.Context, s *SQLiteStore, workspace string) error {
	var gaps int
	stamp, access, err := s.readAccessStamp(ctx, s.db, workspace, &gaps)
	p.stamp, p.access = stamp, access
	if err == nil && gaps != 0 {
		return ErrRecordJournalCoverage
	}
	return PreWriteDatabaseError(err)
}

// The publication statement checks the sampled generation and access epoch.
// Only the last complete build may advance a copy behind a moving SQL head.
func olderPeerBuild(ctx context.Context, base *metadataLogicalSource, baseBehind bool, build, current copyStamp) *RefreshProgress {
	p, _ := ctx.Value(lastPeerBuildKey{}).(*RefreshProgress)
	if p == nil || !metadataStampPrecedes(build, current) || base != nil && base.behind.Load() != baseBehind {
		return nil
	}
	if p.mark == nil || p.mark.optional() {
		if base == nil || baseBehind || !metadataStampPrecedes(base.committedStamp(), build) {
			return nil
		}
	} else if p.access == "" || p.stamp.workspaceID != build.workspaceID || build.revision < p.stamp.revision {
		return nil
	}
	return p
}

// WorkspaceCovers requires a complete copy through the request's first
// probe, with no intervening change to access.
func (s *SQLiteStore) WorkspaceCovers(workspace string, first, now PeerWorkspaceState) bool {
	r := s.metadataResidency
	if r == nil || !first.SameAccess(now) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	return source != nil && !source.behind.Load() && source.Stamp().workspaceID == first.WorkspaceID && source.Stamp().revision >= first.MetadataRevision
}

func (first PeerWorkspaceState) SameAccess(now PeerWorkspaceState) bool {
	return first.WorkspaceID != "" && first.WorkspaceID == now.WorkspaceID && first.epoch == now.epoch &&
		first.projectEvents == now.projectEvents && !first.unproven
}
