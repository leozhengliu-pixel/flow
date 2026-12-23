package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// Ordinary stores retain a zero-value local mutex. A private cold facade
// delegates only mutation critical sections to its bounded owner.
type coldWriteMutex struct {
	// local is served by class (write_admission.go): interactive writes
	// before background writers.
	// releases changes before local is handed off, including a direct queue transfer.
	releases atomic.Uint64
	local    writeLockQueue
	shared   *coldWriteMutex
	// A default COLD legacy write (coldLegacyMutation) brings the facade
	// up to the parent's latest generation right after it takes the shared
	// lock and publishes its result to the parent right before it returns
	// the lock, so no other writer runs between its base, its commit and
	// the parent's image.
	onLock, onUnlock func()
	confirm          func() // Set by the holder, run synchronously after release.
	// stale reports a facade base older than the parent's installed
	// generation, and refresh brings it up to date. Lock refreshes it
	// outside the shared lock and takes the lock again (a bounded number of
	// times) rather than having onLock decode the workspace under the lock
	// while every other writer waits.
	stale   func() bool
	refresh func()
	// The current holder of local and since when (writeLockHolds).
	holder   writeLockHolder
	acquired time.Time
	// holderAdmission is the person's write holding this lock, if it took
	// it with LockContext (writeLockHeld); only the holder touches it.
	holderAdmission *WriteAdmission
}

// coldWriteRefreshAttempts bounds Lock's refreshes outside the shared lock;
// after them onLock refreshes under it.
const coldWriteRefreshAttempts = 2

func (m *coldWriteMutex) Lock() {
	_ = m.lockAs(context.Background(), nil)
}

// LockContext takes the lock as ctx's writer class (writeLockClassFrom): an
// interactive write is served before background writers and waits only until
// its admission deadline (ErrWriteLockBusy); a background writer is served
// after the others. Any wait ends with ctx's error when ctx ends. The wait is
// recorded on the request (WriteAdmission) and as the write.lock_wait stage.
func (m *coldWriteMutex) LockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.lockAs(ctx, nil)
}

// LockInstall takes the lock for a prepared reload's install of key's
// version, as LockContext does for ctx's class. When ctx is a peer install
// (WithPeerInstall) the install is served right after the current holder,
// ahead of writers already waiting (writeLockQueue bounds this so writers
// are not starved): a replica behind a peer's commit cannot serve its queued
// writers until the install lands. Any other reload, such as the one a
// writer runs for its own stale copy, keeps its place in the queue. Every
// waiter re-checks the installed generation under the lock, so the order is
// not a correctness property.
func (m *coldWriteMutex) LockInstall(ctx context.Context, key reloadInstallKey) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !peerInstall(ctx) {
		return m.lockAs(ctx, nil)
	}
	return m.lockAs(ctx, key)
}

type peerInstallKey struct{}

// WithPeerInstall marks ctx as a reload that installs changes another server
// committed (the freshness reload and the peer change listener). Only such
// a reload's install goes ahead of queued writers (LockInstall).
func WithPeerInstall(ctx context.Context) context.Context {
	return context.WithValue(ctx, peerInstallKey{}, true)
}

// PeerInstall reports whether ctx is a peer install (WithPeerInstall).
func PeerInstall(ctx context.Context) bool { return peerInstall(ctx) }

func peerInstall(ctx context.Context) bool {
	marked, _ := ctx.Value(peerInstallKey{}).(bool)
	return marked
}

func (m *coldWriteMutex) lockAs(ctx context.Context, installKey any) error {
	if err := m.lock(ctx, writeLockClassFrom(ctx), installKey); err != nil {
		return err
	}
	if admission := WriteAdmissionFrom(ctx); admission != nil {
		// Its metadata work may now use the write reserve.
		m.holderAdmission = admission
		admission.locked.Store(true)
	}
	return nil
}

func (m *coldWriteMutex) lock(ctx context.Context, class writeLockClass, installKey any) error {
	if m.shared != nil {
		for attempt := 0; ; attempt++ {
			if !m.shared.TryLock() {
				started := time.Now()
				if err := m.shared.lockLocal(ctx, class, installKey, 3); err != nil {
					return err
				}
				observeWriteLockWait(&coldWriterLockWaits, started)
			}
			if attempt < coldWriteRefreshAttempts && m.stale != nil && m.refresh != nil && m.stale() {
				m.shared.Unlock()
				m.refresh()
				continue
			}
			break
		}
		m.locked()
		return nil
	}
	return m.lockLocal(ctx, class, installKey, 6)
}

