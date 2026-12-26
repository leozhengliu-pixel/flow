package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// A write can commit and then fail to reach this server's installed copy, for
// example when the work budget refuses both the incremental publication and
// the reload. The request already succeeded, so readers must be told instead:
// without a coordinator nothing else compares the copy with SQL, and the
// legacy version counter already includes this server's own event.
type unpublishedWrite struct {
	keyOnly bool
	gap     bool // Requires a probe after the latest subscription gap.
	local   bool // Includes a missed local installation.
	unknown bool // SQL did not confirm the outcome.
	passive bool // Only a reader can settle this mark.
	absent  bool // No copy was installed when the mark was recorded.
	reload  bool // Recheck the directory even at an equal revision.

	sequence uint64
	required copyStamp // Post-commit bound for this sequence of merged misses.
	access   string
}

type settlingWriteKey struct{}
type gapProbeKey struct{}
type gapProbe struct {
	stamp  copyStamp
	access string
}

type saveCatchUpSink struct {
	wake         func(string)
	followsPeers func() bool
}

// Record the mark under the same lock that removes the installed source.
// A first load can still be preparing its copy when a write commits.
// Each missed write gets its own identity for CompareAndDelete.
func (r *metadataResidency) markUnpublishedLocked(workspace string, mark unpublishedWrite) *unpublishedWrite {
	// Every merge invalidates the previous progress proof. The new SQL
	// sample must follow all misses and the most recent subscription gap.
	mark.local = !mark.gap && !mark.keyOnly
	mark.passive = mark.passive || mark.unknown
	if old, ok := r.unpublished.Load(workspace); ok {
		prior := old.(*unpublishedWrite)
		mark.local = mark.local || prior.local
		mark.unknown = mark.unknown || prior.unknown
		mark.gap = mark.gap || prior.gap
		mark.keyOnly = mark.keyOnly && prior.keyOnly
		mark.passive = mark.passive || prior.passive
		mark.reload = mark.reload || prior.reload
		mark.required = prior.required // A floor, without the previous access proof.
	}
	r.markSequence++
	mark.sequence = r.markSequence
	mark.absent = r.logical[workspace] == nil
	r.unpublished.Store(workspace, &mark)
	if !mark.passive && !mark.absent {
		r.wakeRepair(workspace)
	}
	return &mark
}

func (r *metadataResidency) localRepair() *saveCatchUpSink {
	sink := r.saveCatchUp.Load()
	if !r.requireCoverage || sink != nil && sink.followsPeers != nil && sink.followsPeers() {
		return nil
	}
	return sink
}

func (r *metadataResidency) wakeRepair(workspace string) {
	if sink := r.localRepair(); sink != nil {
		sink.wake(workspace)
	}
}

// noteMissedInstall records that a committed write could not replace the
// installed copy of workspace, so the next reader refreshes it from SQL.
func (s *SQLiteStore) noteMissedInstall(ctx context.Context, workspace string, err error) {
	slog.ErrorContext(ctx, "committed metadata installation failed", "workspace", workspace, "error", err)
	s.markUnpublishedState(workspace, true)
}

// markUnpublished records that a write to workspace committed but did not reach
// the installed copy. Every writer that keeps its success response in that case
// calls it after the commit; the next reader refreshes the copy or is refused.
func (s *SQLiteStore) markUnpublished(workspace string) { s.markUnpublishedState(workspace, false) }

func (s *SQLiteStore) markUnpublishedState(workspace string, behind bool) {
	for s.coldParent != nil {
		s = s.coldParent
	}
	if r := s.metadataResidency; r != nil {
		r.mu.Lock()
		if behind {
			if current := r.logical[workspace]; current != nil {
				current.behind.Store(true)
			}
		}
		mark := r.markUnpublishedLocked(workspace, unpublishedWrite{})
		r.mu.Unlock()
		if mark.absent {
			s.checkAbsentMark(workspace, mark)
		}
	}
}

