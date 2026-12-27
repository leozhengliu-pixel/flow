package store

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

type metadataLogicalReadKey struct{}

type metadataLogicalRead struct {
	database  *sqlDatabase
	workspace string
	source    *metadataLogicalSource
	owner     *InstalledMetadataRead
}

func metadataLogicalUnpinnedContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataLogicalReadKey{}, nil)
}

// The caller owns the returned reference independently of later installations.
func (s *SQLiteStore) retainMetadataLogicalSource(ctx context.Context, workspace string) (*metadataLogicalSource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireUnpinnedWorkspace(ctx); err != nil {
		return nil, err
	}
	writing, _ := ctx.Value(scopedMetadataWriteKey{}).(bool)
	if !writing {
		if read, ok := ctx.Value(metadataLogicalReadKey{}).(metadataLogicalRead); ok {
			if workspace == "" {
				workspace = read.workspace
			}
			if read.database != s.db || read.workspace != workspace || read.owner == nil {
				return nil, ErrMetadataRecordQuery
			}
			return read.owner.retainSource(ctx, workspace)
		}
	}
	r := s.metadataResidency
	if r == nil {
		return nil, ErrBoundedMetadataCoverage
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	if source == nil {
		return nil, ErrBoundedMetadataCoverage
	}
	if err := source.Retain(); err != nil {
		return nil, err
	}
	return source, nil
}

// Installation takes the candidate's reference. Prepare it before SQL commit;
// replacing the source afterward cannot allocate or fail.
func (s *SQLiteStore) installMetadataLogicalSourceTimed(ctx context.Context, workspace string, candidate *metadataLogicalSource, last ...bool) {
	defer telemetry.Begin(ctx, telemetry.MetadataInstall).End()
	s.installMetadataLogicalSource(workspace, candidate, last...)
}

func (s *SQLiteStore) installMetadataLogicalSource(workspace string, candidate *metadataLogicalSource, last ...bool) {
	s.installLogicalCandidate(workspace, candidate, nil, nil, last...)
}

// A fenced candidate can be based on a partial image. Compare that image
// under the same locks as the swap so no intervening install gets replaced.
func (s *SQLiteStore) installLogicalCandidate(workspace string, candidate, expected *metadataLogicalSource, policy *fencedViewerPolicy, last ...bool) {
	if retired := s.swapLogicalCandidate(workspace, candidate, expected, policy, swapCommitted, last...); retired != nil {
		retired.Release()
	}
}

type logicalSwapMode uint8

const (
	swapCommitted logicalSwapMode = iota
	swapExact
	swapMaintenance
)

// Return the displaced or rejected reference to the caller. Final cleanup
// may close a spool, so it must happen after the install locks are released.
func (s *SQLiteStore) swapLogicalCandidate(workspace string, candidate, expected *metadataLogicalSource, policy *fencedViewerPolicy, mode logicalSwapMode, last ...bool) *metadataLogicalSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.metadataResidency
	r.mu.Lock()
	// A maintenance snapshot may advance a lagging base, but it has no
	// new commit to report if another install won the race.
	if mode != swapCommitted && (r.logical[workspace] != expected || mode == swapExact && expected.behind.Load() ||
		metadataStampPrecedes(candidate.committedStamp(), r.stamps[workspace]) ||
		mode == swapMaintenance && metadataStampPrecedes(candidate.committedStamp(), expected.committedStamp())) {
		r.mu.Unlock()
		return candidate
	}
	if r.logical == nil {
		r.logical = map[string]*metadataLogicalSource{}
	}
	previous := r.logical[workspace]
	committed := candidate.committedStamp()
	// A logical-only patch can advance while the full writer holds writeMu,
	// and is exact when it committed first. Keep the committed policy: it is
	// newer than the installed one, even if its own base was partial. Neither
	// image can certify the combined result until refresh.
	if policy != nil && policy.fullWrite && expected != nil && previous != nil && previous != expected &&
		previous.Stamp().workspaceID == committed.workspaceID &&
		(r.stamps[workspace] == expected.Stamp() || metadataStampPrecedes(r.stamps[workspace], committed)) &&
		!preferExactMetadata(previous, candidate, committed) {
		if newer := previous.committedStamp(); metadataStampPrecedes(committed, newer) {
			committed = newer
		}
		candidate.stampCommitted(committed, false, true, false)
		expected = previous
	}
	if preferExactMetadata(previous, candidate, committed) || metadataStampPrecedes(committed, r.stamps[workspace]) ||
		previous != nil && metadataStampPrecedes(committed, previous.committedStamp()) {
		if markDroppedCommit(previous, candidate) {
			r.markUnpublishedLocked(workspace, unpublishedWrite{})
		}
		r.mu.Unlock()
		return candidate
	}
	// Concurrent writers on different revision shards can capture the same
	// sum. Without a checked base the exact prefix need not include the
	// commit already installed at that sum.
	if expected == nil && previous != nil && committed.revision >= 0 && previous.committedStamp() == committed &&
		previous.Stamp().revision < 0 && candidate.Stamp() == committed {
		previous.behind.Store(true)
		r.markUnpublishedLocked(workspace, unpublishedWrite{})
		r.mu.Unlock()
		return candidate
	}
	if expected != nil {
		if previous != expected {
			// Only a reloaded snapshot has evidence for the whole revision.
			// Writer forks do not inherit their base's fence state.
			if previous != nil && previous.Stamp().workspaceID == committed.workspaceID {
				state := previous.fenceState.Load()
				if state == nil || state.stamp != committed || previous.Stamp() != committed || candidate.behind.Load() {
					previous.behind.Store(true)
					r.markUnpublishedLocked(workspace, unpublishedWrite{})
				}
			}
			r.mu.Unlock()
			return candidate
		}
		if policy != nil {
			if _, err := boundedMetadataSize(r.policyLimit, r.policyBytes-r.policy[workspace], policy.cost); err != nil {
				// Another workspace used the remaining capacity after our
				// preflight. Keep the previous image and require catch-up.
				previous.behind.Store(true)
				r.markUnpublishedLocked(workspace, unpublishedWrite{})
				r.mu.Unlock()
				return candidate
			}
		}
		s.forgetCopyRevisionLocked(workspace)
	}
	if expected == nil && previous != nil && previous.behind.Load() && candidate.Stamp().revision >= 0 && previous.Stamp().workspaceID == committed.workspaceID {
		// The private writer checked its stamp before this swap. A missed
		// installation on its base still needs a new SQL snapshot.
		unknown := copyStamp{workspaceID: committed.workspaceID, revision: -1}
		if err := candidate.setPublicationStamp(unknown, committed, true, candidate.confirmed); err != nil {
			r.markUnpublishedLocked(workspace, unpublishedWrite{})
			r.mu.Unlock()
			return candidate
		}
		r.stamps[workspace], r.applied[workspace] = unknown, 0
	} else if previous != nil && previous.behind.Load() && candidate.Stamp().revision < 0 {
		// A patch of a generation that lacks a peer's commit still lacks it.
		candidate.behind.Store(true)
		if previous.lacksOwnCommit() && committed.revision < 0 {
			r.markUnpublishedLocked(workspace, unpublishedWrite{})
		}
	}
	if policy != nil {
		// The new cost fits the current policy limit. Swap the policy
		// only if the expected generation also won the comparison above.
		// A partial source carries the SQL commit in committedStamp(), but
		// the projected policy must never advertise that revision to reads.
		r.policyBytes += policy.cost - r.policy[workspace]
		r.policy[workspace] = policy.cost
		s.workspaces[workspace] = policy.data
		r.stamps[workspace], r.applied[workspace] = candidate.Stamp(), 0
	} else if expected != nil && previous == expected && !expected.behind.Load() && !candidate.behind.Load() &&
		candidate.Stamp().revision >= 0 && candidate.Stamp().workspaceID != "" &&
		candidate.Stamp().workspaceID == expected.Stamp().workspaceID &&
		r.stamps[workspace] == expected.Stamp() && r.policy[workspace] > 0 &&
		s.workspaces[workspace].Workspace.ID == candidate.Stamp().workspaceID &&
		sameLogicalPolicyFields(expected, candidate) {
		r.stamps[workspace], r.applied[workspace] = candidate.Stamp(), 0
	}
	r.logical[workspace] = candidate
	r.coldImages.installed(workspace, candidate.Stamp())
	if candidate.behind.Load() && committed.revision >= 0 || candidate.Stamp().revision < 0 && r.localRepair() != nil {
		r.markUnpublishedLocked(workspace, unpublishedWrite{})
	} else if previous == nil && s.SaveCatchUpPending(workspace) {
		r.wakeRepair(workspace)
	}
	if len(last) != 0 && last[0] {
		s.lastWorkspaceKey = workspace
	}
	r.mu.Unlock()
	return previous
}

