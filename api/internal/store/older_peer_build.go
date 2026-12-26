package store

import "context"

type lastPeerBuildKey struct{}

// Sample SQL after all commits in the mark and before the last snapshot.
// A pre-commit revision sum can tie a concurrent writer on another shard.
// Each new miss changes the sequence, so a merged mark gets a fresh bound.
func (s *SQLiteStore) withLastPeerBuild(ctx context.Context, workspace string) context.Context {
	if !PeerInstall(ctx) || workspaceReadPinned(ctx) {
		return ctx
	}
	var last unpublishedWrite
	if value, ok := s.metadataResidency.unpublished.Load(workspace); ok {
		last = *value.(*unpublishedWrite)
		if last.local && !last.gap && !last.unknown && !last.reload {
			var err error
			last.required, last.access, err = s.readAccessStamp(ctx, s.db, workspace, nil)
			if err != nil {
				return ctx
			}
		}
	}
	return context.WithValue(ctx, lastPeerBuildKey{}, last)
}

// olderBuildMark returns a non-nil mark for a build that may be installed
// although SQL is already at a later revision. Under steady commits no build
// would ever match SQL, so the last attempt keeps its progress: a complete
// copy at one exact, newer revision than the installed one. It is installed
// with that revision, so nothing takes it for current. A reader accepts it
// through WorkspaceCovers or a gap check against the same access epoch.
//
// base is the installed source the attempt started from; the caller has
// checked under the write lock that it is still installed. A general miss
// may include a commit newer than the build. Key activity alone can wait
// while the prefix advances. The worker keeps its outstanding mark.
func (s *SQLiteStore) olderBuildMark(ctx context.Context, workspace string, base *metadataLogicalSource, baseBehind bool, build *coldPublishState, current copyStamp) *unpublishedWrite {
	last, ok := ctx.Value(lastPeerBuildKey{}).(unpublishedWrite)
	if !ok || base == nil || !metadataStampPrecedes(build.stamp, current) ||
		base.committedStamp().workspaceID != build.stamp.workspaceID || base.committedStamp().revision >= build.stamp.revision {
		return nil
	}
	r := s.metadataResidency
	r.mu.Lock()
	policy := r.stamps[workspace]
	r.mu.Unlock()
	if metadataStampPrecedes(build.stamp, policy) {
		return nil
	}
	mark, marked := r.unpublished.Load(workspace)
	if !marked || mark.(*unpublishedWrite).keyOnly {
		if baseBehind || base.behind.Load() {
			return nil
		}
		return &unpublishedWrite{}
	}
	pending := mark.(*unpublishedWrite)
	if pending.unknown || pending.reload || last.sequence != pending.sequence {
		return nil
	}
	if floor := pending.required; floor.workspaceID != "" && (floor.workspaceID != build.stamp.workspaceID || floor.revision > build.stamp.revision) {
		return nil
	}
	if pending.gap {
		// Only the refresh settling this exact gap can retire it. The
		// publication probe checks access in the same statement.
		first, gap := ctx.Value(gapProbeKey{}).(gapProbe)
		if !gap || ctx.Value(settlingWriteKey{}) != mark || !pending.local && (baseBehind || base.behind.Load()) ||
			first.stamp.workspaceID != build.stamp.workspaceID || build.stamp.revision < first.stamp.revision {
			return nil
		}
		if pending.local {
			// This probe follows the merged miss too. Keep its bound for
			// readers until an exact install settles the local mark.
			last.gap = false
			last.required, last.access = first.stamp, first.access
			return &last
		}
		return &unpublishedWrite{}
	}
	if last.access == "" ||
		last.required.workspaceID != build.stamp.workspaceID || last.required.revision > build.stamp.revision {
		return nil
	}
	access, err := s.AuthzEpoch(s.db.withCriticalReads(ctx), build.stamp.workspaceID)
	if err != nil || access != last.access {
		return nil
	}
	return &last
}

// keepMissedCommit runs after an older build replaced base. A write of this
// server can have marked base between the check and the replacement. The build
// may lack that write, so readers must still refresh first.
func (s *SQLiteStore) keepMissedCommit(workspace string, base *metadataLogicalSource) {
	if base.behind.Load() {
		s.markUnpublished(workspace)
	}
}

// InstalledMissedWrites checks the bound sampled by a successful raced
// refresh. A new miss replaces the mark and needs its own proof.
func (s *SQLiteStore) InstalledMissedWrites(workspace string) bool {
	r := s.metadataResidency
	r.mu.Lock()
	defer r.mu.Unlock()
	mark, ok := r.unpublished.Load(workspace)
	source := r.logical[workspace]
	if !ok || source == nil || source.behind.Load() {
		return false
	}
	pending := mark.(*unpublishedWrite)
	required := pending.required
	stamp := source.Stamp()
	return pending.access != "" && required.workspaceID != "" && required.workspaceID == stamp.workspaceID && stamp.revision >= required.revision
}

// WorkspaceCovers reports whether the installed copy includes everything that
// was committed when a request made its first probe, and whether access is
// still what it was then. now is a later probe of the same request. The
// conditions are those of PeerWorkspaceState.Current, with "at least the
// first probe" in place of "exactly SQL".
func (s *SQLiteStore) WorkspaceCovers(workspace string, first, now PeerWorkspaceState) bool {
	r := s.metadataResidency
	if r == nil || !first.SameAccess(now) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	if source == nil || source.behind.Load() {
		return false
	}
	installed := source.Stamp()
	if installed.workspaceID != first.WorkspaceID || installed.revision < first.MetadataRevision {
		return false
	}
	return true
}

// SameAccess reports whether first can still stand for the start of a request
// at the later probe now: the same workspace, no change of access since, and
// a journal that was complete then.
func (first PeerWorkspaceState) SameAccess(now PeerWorkspaceState) bool {
	return first.WorkspaceID != "" && first.WorkspaceID == now.WorkspaceID && first.epoch == now.epoch &&
		first.projectEvents == now.projectEvents && !first.unproven
}