// SetSaveCatchUpSink connects missed installations to the server's
// refresh workers. The callback must not wait or enter the residency lock.
func (s *SQLiteStore) SetSaveCatchUpSink(sink func(string), followsPeers func() bool) {
	if r := s.metadataResidency; r != nil {
		if sink == nil {
			r.saveCatchUp.Store(nil)
		} else {
			r.saveCatchUp.Store(&saveCatchUpSink{sink, followsPeers})
		}
	}
}

func (s *SQLiteStore) markSaveUnpublished(workspace, keyWorkspaceID string, unknown bool) {
	for s.coldParent != nil {
		s = s.coldParent
	}
	r := s.metadataResidency
	if r == nil {
		return
	}
	sink := r.saveCatchUp.Load()
	keyOnly := keyWorkspaceID != ""
	if keyOnly && sink != nil && sink.followsPeers != nil && sink.followsPeers() {
		return
	}
	r.mu.Lock()
	source := r.logical[workspace]
	if keyOnly && (source == nil || source.Stamp().workspaceID != keyWorkspaceID) {
		r.mu.Unlock()
		return
	}
	mark := r.markUnpublishedLocked(workspace, unpublishedWrite{keyOnly: keyOnly && !source.lacksOwnCommit(), unknown: unknown})
	r.mu.Unlock()
	if mark.absent {
		s.checkAbsentMark(workspace, mark)
	}
}

type absentMarkKey struct {
	store     *SQLiteStore
	workspace string
}

type absentMarkCheck struct {
	mark    *unpublishedWrite
	readyAt time.Time
	pause   time.Duration
}

// Under the owner's workerMu, latest covers both queued and running checks.
// A workspace marked again during its read takes another turn at the tail.
type absentMarkChecks struct {
	queue   []absentMarkKey
	latest  map[absentMarkKey]absentMarkCheck
	wake    chan struct{}
	running int
}

func (s *SQLiteStore) checkAbsentMark(workspace string, mark *unpublishedWrite) {
	owner := s.workerOwner()
	owner.workerMu.Lock()
	defer owner.workerMu.Unlock()
	if owner.workersClosed || s.db == nil {
		return
	}
	// Notifications can arrive out of order after the residency lock drops.
	if current, _ := s.metadataResidency.unpublished.Load(workspace); current != mark {
		return
	}
	q := &owner.absentChecks
	if q.latest == nil {
		q.latest = make(map[absentMarkKey]absentMarkCheck)
	}
	key := absentMarkKey{s, workspace}
	_, pending := q.latest[key]
	q.latest[key] = absentMarkCheck{mark: mark}
	if q.wake != nil {
		close(q.wake)
		q.wake = nil
	}
	if pending {
		return
	}
	q.queue = append(q.queue, key)
	if q.running < 2 {
		q.running++
		owner.workers.Go(owner.runAbsentChecks)
	}
}

func (s *SQLiteStore) runAbsentChecks() {
	lifetime := s.WorkerContext()
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	q := &s.absentChecks
	for len(q.queue) != 0 && !s.workersClosed && lifetime.Err() == nil {
		// Skip keys in backoff. Only sleep when no key is ready.
		now := time.Now()
		var next time.Time
		i := 0
		for ; i < len(q.queue); i++ {
			at := q.latest[q.queue[i]].readyAt
			if !at.After(now) {
				break
			}
			if next.IsZero() || at.Before(next) {
				next = at
			}
		}
		if i == len(q.queue) {
			if q.wake == nil {
				q.wake = make(chan struct{})
			}
			wake := q.wake
			s.workerMu.Unlock()
			select {
			case <-time.After(time.Until(next)):
			case <-wake:
			case <-lifetime.Done():
			}
			s.workerMu.Lock()
			continue
		}
		key := q.queue[i]
		copy(q.queue[1:i+1], q.queue[:i])
		q.queue[0] = absentMarkKey{}
		q.queue = q.queue[1:]
		check := q.latest[key]
		s.workerMu.Unlock()

		ctx, cancel := context.WithTimeout(key.store.WorkerContext(), 2*time.Second)
		err := key.store.dropMissingWorkspace(ctx, key.workspace, check.mark)
		cancel()

		s.workerMu.Lock()
		if q.latest[key].mark == check.mark {
			if err == nil || errors.Is(err, sql.ErrNoRows) || errors.Is(err, errMutationCopyStale) {
				delete(q.latest, key)
				continue
			}
			check.pause = min(time.Minute, max(journalRepairPause, 2*check.pause))
			check.readyAt = time.Now().Add(check.pause)
			q.latest[key] = check
		}
		q.queue = append(q.queue, key)
	}
	q.running--
	if q.running == 0 {
		*q = absentMarkChecks{}
	}
}