func sameLogicalPolicyFields(a, b *metadataLogicalSource) bool {
	if a == nil || b == nil {
		return false
	}
	for _, name := range append(metadataLogicalPolicyFields(), "workspace", "viewer", "viewerRole") {
		i, _, ok := metadataLogicalField(name)
		if !ok || i >= len(a.fields) || i >= len(b.fields) || a.fields[i].unavailable || a.fields[i] != b.fields[i] {
			return false
		}
	}
	return true
}

// A later exact copy covers a confirmed commit. A failed check leaves
// only the pre-commit sum, so even a later copy may need a refresh.
// The caller holds the residency lock.
func markDroppedCommit(installed, candidate *metadataLogicalSource) bool {
	if installed == nil {
		return false
	}
	stamp := installed.Stamp()
	if stamp.workspaceID != candidate.committedStamp().workspaceID {
		return false
	}
	if stamp.revision >= 0 && (candidate.confirmed || candidate.Stamp().revision >= 0 && !candidate.behind.Load()) {
		return false
	}
	installed.behind.Store(true)
	return true
}

// An exact copy at a revision observed after commit includes that write.
// A pre-commit sum alone cannot establish this on a tie.
func preferExactMetadata(installed, candidate *metadataLogicalSource, committed copyStamp) bool {
	return candidate.confirmed && installed != nil && committed.revision >= 0 && installed.Stamp() == committed &&
		(candidate.Stamp().revision < 0 || candidate.behind.Load())
}

