package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// Lower numbers take precedence. A missed installation is the default.
type repairPriority uint8

const (
	backgroundRepair repairPriority = iota
	readerRepair
	keyActivity
)

// A mark invalidates earlier probes. The proof belongs to the refresh.
type unpublishedWrite struct {
	sequence uint64
	priority repairPriority
	open     bool // No answer to COMMIT. Require a live SQL comparison.
	rebuild  bool // Require a complete directory even at equal revisions.
}

func (r *metadataResidency) pending(workspace string) *unpublishedWrite {
	if r == nil {
		return nil
	}
	value, _ := r.unpublished.Load(workspace)
	mark, _ := value.(*unpublishedWrite)
	return mark
}

func (m *unpublishedWrite) repairable() bool {
	return m != nil && !m.open && !m.rebuild && m.priority != readerRepair
}
func (m *unpublishedWrite) optional() bool { return m.repairable() && m.priority == keyActivity }

type settlingWriteKey struct{}

type saveCatchUpSink struct {
	wake         func(string)
	followsPeers func() bool
}

func (r *metadataResidency) markUnpublishedLocked(workspace string, mark unpublishedWrite) *unpublishedWrite {
	if prior := r.pending(workspace); prior != nil {
		mark.priority = min(mark.priority, prior.priority)
		mark.open = mark.open || prior.open
		mark.rebuild = mark.rebuild || prior.rebuild
	}
	r.markSequence++
	mark.sequence = r.markSequence
	r.unpublished.Store(workspace, &mark)
	if mark.repairable() && r.logical[workspace] != nil {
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

func (s *SQLiteStore) noteMissedInstall(ctx context.Context, workspace string, err error) {
	slog.ErrorContext(ctx, "committed metadata installation failed", "workspace", workspace, "error", err)
	s.recordMiss(workspace, "", true, false)
}

func (s *SQLiteStore) markUnpublished(workspace string) { s.recordMiss(workspace, "", false, false) }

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
	s.recordMiss(workspace, keyWorkspaceID, false, unknown)
}

func (s *SQLiteStore) recordMiss(workspace, workspaceID string, behind, open bool) {
	for s.coldParent != nil {
		s = s.coldParent
	}
	r := s.metadataResidency
	if r == nil {
		return
	}
	sink := r.saveCatchUp.Load()
	// Only key activity can defer repair to peer refresh.
	keyOnly := workspaceID != "" && !behind && !open
	if keyOnly && sink != nil && sink.followsPeers != nil && sink.followsPeers() {
		return
	}
	r.mu.Lock()
	source := r.logical[workspace]
	m := unpublishedWrite{open: open}
	if workspaceID != "" {
		if source == nil || source.Stamp().workspaceID != workspaceID {
			r.mu.Unlock()
			return
		}
		if keyOnly && !source.lacksOwnCommit() {
			m.priority = keyActivity
		}
	}
	if behind && source != nil {
		source.behind.Store(true)
	}
	mark := r.markUnpublishedLocked(workspace, m)
	r.mu.Unlock()
	if source == nil {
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
	if owner.workersClosed || s.db == nil || s.metadataResidency.pending(workspace) != mark {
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
	return s.metadataResidency.pending(workspace).repairable()
}

func (r *metadataResidency) forgetWorkspaceMemos(workspace string, hadCopy bool) {
	r.retireLocalHead(workspace)
	coldLabelCaches.Delete(coldLabelCacheKey{r, workspace})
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
	return s.metadataResidency.pending(workspace).optional()
}

// TrySaveCatchUp makes one incremental attempt. A journal gap requires
// normal repair even if key activity triggered the attempt.
func (s *SQLiteStore) TrySaveCatchUp(ctx context.Context, workspace string) bool {
	r := s.metadataResidency
	if r == nil || !r.requireCoverage || workspaceReadPinned(ctx) {
		return false
	}
	r.mu.Lock()
	mark := r.pending(workspace)
	installed := r.logical[workspace] != nil
	r.mu.Unlock()
	if !installed || !mark.repairable() {
		return true
	}
	ctx = context.WithValue(ctx, documentSaveCatchUpKey{}, workspace)
	err := s.tryRefreshKnownMetadataSourceNow(ctx, workspace)
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		// Confirm the workspace row itself and the installed source.
		err = s.checkResidentMutationCopy(ctx, workspace, &RefreshProgress{mark: mark})
	}
	// Only a reader can recover a directory or establish a new boundary.
	if ctx.Err() == nil && (errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, errColdPublishInexact) ||
		errors.Is(err, errMutationCopyStale) && !s.coldPublicationKnown(workspace)) {
		r.mu.Lock()
		if r.pending(workspace) == mark {
			r.markUnpublishedLocked(workspace, unpublishedWrite{rebuild: true})
		}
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

// Include commits without an install callback and both owners of a save.
func (tx *sqlTx) markUnpublishedWorkspaces(s *SQLiteStore, revisions map[cacheRevisionKey]bool, unknown bool) {
	for workspace, capture := range tx.metadataCommitStamps {
		if target := capture.saveCatchUp; target != nil {
			target.markSaveUnpublished(workspace, capture.keyUseWorkspaceID, unknown)
			if target.metadataResidency != s.metadataResidency {
				s.markSaveUnpublished(workspace, capture.keyUseWorkspaceID, unknown)
			}
			continue
		}
		s.recordMiss(workspace, "", !unknown, unknown)
	}
	for key := range revisions {
		if key.kind == cacheKindMetadata && tx.metadataCommitStamps[key.workspace] == nil {
			s.recordMiss(key.workspace, "", !unknown, unknown)
		}
	}
}

// ResolveWorkspaceKey keeps an explicit key or selects the local default.
func (s *SQLiteStore) ResolveWorkspaceKey(workspace string) string {
	if workspace == "" {
		return s.DefaultWorkspaceKey()
	}
	return workspace
}

// DefaultWorkspaceKey is the workspace a request without a key reads when
// authentication is disabled.
func (s *SQLiteStore) DefaultWorkspaceKey() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastWorkspaceKey
}

// WorkspaceUnpublished includes optional key activity.
func (s *SQLiteStore) WorkspaceUnpublished(workspace string) bool {
	return s.metadataResidency.pending(workspace) != nil || s.WorkspaceNeedsRefresh(workspace)
}

// WorkspaceNeedsRefresh defers key activity only on a usable copy.
func (s *SQLiteStore) WorkspaceNeedsRefresh(workspace string) bool {
	r := s.metadataResidency
	if r == nil {
		return false
	}
	if m := r.pending(workspace); m != nil && !m.optional() {
		return true
	}
	r.mu.Lock()
	src, m := r.logical[workspace], r.pending(workspace)
	behind := src != nil && src.lacksOwnCommit()
	r.mu.Unlock()
	if behind {
		return true
	}
	if src != nil && m.optional() {
		r.wakeRepair(workspace)
		return false
	}
	return m != nil
}

// An unknown stamp can include our own commit but lack a peer's.
func (s *metadataLogicalSource) lacksOwnCommit() bool {
	return s.behind.Load() && s.Stamp().revision >= 0
}

func (s *SQLiteStore) RefreshUnpublishedWorkspace(ctx context.Context, workspace string) error {
	return new(RefreshProgress).Refresh(ctx, s, workspace)
}

// A peer change always needs a reload, even when key activity can wait.
func (s *SQLiteStore) ReloadPeerWorkspace(ctx context.Context, workspace string) error {
	p := RefreshProgress{mark: s.metadataResidency.pending(workspace)}
	if p.mark == nil || p.mark.optional() {
		return s.ReloadWorkspace(ctx, workspace)
	}
	if s.coordinator != nil {
		ctx = WithPeerInstall(ctx)
	}
	return p.refresh(ctx, s, workspace)
}

func (p *RefreshProgress) Refresh(ctx context.Context, s *SQLiteStore, workspace string) error {
	*p = RefreshProgress{mark: s.metadataResidency.pending(workspace)}
	return p.refresh(ctx, s, workspace)
}

func (p *RefreshProgress) refresh(ctx context.Context, s *SQLiteStore, workspace string) error {
	r := s.metadataResidency
	if r == nil {
		return nil
	}
	if workspaceReadPinned(ctx) {
		return ErrPeerSnapshotRequired
	}
	if p.mark.optional() && !s.WorkspaceNeedsRefresh(workspace) {
		return nil
	}
	failed, _ := r.journalRepairFailed.Load(workspace)
	deadline := time.Now().Add(time.Duration(metadataWorkRetryWait.Load()))
	for range 3 {
		err := s.checkResidentMutationCopy(ctx, workspace, p)
		gap := errors.Is(err, ErrRecordJournalCoverage)
		if gap && r.journalRepairPaused(workspace) {
			return err
		}
		// Repair coverage and rebuild lost directories even at equal revisions.
		rebuild := p.mark != nil && p.mark.rebuild
		if gap || errors.Is(err, errMutationCopyStale) || err == nil && rebuild {
			reload := context.WithValue(ctx, settlingWriteKey{}, p)
			if gap || rebuild {
				reload = context.WithValue(reload, coldReloadFullKey{}, true)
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
				if r.pending(workspace) != nil || r.logical[workspace] != nil {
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
		if err != nil {
			return err
		}
		r.journalRepairFailed.CompareAndDelete(workspace, failed)
		r.unpublished.CompareAndDelete(workspace, p.mark)
		return nil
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
	if err == nil || err == sql.ErrNoRows && !s.dropResidentWorkspace(workspace, workspaceRemovalProbe{mark, source}) {
		return errMutationCopyStale
	}
	return err
}

// Match the retry delay advertised to readers.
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

// Each commit between SQL and publication advances the local minimum once.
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
	if tx.database == nil || tx.database.store == nil || tx.database.store.coordinator != nil || tx.database.store.metadataResidency == nil {
		return
	}
	r := tx.database.store.metadataResidency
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

	head := r.localHeads[workspace]
	stamp := source.Stamp()
	return r.pending(workspace) == nil && head.active == 0 && stamp.workspaceID != "" && stamp.revision >= 0 && stamp == source.committedStamp() &&
		head.minimum.workspaceID == stamp.workspaceID && head.minimum.revision >= 0 && stamp.revision >= head.minimum.revision
}