// SaveCatchUpPending is safe under the server's refresh lock.
func (s *SQLiteStore) SaveCatchUpPending(workspace string) bool {
	if s.metadataResidency == nil {
		return false
	}
	mark, ok := s.metadataResidency.unpublished.Load(workspace)
	return ok && !mark.(*unpublishedWrite).passive
}

func (r *metadataResidency) forgetWorkspaceMemos(workspace string, hadCopy bool) {
	r.retireLocalHead(workspace)
	delete(r.documentDisplay, workspace)
	r.journalRepairFailed.Delete(workspace)
	r.forgetUnpublishedMark(workspace, hadCopy)
}

func (r *metadataResidency) forgetUnpublishedMark(workspace string, hadCopy bool) {
	if _, ok := r.unpublished.LoadAndDelete(workspace); ok && hadCopy {
		r.wakeRepair(workspace)
	}
}

// OnlyKeyUsePending checks the mark without waking the optional worker.
func (s *SQLiteStore) OnlyKeyUsePending(workspace string) bool {
	if s.metadataResidency == nil {
		return false
	}
	mark, ok := s.metadataResidency.unpublished.Load(workspace)
	return ok && mark.(*unpublishedWrite).keyOnly
}

// TrySaveCatchUp makes one incremental attempt. A journal gap requires
// normal repair even if key activity triggered the attempt.
func (s *SQLiteStore) TrySaveCatchUp(ctx context.Context, workspace string) bool {
	r := s.metadataResidency
	if r == nil || !r.requireCoverage || workspaceReadPinned(ctx) {
		return false
	}
	mark, marked := r.unpublished.Load(workspace)
	if !marked || mark.(*unpublishedWrite).passive {
		return true
	}
	ctx = context.WithValue(ctx, documentSaveCatchUpKey{}, workspace)
	err := s.tryRefreshKnownMetadataSourceNow(ctx, workspace)
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		// Confirm the workspace row itself and the installed source.
		err = s.checkResidentMutationCopy(ctx, workspace)
	}
	// Only a reader can recover a directory or establish a new boundary.
	if ctx.Err() == nil && (errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, errColdPublishInexact) ||
		errors.Is(err, errMutationCopyStale) && !s.coldPublicationKnown(workspace)) {
		r.mu.Lock()
		failed := *mark.(*unpublishedWrite)
		failed.keyOnly, failed.local, failed.passive, failed.reload = false, true, true, true
		failed.access = ""
		r.unpublished.CompareAndSwap(workspace, mark, &failed)
		r.mu.Unlock()
	}
	if errors.Is(err, sql.ErrNoRows) {
		return s.dropMissingWorkspace(ctx, workspace) == sql.ErrNoRows
	}
	if ctx.Err() != nil || err != nil {
		return false
	}
	r.unpublished.CompareAndDelete(workspace, mark)
	return true
}

// commitOrMark commits tx. When the database does not answer, the write may be
// stored: the error stays, and the next reader refreshes the copy.
func (s *SQLiteStore) commitOrMark(tx *sqlTx, workspace string) error {
	err := tx.Commit()
	// commitChecked already marked the owning store for every capture.
	if err != nil && tx.commitStarted && (tx.metadataCommitStamps[workspace] == nil || tx.database == nil || tx.database.store != s) {
		s.markSaveUnpublished(workspace, "", true)
	}
	return err
}