// A lock-free document commit and a workspace reload can finish installing
// in a different order than their SQL snapshots.
func metadataStampPrecedes(candidate, installed copyStamp) bool {
	return candidate.workspaceID == installed.workspaceID && candidate.revision >= 0 && candidate.revision < installed.revision
}

// Test views transfer the actual owner-installed logical generation. This is
// deliberately separate from cold SQL recovery, which normalizes its source.
func (s *SQLiteStore) captureLogicalTestView(ctx context.Context, owner *SQLiteStore, keys []string) error {
	ctx = metadataLogicalUnpinnedContext(ctx)
	owner.mu.Lock()
	if !slices.Contains(owner.logicalTestViews, s.metadataResidency) {
		owner.logicalTestViews = append(owner.logicalTestViews, s.metadataResidency)
	}
	owner.mu.Unlock()
	for _, workspace := range keys {
		owner.mu.RLock()
		data, found := owner.workspaces[workspace]
		if !found {
			owner.mu.RUnlock()
			return sql.ErrNoRows
		}
		var source *metadataLogicalSource
		var err error
		if owner.metadataResidency != nil {
			source, err = owner.retainMetadataLogicalSource(ctx, workspace)
		} else {
			stamp := copyStamp{workspaceID: data.Workspace.ID, revision: -1}
			if known, ok := owner.copyRevisionLocked(workspace); ok {
				stamp = copyStamp{workspaceID: known.workspaceID, revision: known.revision}
			}
			source, err = captureMetadataLogicalSource(ctx, data, stamp)
		}
		cost := uint64(4096)
		fields := metadataLogicalPolicyFields()
		var policy domain.Bootstrap
		if err == nil {
			err = source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
				if name == "workspace" || name == "viewer" || name == "viewerRole" || slices.Contains(fields, name) {
					if s.metadataResidency.policyLimit < 0 || cost > uint64(s.metadataResidency.policyLimit) ||
						node.cost > uint64(s.metadataResidency.policyLimit)-cost {
						return ErrMetadataWorkBudget
					}
					cost += node.cost
				}
				return nil
			})
			if err == nil {
				policy = metadataRecordSnapshot(data, MetadataRecordScope{Fields: fields}, fields)
				domain.RebuildTeamDirectory(&policy)
			}
		}
		owner.mu.RUnlock()
		if err != nil {
			if source != nil {
				source.Release()
			}
			return err
		}
		s.mu.Lock()
		r := s.metadataResidency
		r.mu.Lock()
		if r.logical == nil {
			r.logical = map[string]*metadataLogicalSource{}
		}
		if r.policy == nil {
			r.policy = map[string]int{}
		}
		total := r.policyBytes - r.policy[workspace] + int(cost)
		if total > r.policyLimit {
			r.mu.Unlock()
			s.mu.Unlock()
			source.Release()
			return ErrMetadataWorkBudget
		}
		previous := r.logical[workspace]
		s.workspaces[workspace] = policy
		s.forgetCopyRevisionLocked(workspace)
		r.logical[workspace] = source
		r.coldImages.installed(workspace, source.Stamp())
		r.policy[workspace], r.policyBytes = int(cost), total
		r.mu.Unlock()
		s.mu.Unlock()
		if previous != nil {
			previous.Release()
		}
	}
	return nil
}

// RefreshInstalledMetadataViewForTesting resets a differential test view to the
// literal owner's current installed preimage. It performs no SQL hydration and
// does not enable production coverage or override any caller-held source pin.
func (s *SQLiteStore) RefreshInstalledMetadataViewForTesting(ctx context.Context, owner *SQLiteStore, workspace string) error {
	if !testing.Testing() || owner == nil || s == owner || s.db != owner.db || s.metadataResidency == nil {
		return ErrBoundedMetadataCoverage
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = metadataLogicalUnpinnedContext(ctx)
	owner.mu.RLock()
	if workspace == "" {
		workspace = owner.lastWorkspaceKey
	}
	owner.mu.RUnlock()
	// The record of a key's last use also replaces the installed source. Without
	// its lock it can finish after this reset and bring the old source back.
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.captureLogicalTestView(ctx, owner, []string{workspace})
}

func (s *SQLiteStore) releaseMetadataLogicalSources() {
	s.mu.Lock()
	views := s.logicalTestViews
	s.logicalTestViews = nil
	if s.metadataResidency != nil {
		views = append(views, s.metadataResidency)
	}
	s.mu.Unlock()
	for _, residency := range views {
		forgetColdPublications(residency, "")
		residency.closeColdImages()
		residency.mu.Lock()
		sources := residency.logical
		residency.logical = nil
		residency.mu.Unlock()
		for workspace, source := range sources {
			coldLabelCaches.Delete(coldLabelCacheKey{residency, workspace})
			source.Release()
		}
	}
}