// lockLocal takes local (m has no shared lock). skip drops the lock's own
// frames from the recorded holder (heldBy).
func (m *coldWriteMutex) lockLocal(ctx context.Context, class writeLockClass, installKey any, skip int) error {
	if m.local.tryLock() {
		m.heldBy(skip)
		return nil
	}
	started := time.Now()
	admission := WriteAdmissionFrom(ctx)
	timing := telemetry.Begin(ctx, telemetry.WriteLockWait)
	var expired <-chan time.Time
	if class == writeLockInteractive {
		timer := time.NewTimer(time.Until(admission.lockDeadline()))
		defer timer.Stop()
		expired = timer.C
	}
	err := m.local.lock(ctx.Done(), func() error { return context.Cause(ctx) }, expired, class, installKey)
	waited := time.Since(started)
	if installKey != nil {
		timing.EndKind("install")
	} else {
		timing.EndKind(class.String())
	}
	admission.noteLockWait(waited)
	if err != nil {
		writeLockRefusals.Add(1)
		if errors.Is(err, ErrWriteLockBusy) {
			admission.Refuse(telemetry.WriteLockWait, "write_lock_busy")
		}
		return err
	}
	observeWriteLockWait(&writerLockWaits, started)
	m.heldBy(skip)
	return nil
}

// writeLockRefusals counts write lock waits that ended without the lock.
var writeLockRefusals atomic.Int64

// held records the new holder of local (the caller holds it).
func (m *coldWriteMutex) held() {
	m.heldBy(4)
}

// heldBy records the holder from the frame skip levels above
// runtime.Callers: the writer, or the COLD facade's lock that took the
// shared lock for its writer (writeLockHolderName).
func (m *coldWriteMutex) heldBy(skip int) {
	m.holder = writeLockHolder{}
	runtime.Callers(skip, m.holder[:])
	m.acquired = time.Now()
}

// writeLockWaitStats counts the writers that found a store's write lock held
// and how long they waited (load measurement). writerLockWaits covers every
// writer of a live store; coldWriterLockWaits the COLD facades among them.
type writeLockWaitStats struct{ waits, nanos, longest atomic.Int64 }

var writerLockWaits, coldWriterLockWaits writeLockWaitStats

func observeWriteLockWait(stats *writeLockWaitStats, started time.Time) {
	waited := int64(time.Since(started))
	stats.waits.Add(1)
	stats.nanos.Add(waited)
	storeMaxInt64(&stats.longest, waited)
}

// locked runs onLock; if it panics the shared lock is returned first, so a
// panicking COLD write never leaves the live store's writers locked out.
func (m *coldWriteMutex) locked() {
	if m.onLock == nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			m.shared.Unlock()
			panic(recovered)
		}
	}()
	m.onLock()
}

func (m *coldWriteMutex) Unlock() {
	if confirm := m.confirm; confirm != nil {
		m.confirm = nil
		defer confirm()
	}
	if admission := m.holderAdmission; admission != nil {
		m.holderAdmission = nil
		admission.locked.Store(false)
	}
	if m.shared != nil {
		// The shared lock is returned even when publication panics.
		defer m.shared.Unlock()
		if m.onUnlock != nil {
			m.onUnlock()
		}
		return
	}
	holder, acquired := m.holder, m.acquired
	m.releases.Add(1)
	m.local.unlock()
	noteWriteLockHold(&holder, acquired)
}

func (m *coldWriteMutex) TryLock() bool {
	if m.shared != nil {
		if !m.shared.TryLock() {
			return false
		}
		m.locked()
		return true
	}
	if !m.local.tryLock() {
		return false
	}
	m.held()
	return true
}

type coldFullWrite struct {
	// legacy marks a default COLD legacy write (coldLegacyMutation).
	legacy      bool
	parent      *SQLiteStore
	requested   string
	workspace   string
	source      *metadataLogicalSource
	prepared    *coldFullPublication
	decoded     *metadataLogicalBuilder
	publishBase *coldPublishBase
}

type coldFullPublication struct {
	ctx       context.Context
	workspace string
	source    *metadataLogicalSource
	policy    domain.Bootstrap
	costs     map[string]int
	total     int
	capture   *metadataCommitStamp
}