// A checked commit can cover several workspaces, including writes without
// an install callback. Mark each affected serving copy on an unknown outcome
// or missed post-commit installation.
func (tx *sqlTx) markUnpublishedWorkspaces(s *SQLiteStore, revisions map[cacheRevisionKey]bool, unknown bool) {
	for workspace, capture := range tx.metadataCommitStamps {
		if target := capture.saveCatchUp; target != nil {
			target.markSaveUnpublished(workspace, capture.keyUseWorkspaceID, unknown)
			if target.metadataResidency != s.metadataResidency {
				s.markSaveUnpublished(workspace, capture.keyUseWorkspaceID, unknown)
			}
			continue
		}
		if unknown {
			s.markSaveUnpublished(workspace, "", true)
		} else {
			s.markUnpublishedState(workspace, true)
		}
	}
	for key := range revisions {
		if key.kind == cacheKindMetadata && tx.metadataCommitStamps[key.workspace] == nil {
			if unknown {
				s.markSaveUnpublished(key.workspace, "", true)
			} else {
				s.markUnpublishedState(key.workspace, true)
			}
		}
	}
}

// DefaultWorkspaceKey is the workspace a request without a key reads when
// authentication is disabled.
func (s *SQLiteStore) DefaultWorkspaceKey() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastWorkspaceKey
}

// WorkspaceUnpublished reports whether the installed copy of workspace may
// lack a write this server committed.
func (s *SQLiteStore) WorkspaceUnpublished(workspace string) bool {
	return s.workspaceUnpublished(workspace, false)
}

// WorkspaceNeedsRefresh wakes the optional worker for key activity.
// Only other missed commits require the reader to join a refresh.
func (s *SQLiteStore) WorkspaceNeedsRefresh(workspace string) bool {
	return s.workspaceUnpublished(workspace, true)
}

