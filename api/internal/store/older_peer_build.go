package store

import "context"

type lastPeerBuildKey struct{}

// withLastPeerBuild marks the last attempt of a refresh that brings in other
// servers' commits. The mark ends with that refresh.
func withLastPeerBuild(ctx context.Context) context.Context {
	if !peerInstall(ctx) {
		return ctx
	}
	return context.WithValue(ctx, lastPeerBuildKey{}, true)
}

// canInstallOlderBuild reports whether a build may replace the installed copy
// although SQL is already at a later revision. Under steady commits no build
// would ever match SQL, so the last attempt keeps its progress: a complete
// copy at one exact, newer revision than the installed one. It is installed
// with that revision, so nothing takes it for current. A reader accepts it
// only through WorkspaceCovers.
//
// base is the installed source the attempt started from; the caller has
// checked under the write lock that it is still installed. A general miss
// may include a commit newer than the build. Key activity alone can wait
// while the prefix advances. The worker keeps its outstanding mark.
func (s *SQLiteStore) canInstallOlderBuild(ctx context.Context, workspace string, base *metadataLogicalSource, baseBehind bool, build *coldPublishState, head int64, current copyStamp) bool {
	if last, _ := ctx.Value(lastPeerBuildKey{}).(bool); !last || base == nil || baseBehind || base.behind.Load() {
		return false
	}
	if mark, ok := s.metadataResidency.unpublished.Load(workspace); ok && !mark.(*unpublishedWrite).keyOnly {
		return false
	}
	if build.projectPhase >= projectSplitCompact && (build.journal == nil || build.journal.head != head || !build.settledProjectJournal(head)) {
		return false
	}
	s.metadataResidency.mu.Lock()
	policy := s.metadataResidency.stamps[workspace]
	s.metadataResidency.mu.Unlock()
	return metadataStampPrecedes(build.stamp, current) && !metadataStampPrecedes(build.stamp, policy) && base.committedStamp().workspaceID == build.stamp.workspaceID &&
		base.committedStamp().revision < build.stamp.revision
}

// keepMissedCommit runs after an older build replaced base. A write of this
// server can have marked base between the check and the replacement. The build
// may lack that write, so readers must still refresh first.
func (s *SQLiteStore) keepMissedCommit(workspace string, base *metadataLogicalSource) {
	if base.behind.Load() {
		s.markUnpublished(workspace)
	}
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
	if !now.split {
		return true
	}
	boundary := source.projectBoundary.Load()
	if now.phase < projectSplitCompact && boundary == nil {
		return true
	}
	return now.generation != "" && boundary != nil &&
		boundary.projectPhase == now.phase && boundary.stamp == installed && boundary.workspace == workspace &&
		boundary.generation == now.generation && boundary.journal != nil && boundary.journal.head >= first.Head &&
		boundary.journal.epoch == now.epoch
}

// SameAccess reports whether first can still stand for the start of a request
// at the later probe now: the same workspace, no change of access since, and
// a journal that was complete then.
func (first PeerWorkspaceState) SameAccess(now PeerWorkspaceState) bool {
	return first.WorkspaceID != "" && first.WorkspaceID == now.WorkspaceID && first.epoch == now.epoch &&
		first.split == now.split && !first.unproven
}