func (w *coldFullWrite) close() {
	if w.prepared != nil && w.prepared.source != nil {
		w.prepared.source.Release()
	}
	if w.source != nil {
		w.source.Release()
	}
	if w.decoded != nil {
		w.decoded.Close()
	}
	w.decoded = nil
	w.prepared, w.source = nil, nil
}

// withColdFullMutation covers only the original full metadata writer. It
// deliberately does not redirect optimized writers or content transactions.
// Their precommit and notification-signal publication boundaries differ.
func (s *SQLiteStore) withColdFullMutation(ctx context.Context, workspace, event string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if s.metadataResidency == nil {
		return s.mutateFull(ctx, workspace, event, payload, mutate)
	}
	_, scoped := mutationScopeFromContext(ctx)
	if mutate == nil || scoped || UsesIssueRecordMutations(ctx) || projectRecordSelectionEnabled(ctx) ||
		!metadataOnlyMutation(event, payload) || userSettingsRecordMutation(event, payload) ||
		standaloneFavoriteMutation(event, payload) || metadataTeamMutation(event, payload) ||
		event == "loop.output_contract" || event == "workspace_preferences.updated" && featureFlagsOnly(payload) {
		return fmt.Errorf("%w: cold mutation requires original full metadata dispatch", ErrBoundedMetadataCoverage)
	}
	return s.withColdMutationStore(ctx, workspace, func(ctx context.Context, facade *SQLiteStore) error {
		return facade.mutateFull(ctx, workspace, event, payload, mutate)
	})
}

// withColdMutation retains the original public aggregate dispatcher, including
// audit collection. Only writer paths with precommit publication hooks qualify.
func (s *SQLiteStore) withColdMutation(ctx context.Context, workspace, event string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if s.metadataResidency == nil {
		return s.MutateWorkspaceWithAggregate(ctx, workspace, event, payload, mutate)
	}
	_, scoped := mutationScopeFromContext(ctx)
	loopContract := event == "loop.output_contract"
	if mutate == nil || scoped || UsesIssueRecordMutations(ctx) || projectRecordSelectionEnabled(ctx) ||
		!metadataOnlyMutation(event, payload) && !loopContract && !metadataTeamMutation(event, payload) {
		return fmt.Errorf("%w: cold mutation writer is not integrated", ErrBoundedMetadataCoverage)
	}
	return s.withColdMutationStore(ctx, workspace, func(ctx context.Context, facade *SQLiteStore) error {
		return facade.MutateWorkspaceWithAggregate(ctx, workspace, event, payload, mutate)
	})
}

func (s *SQLiteStore) withColdMutationStore(ctx context.Context, workspace string, run func(context.Context, *SQLiteStore) error) error {
	if s.metadataResidency == nil {
		return run(ctx, s)
	}
	return s.withColdMetadataRead(ctx, func(ctx context.Context, facade *SQLiteStore) error {
		if facade.coldWrite != nil {
			return ErrMetadataRecordQuery
		}
		state := &coldFullWrite{parent: s, requested: workspace}
		facade.coldWrite, facade.writeMu.shared = state, &s.writeMu
		defer func() {
			state.close()
			facade.coldWrite, facade.writeMu.shared = nil, nil
		}()
		return run(ctx, facade)
	})
}

// COLD full writes that decoded their facade again under the lock, and those
// whose facade already held the parent's installed generation.
var coldFullWriteDecodes, coldFullWriteDecodeSkips atomic.Int64

// coldFacadeCurrentLocked reports whether the facade's decoded image of the
// requested workspace is the decode of the parent's installed generation: it
// pins that generation (onLock refreshed it under the lock) and no earlier
// write of this request changed it (a write's publication installs another
// generation in the parent). The caller holds the parent's write lock.
func (s *SQLiteStore) coldFacadeCurrentLocked(read *coldMetadataRead, state *coldFullWrite) bool {
	parent := s.coldParent
	if parent == nil || parent != state.parent || read == nil || read.facade != s {
		return false
	}
	s.mu.RLock()
	workspace := state.requested
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	s.mu.RUnlock()
	read.mu.Lock()
	pinned := read.sources[workspace]
	read.mu.Unlock()
	r := parent.metadataResidency
	r.mu.Lock()
	current := r.logical[workspace]
	r.mu.Unlock()
	// (Every pinned generation is decoded into the facade with its pin.)
	return pinned != nil && pinned == current
}