func (s *SQLiteStore) workspaceUnpublished(workspace string, reader bool) bool {
	r := s.metadataResidency
	if r == nil {
		return false
	}
	if mark, ok := r.unpublished.Load(workspace); ok {
		return !reader || !r.deferKeyUse(workspace, mark.(*unpublishedWrite))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	return source != nil && source.lacksOwnCommit()
}

func (r *metadataResidency) deferKeyUse(workspace string, mark *unpublishedWrite) bool {
	if !mark.keyOnly {
		return false
	}
	r.mu.Lock()
	source := r.logical[workspace]
	optional := source != nil && !source.lacksOwnCommit()
	if optional && mark.passive {
		active := *mark
		active.passive = false
		r.unpublished.CompareAndSwap(workspace, mark, &active)
	}
	r.mu.Unlock()
	if optional {
		r.wakeRepair(workspace)
	}
	return optional
}

// lacksOwnCommit reports that a commit of this server failed to replace an
// exact source and left it behind. A source with an unknown stamp can also be
// behind, but it contains the write that produced it and only may miss others:
// concurrent writes leave that state routinely, and peer sync resolves it.
func (s *metadataLogicalSource) lacksOwnCommit() bool {
	return s.behind.Load() && s.Stamp().revision >= 0
}

// RefreshUnpublishedWorkspace brings the installed copy of workspace up to SQL
// after a missed write. Key activity can wait for the worker. A missing
// workspace has no remaining copy to refresh.
func (s *SQLiteStore) RefreshUnpublishedWorkspace(ctx context.Context, workspace string) error {
	return s.refreshUnpublishedWorkspace(ctx, workspace, false)
}

// ReloadPeerWorkspace must cover the peer change even when only optional
// key activity is pending. Settle a required mark in the same load.
func (s *SQLiteStore) ReloadPeerWorkspace(ctx context.Context, workspace string) error {
	return s.refreshUnpublishedWorkspace(ctx, workspace, true)
}

func (s *SQLiteStore) refreshUnpublishedWorkspace(ctx context.Context, workspace string, peerReload bool) error {
	r := s.metadataResidency
	if r == nil {
		if peerReload {
			return ErrBoundedMetadataCoverage
		}
		return nil
	}
	mark, marked := r.unpublished.Load(workspace)
	if peerReload {
		if !marked || mark.(*unpublishedWrite).keyOnly {
			return s.ReloadWorkspace(ctx, workspace)
		}
		if s.coordinator != nil {
			ctx = WithPeerInstall(ctx)
		}
	}
	if workspaceReadPinned(ctx) {
		return ErrPeerSnapshotRequired
	}
	if marked && r.deferKeyUse(workspace, mark.(*unpublishedWrite)) {
		return nil
	}
	if !marked {
		// A source can itself record the missed install. Keep admission
		// nonblocking in the slot without matching any later mark.
		mark = &unpublishedWrite{}
	}
	failed, hadFailure := r.journalRepairFailed.Load(workspace)
	deadline := time.Now().Add(time.Duration(metadataWorkRetryWait.Load()))
	for range 3 {
		var first *gapProbe
		if marked && mark.(*unpublishedWrite).gap && PeerInstall(ctx) {
			first = &gapProbe{}
		}
		err := s.checkResidentMutationCopy(ctx, workspace, first)
		gap := errors.Is(err, ErrRecordJournalCoverage)
		if gap && r.journalRepairPaused(workspace) {
			return err
		}
		// A server that predates the journal can write during a rolling
		// restart. The reload repairs that gap; nothing else would, because
		// every request is refused until this refresh succeeds.
		if gap || errors.Is(err, errMutationCopyStale) || err == nil && marked && mark.(*unpublishedWrite).reload {
			reload := context.WithValue(ctx, settlingWriteKey{}, mark)
			if first != nil && first.access != "" {
				reload = context.WithValue(reload, gapProbeKey{}, *first)
			}
			for {
				attempt, demand := withMetadataWorkDemand(reload)
				err = s.ReloadWorkspace(attempt, workspace)
				if !MetadataWorkContended(err) {
					break
				}
				// ReloadWorkspace has released the slot, snapshot and leases.
				ready := s.awaitMetadataWork(attempt, demand, deadline)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !ready {
					return err
				}
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) && (gap || errors.Is(err, ErrRecordJournalCoverage)) {
				// A removal during the reload also retires its retry state.
				r.mu.Lock()
				if _, pending := r.unpublished.Load(workspace); pending || r.logical[workspace] != nil {
					r.journalRepairFailed.Store(workspace, time.Now())
				}
				r.mu.Unlock()
			}
			if err == nil && s.installedBehind(workspace) {
				// Another write displaced or refused the reloaded image.
				continue
			}
		}
		if errors.Is(err, sql.ErrNoRows) {
			err = s.dropMissingWorkspace(ctx, workspace)
			if errors.Is(err, errMutationCopyStale) {
				continue
			}
			return err
		}
		if hadFailure && err == nil {
			r.journalRepairFailed.CompareAndDelete(workspace, failed)
		}
		if marked && err == nil {
			// A write that failed to publish meanwhile left its own mark.
			r.unpublished.CompareAndDelete(workspace, mark)
		}
		return err
	}
	return errors.Join(ErrDatabaseWriteBusy, errMutationCopyStale)
}

// Recheck absence off lock. Only a change to this key invalidates the probe.
func (s *SQLiteStore) dropMissingWorkspace(ctx context.Context, workspace string, absent ...*unpublishedWrite) error {
	if workspaceReadPinned(ctx) {
		return ErrPeerSnapshotRequired
	}
	r := s.metadataResidency
	r.mu.Lock()
	source := r.logical[workspace]
	mark, _ := r.unpublished.Load(workspace)
	r.mu.Unlock()
	if len(absent) != 0 && (mark != absent[0] || source != nil) {
		return errMutationCopyStale
	}
	_, err := readMetadataStamp(ctx, s.db, workspace)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return errMutationCopyStale
	}
	if err != sql.ErrNoRows {
		return err
	}
	if !s.dropResidentWorkspace(workspace, workspaceRemovalProbe{mark, source}) {
		return errMutationCopyStale
	}
	return err
}

// journalRepairPause follows a failed repair, so requests to a workspace that
// cannot be repaired do not run one repair each. Refused requests are told to
// retry after the same time.
const journalRepairPause = time.Second

func (r *metadataResidency) journalRepairPaused(workspace string) bool {
	failed, ok := r.journalRepairFailed.Load(workspace)
	if ok && time.Since(failed.(time.Time)) >= journalRepairPause {
		r.journalRepairFailed.CompareAndDelete(workspace, failed)
		return false
	}
	return ok
}

func (s *SQLiteStore) installedBehind(workspace string) bool {
	r := s.metadataResidency
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	return source != nil && source.behind.Load()
}

// Local reads that bypass request freshness need to cover the interval
// between SQL commit and publication, including writes without an install
// callback. Each queued metadata revision advances the sum once. Count
// concurrent commits from the same installed base, even on SQLite where
// the next transaction can start before the first writer installs.
type localMetadataHead struct {
	minimum copyStamp
	active  int
}

func (r *metadataResidency) retireLocalHead(workspace string) {
	head := r.localHeads[workspace]
	if head.active == 0 {
		delete(r.localHeads, workspace)
		return
	}
	head.minimum = copyStamp{revision: -1}
	r.localHeads[workspace] = head
}

func (tx *sqlTx) trackLocalMetadata(revisions map[cacheRevisionKey]bool, starting, committed bool) {
	if tx.database == nil || tx.database.store == nil {
		return
	}
	s := tx.database.store
	r := s.metadataResidency
	if r == nil || s.coordinator != nil {
		return
	}
	track := func(workspace string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		head := r.localHeads[workspace]
		// A sum can only be advanced from a known revision of the
		// same workspace. Keep uncertainty through overlapping commits
		// and loads that started before this commit.
		var stamp copyStamp
		if source := r.logical[workspace]; source != nil {
			stamp = source.committedStamp()
		}
		if stamp.workspaceID == "" || stamp.revision < 0 || head.minimum.workspaceID != stamp.workspaceID || head.minimum.revision < 0 {
			head.minimum = copyStamp{revision: -1}
		} else if starting && head.active == 0 && stamp.revision > head.minimum.revision {
			head.minimum = stamp
		}
		if starting {
			if r.localHeads == nil {
				r.localHeads = make(map[string]localMetadataHead)
			}
			head.active++
		} else {
			if head.active == 0 {
				return
			}
			head.active--
			if committed && head.minimum.revision >= 0 {
				head.minimum.revision++
				if c := tx.metadataCommitStamps[workspace]; c != nil {
					if c.value.workspaceID != head.minimum.workspaceID || c.value.revision < 0 {
						head.minimum = copyStamp{revision: -1}
					} else if head.active == 0 && c.value.revision > head.minimum.revision {
						head.minimum = c.value
					}
				}
			}
		}
		if head.active == 0 && head.minimum.revision < 0 {
			delete(r.localHeads, workspace)
			return
		}
		r.localHeads[workspace] = head
	}
	for key := range revisions {
		if key.kind == cacheKindMetadata {
			track(key.workspace)
		}
	}
	if tx.retiredWorkspaceKey != "" {
		track(tx.retiredWorkspaceKey)
	}
}

// The residency lock ties the test to the exact generation being read.
func (s *SQLiteStore) localCopyCurrentLocked(workspace string, source *metadataLogicalSource) bool {
	r := s.metadataResidency
	if s.coordinator != nil || s.db == nil || s.db.store != s || source == nil || r.logical[workspace] != source || source.behind.Load() {
		return false
	}
	if _, marked := r.unpublished.Load(workspace); marked {
		return false
	}
	head := r.localHeads[workspace]
	stamp := source.Stamp()
	return head.active == 0 && stamp.workspaceID != "" && stamp.revision >= 0 && stamp == source.committedStamp() &&
		head.minimum.workspaceID == stamp.workspaceID && head.minimum.revision >= 0 && stamp.revision >= head.minimum.revision
}