// The parent write lock is already held; refresh explicitly before the
// original callback chooses its base. Errors never hide inside mutex methods.
func (s *SQLiteStore) refreshColdFullWriteLocked(ctx context.Context) (string, error) {
	state := s.coldWrite
	// Original conflict refresh changes only the facade's conflicting rows.
	// Preserve that retry base while the parent's generation is unchanged.
	if state.source != nil {
		parent := state.parent
		parent.mu.RLock()
		selected := state.requested
		if selected == "" {
			selected = parent.lastWorkspaceKey
		}
		parent.metadataResidency.mu.Lock()
		unchanged := selected == state.workspace && parent.metadataResidency.logical[selected] == state.source
		parent.metadataResidency.mu.Unlock()
		parent.mu.RUnlock()
		if unchanged {
			if state.prepared != nil && state.prepared.source != nil {
				state.prepared.source.Release()
			}
			state.prepared = nil
			if state.decoded != nil {
				state.decoded.Close()
				state.decoded = nil
			}
			return selected, nil
		}
	}
	retry := state.source != nil
	state.close()
	read := ctx.Value(coldMetadataReadKey{}).(*coldMetadataRead)
	if retry || !s.coldFacadeCurrentLocked(read, state) {
		// (A first attempt whose facade already holds the parent's installed
		// generation, as onLock leaves it, keeps that decode: decoding the
		// same generation again under the lock gave the same image.)
		if err := s.refreshColdMetadataRead(ctx, state.requested); err != nil {
			return "", err
		}
		coldFullWriteDecodes.Add(1)
	} else {
		coldFullWriteDecodeSkips.Add(1)
	}
	workspace := state.requested
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	read.mu.Lock()
	source := read.sources[workspace]
	if source == nil {
		read.mu.Unlock()
		return "", fmt.Errorf("workspace %q: not found", workspace)
	}
	err := source.Retain()
	read.mu.Unlock()
	if err != nil {
		return "", err
	}
	state.source = source
	state.workspace = workspace
	stamp := source.Stamp()
	s.mu.Lock()
	if stamp.revision >= 0 {
		s.setCopyRevisionLocked(workspace, stamp)
		if checks := source.progressChecks.Load(); checks != nil && !source.behind.Load() {
			revision := s.copyRevisions[workspace]
			revision.progressChecks = checks
			s.copyRevisions[workspace] = revision
		}
	} else {
		s.forgetCopyRevisionLocked(workspace)
	}
	s.mu.Unlock()
	return workspace, nil
}

// Only the fresh standard JSON decode is audited, before native import inputs
// are restored. The operation owns these bounded location receipts until retry
// or publication; the installed graph itself is never treated as JSON input.
func (s *SQLiteStore) setColdMetadataRecords(ctx context.Context, data *domain.Bootstrap, records map[metadataRecordKey][]byte) error {
	state := s.coldWrite
	if state == nil || state.source == nil {
		return ErrMetadataRecordQuery
	}
	if state.decoded == nil {
		var err error
		state.decoded, err = newMetadataLogicalBuilder(metadataLogicalSourceScratchContext(ctx, state.source))
		if err != nil {
			return err
		}
	}
	return setMetadataRecordsDecoded(data, records, state.decoded.auditJSONLocations)
}

func (s *SQLiteStore) prepareColdFullWrite(ctx context.Context, tx *sqlTx, workspace string, data domain.Bootstrap) (err error) {
	state := s.coldWrite
	if state.legacy {
		// A default COLD legacy write publishes through the parent when it
		// returns the write lock (coldLegacyWrite): from the records it
		// changed, or reloaded from SQL, so the installed image is the one a
		// reload produces. An image prepared here from the writer's own
		// result would be its unnormalized values.
		return nil
	}
	if state.prepared != nil || state.source == nil {
		return ErrMetadataRecordQuery
	}
	// A default COLD legacy write persisted its issue and content records
	// in this transaction, exactly as legacy; only the metadata image is
	// published (collectionMetadata below drops the record collections).
	if !coldLegacyWrite(ctx) && (data.Issues != nil || data.Activities != nil || data.Comments != nil ||
		data.Notifications != nil || data.NotificationDeliveries != nil) {
		return fmt.Errorf("%w: cold metadata callback changed external collections", ErrBoundedMetadataCoverage)
	}
	// The postimage replaces the installed generation: it joins its lineage
	// (logical_spool_group.go).
	builder, err := newMetadataLogicalBuilderIn(metadataLogicalSourceScratchContext(ctx, state.source), state.source.spoolGroup())
	if err != nil {
		return err
	}
	defer builder.Close()
	for _, storage := range state.source.stores {
		if err := builder.inheritLocations(storage); err != nil {
			return err
		}
	}
	if state.decoded != nil {
		if err := builder.inheritLocations(state.decoded.storage); err != nil {
			return err
		}
	}
	if err := builder.inheritTimestampInputs(ctx); err != nil {
		return err
	}
	data = collectionMetadata(data)
	value := reflect.ValueOf(data)
	for index := 0; index < value.NumField(); index++ {
		field := value.Type().Field(index)
		part := value.Field(index)
		if field.Tag.Get("json") == "-" && field.Name != "NextIssueNumber" {
			part = reflect.Zero(part.Type())
		}
		node, err := builder.writeValue(part, 0, false)
		if err != nil {
			return err
		}
		if node.unavailable {
			return fmt.Errorf("%w: cold postimage field %s", ErrBoundedMetadataCoverage, field.Name)
		}
		builder.source.fields[index] = node
	}
	source, err := builder.Finish(copyStamp{workspaceID: data.Workspace.ID, revision: -1})
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			source.Release()
		}
	}()
	parent := state.parent
	policy, cost, err := parent.metadataLogicalPolicy(ctx, source)
	if err != nil {
		return err
	}
	r := parent.metadataResidency
	r.mu.Lock()
	costs := make(map[string]int, len(r.policy))
	total := cost
	for key, bytes := range r.policy {
		if key != workspace {
			costs[key] = bytes
			total += bytes
		}
	}
	limit := r.policyLimit
	r.mu.Unlock()
	if total > limit {
		return ErrMetadataWorkBudget
	}
	costs[workspace] = cost
	state.prepared = &coldFullPublication{
		ctx:       ctx,
		workspace: workspace, source: source, policy: policy, costs: costs,
		total: total, capture: tx.captureMetadataCommitStamp(workspace),
	}
	return nil
}

// Preparation completed before commit and the shared write lock excludes
// competing metadata installs. This transfers ownership without fallible work.
func (s *SQLiteStore) installColdFullWriteLocked(workspace string, write *metadataWrite, current copyRevision, currentOK bool) {
	state := s.coldWrite
	prepared := state.prepared
	if state.legacy && prepared == nil {
		// A default COLD legacy write publishes through the parent when it
		// returns the write lock (prepareColdFullWrite prepares nothing).
		return
	}
	if prepared == nil || prepared.workspace != workspace {
		panic("cold full mutation has no prepared publication")
	}
	stamp, ready := prepared.capture.result()
	if !ready {
		panic("cold full mutation installed before commit")
	}
	sourceStamp := copyStamp{workspaceID: prepared.policy.Workspace.ID, revision: -1}
	if write != nil && currentOK && write.workspace == workspace && current.epoch == write.base.epoch {
		write.mu.Lock()
		if write.exact && write.base.workspaceID == stamp.workspaceID && write.next == stamp.revision {
			sourceStamp = stamp
		}
		write.mu.Unlock()
	}
	prepared.source.stamp = sourceStamp
	if write != nil {
		prepared.source.rememberProjectProgressChecks(write.progressChecks)
	}
	parent := state.parent
	parent.confirmPublicationOnUnlock(prepared.ctx, workspace, prepared.source, stamp, true)
	if prepared.source.behind.Load() {
		stamp.revision = -1
	}
	parent.mu.Lock()
	r := parent.metadataResidency
	r.mu.Lock()
	previous := r.logical[workspace]
	parent.workspaces[workspace] = prepared.policy
	parent.lastWorkspaceKey = workspace
	parent.forgetCopyRevisionLocked(workspace)
	r.logical[workspace] = prepared.source
	r.policy, r.policyBytes = prepared.costs, prepared.total
	r.stamps[workspace], r.applied[workspace] = stamp, 0
	prepared.source = nil
	r.mu.Unlock()
	parent.mu.Unlock()
	if previous != nil {
		previous.Release()
	}
	state.prepared = nil
}
