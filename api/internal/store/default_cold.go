package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// Default COLD routing (owner decision of 2026-11-14): HOT consumers are
// migrated to bounded reads and writes; COLD consumers keep their full legacy
// behaviour behind per-replica admission limits.
//
// A ColdScope marks a request whose route is not proven bounded; WithColdWork
// marks background COLD work. In either, a COLD need never holds the COLD
// slot beyond its own operation, so a long request (a stream, a terminal, an
// MCP session) or a long job never holds it between operations:
//
//   - a write that no migrated bounded writer selects takes the slot, runs
//     its literal legacy dispatch on a COLD facade and publishes exactly as
//     the registered COLD writers do, then returns the slot
//     (coldLegacyMutation);
//   - a legacy projection (PagedWorkspaceMetadata, the authorization's
//     request view) is read from a legacy view of the installed workspace.
//
// The slot is a FIFO queue (coldSlotQueue). A live request's wait is bounded:
// a request beyond the queue limit, or one that waited past the timeout, gets
// ErrColdMetadataBusy, which the server answers with 503 + Retry-After.
// Background COLD work waits for as long as its own context allows. The
// server bounds COLD projections separately from HOT ones (its COLD projection
// gate), so a COLD request never holds a slot a HOT one waits for.
//
// The legacy whole-workspace accessors (WorkspaceMetadata, BootstrapFor,
// BootstrapForUser, WorkspaceMetadataFields of a non-resident field) carry no
// request context, so they cannot tell a COLD request from any other caller.
// With bounded metadata on they answer from a per-call legacy view of the
// installed workspace (coldAccessorView): the complete image decoded from the
// installed logical source, the same decode the COLD facade performs, so the
// answer is exactly the legacy one. Those decodes are serialized per replica
// on their own lane, which never waits for the COLD slot (a COLD facade's
// callback may call them while it holds the slot).

type coldScopeKey struct{}

// ColdScope marks one COLD request and caches its authorization view.
type ColdScope struct {
	mu      sync.Mutex
	pattern string
	closed  bool
	// view is the request's legacy view for the authorization projection
	// (ColdRequestView), decoded once and dropped at Close.
	view      *SQLiteStore
	viewStore *SQLiteStore
	copyReuse *coldCopyReuse
}

// WithColdScope opens a COLD scope for ctx. pattern names the route for
// diagnostics. The caller must Close the scope when the request ends; work
// the request leaves running stays COLD per operation.
func WithColdScope(ctx context.Context, pattern string) (context.Context, *ColdScope) {
	scope := &ColdScope{pattern: pattern}
	return context.WithValue(ctx, coldScopeKey{}, scope), scope
}

// ColdScopeFromContext returns the COLD scope ctx carries.
func ColdScopeFromContext(ctx context.Context) (*ColdScope, bool) {
	scope, ok := ctx.Value(coldScopeKey{}).(*ColdScope)
	return scope, ok && scope != nil
}

// InColdScope reports whether ctx runs inside an open COLD scope.
func InColdScope(ctx context.Context) bool {
	scope, ok := ColdScopeFromContext(ctx)
	if !ok {
		return false
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	return !scope.closed
}

type coldWorkKey struct{}

// WithColdWork marks background COLD work (a ticker, a worker, a job, a loop
// run): with bounded metadata on, each of its COLD needs takes the COLD slot
// for that operation only.
func WithColdWork(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, coldWorkKey{}, name)
}

type coldRequestTool struct{}

// WithColdTool lets a tool borrow a compatibility view. On a live request
// it keeps the request's wait limits, including when an agent supplied a
// background marker. A worker without a request keeps its normal priority.
func WithColdTool(ctx context.Context) context.Context {
	if busy, _ := ctx.Value(legacyViewBusyKey{}).(*legacyViewBusy); busy != nil && !busy.ended.Load() {
		if ctx.Value(toolWriteOutcomeKey{}) == nil {
			ctx = IndependentWriteWaits(ctx)
		}
		return context.WithValue(ctx, coldWorkKey{}, coldRequestTool{})
	}
	return WithColdWork(ctx, "flow tool")
}

// coldCapable reports whether ctx may run COLD needs: a COLD scope (open, or
// closed for work the request left running) or COLD work.
func coldCapable(ctx context.Context) bool {
	if _, scoped := ColdScopeFromContext(ctx); scoped {
		return true
	}
	return ctx.Value(coldWorkKey{}) != nil
}

// InColdFacade reports whether ctx runs inside the callback of a COLD facade
// (it holds the COLD slot), which bounds its projections itself.
func InColdFacade(ctx context.Context) bool {
	read, ok := ctx.Value(coldMetadataReadKey{}).(*coldMetadataRead)
	if !ok {
		return false
	}
	read.mu.Lock()
	defer read.mu.Unlock()
	return read.facade != nil
}

// Pattern names the scope's route.
func (c *ColdScope) Pattern() string { return c.pattern }

// Close ends the scope and drops its view.
func (c *ColdScope) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	view, reuse := c.view, c.copyReuse
	c.view, c.viewStore, c.copyReuse, c.closed = nil, nil, nil, true
	c.mu.Unlock()
	graphCleared := view == nil
	if view != nil && view.mu.TryLock() {
		view.workspaces, view.viewer = nil, domain.User{}
		view.lastWorkspaceKey = ""
		view.coldParent = nil
		view.mu.Unlock()
		graphCleared = true
	}
	if graphCleared && reuse != nil {
		reuse.Close()
	}
}

// ColdRequestView returns the COLD request's legacy view of workspace for its
// authorization projection: a legacy store holding the installed image,
// decoded once per request on the legacy-view lane (no COLD slot) and kept
// until the scope closes, so the projection and the values authorization
// hands to the handler are the legacy ones. Outside an open scope, or flag
// off, it returns s.
func (s *SQLiteStore) ColdRequestView(ctx context.Context, workspace string) (*SQLiteStore, error) {
	scope, ok := ColdScopeFromContext(ctx)
	if !ok || s.metadataResidency == nil || s.coldParent != nil {
		return s, nil
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.closed {
		return s, nil
	}
	if scope.view != nil && scope.viewStore == s && scope.view.lastWorkspaceKey == workspace {
		return scope.view, nil
	}
	copyCtx := ctx
	if scope.copyReuse == nil {
		copyCtx, scope.copyReuse, _ = beginColdCopyReuse(ctx)
	}
	copyCtx = context.WithValue(copyCtx, coldCopyReuseKey{}, scope.copyReuse)
	view, release, handled, err := s.coldAccessorViewKept(copyCtx, "ColdRequestView", workspace, nil, true, false)
	if !handled {
		return s, nil
	}
	release()
	if err != nil {
		return nil, err
	}
	if view == nil {
		// A missing workspace: the live store answers it as before.
		return s, nil
	}
	scope.view, scope.viewStore = view, s
	return view, nil
}

// ErrColdMetadataBusy reports that the COLD slot's queue was full or the wait
// ran out; the request may be retried (503 + Retry-After).
var ErrColdMetadataBusy = errors.New("the workspace is busy with other requests; retry in a moment")

// ColdMetadataBusyRetryAfter is the retry delay answered with
// ErrColdMetadataBusy.
const ColdMetadataBusyRetryAfter = 5 * time.Second

// coldSlotQueue is the replica's COLD slot pool: waiters are served in
// arrival order (a buffered channel's blocked senders queue FIFO), at most
// limit of them, each for at most timeout.
type coldSlotQueue struct {
	slot    chan struct{}
	waiting atomic.Int64
	limit   atomic.Int64
	timeout atomic.Int64
}

var coldSlotQueues sync.Map // *metadataResidency -> *coldSlotQueue

func (r *metadataResidency) coldQueue() *coldSlotQueue {
	// FLOW_COLD_SLOTS (default one per GiB of the memory ceiling, 1 to 4):
	// concurrent COLD facades per replica. Each holds its own copy of the
	// decoded workspace; COLD writes stay serialized by the shared write
	// lock.
	r.coldOnce.Do(func() { r.coldSlot = make(chan struct{}, metadataColdSlots()) })
	if queue, ok := coldSlotQueues.Load(r); ok {
		return queue.(*coldSlotQueue)
	}
	queue := &coldSlotQueue{slot: r.coldSlot}
	queue.limit.Store(int64(envPositiveInt("FLOW_COLD_QUEUE_LIMIT", 64)))
	queue.timeout.Store(int64(envPositiveDuration("FLOW_COLD_QUEUE_TIMEOUT", 15*time.Second)))
	actual, _ := coldSlotQueues.LoadOrStore(r, queue)
	return actual.(*coldSlotQueue)
}

// SetColdQueueForTesting sets the COLD slot's queue limit and wait timeout.
func (s *SQLiteStore) SetColdQueueForTesting(limit int, timeout time.Duration) {
	queue := s.metadataResidency.coldQueue()
	queue.limit.Store(int64(limit))
	queue.timeout.Store(int64(timeout))
}

// ColdSlotWaitingForTesting reports how many waiters the COLD slot has.
func (s *SQLiteStore) ColdSlotWaitingForTesting() int64 {
	return s.metadataResidency.coldQueue().waiting.Load()
}

// acquire waits for the slot in arrival order. A live request's wait fails
// with ErrColdMetadataBusy when limit others already wait or the wait times
// out; any wait fails with the context's error when the caller leaves.
func (q *coldSlotQueue) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case q.slot <- struct{}{}:
		coldSlotHolders.Add(1)
		coldSlotAcquisitions.Add(1)
		return nil
	default:
	}
	// Only a live request's wait is bounded (requestColdWait); background
	// COLD work and work a request left running wait for as long as their
	// own context allows, as the legacy store let them.
	// A refusal is recorded on the request too: a handler that answers the
	// busy error as an error of its own (403, 404) is answered 503 +
	// Retry-After, as a refused legacy-view wait is.
	busy := requestColdWait(ctx)
	request := busy != nil
	if q.waiting.Add(1) > q.limit.Load() && request {
		q.waiting.Add(-1)
		coldSlotRefusals.Add(1)
		busy.refused.Store(true)
		return ErrColdMetadataBusy
	}
	defer q.waiting.Add(-1)
	defer observeColdSlotWait(time.Now())
	defer telemetry.Begin(ctx, telemetry.ColdSlotWait).End()
	var expired <-chan time.Time
	if request {
		wait := time.Duration(q.timeout.Load())
		if write := WriteAdmissionFrom(ctx); write != nil {
			if write.QueueWaitOnly() {
				defer write.NoteQueueWait(time.Now())
			}
			if _, tool := ctx.Value(coldWorkKey{}).(coldRequestTool); tool && !write.QueueWaitOnly() {
				wait = min(wait, InteractiveWriteAdmissionBudget())
			} else {
				wait = min(wait, max(0, time.Until(write.Deadline())))
			}
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case q.slot <- struct{}{}:
		coldSlotHolders.Add(1)
		coldSlotAcquisitions.Add(1)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-expired:
		coldSlotRefusals.Add(1)
		busy.refused.Store(true)
		WriteAdmissionFrom(ctx).Refuse(telemetry.ColdSlotWait, "cold_slot_busy")
		pattern := ""
		if scope, ok := ColdScopeFromContext(ctx); ok {
			pattern = scope.Pattern()
		}
		slog.Warn("bounded metadata: COLD slot wait timed out", "timeout", time.Duration(q.timeout.Load()), "waiting", q.waiting.Load(), "cold_scope_route", pattern, "cold_work_or_scope", coldCapable(ctx))
		return ErrColdMetadataBusy
	}
}

func (q *coldSlotQueue) release() {
	coldSlotHolders.Add(-1)
	<-q.slot
}

// The waits for the COLD slot that found it held: how many, how long in total
// and at most (load measurement; an uncontended acquisition waits for none).
var coldSlotWaits, coldSlotWaitNanos, coldSlotWaitMax atomic.Int64

func observeColdSlotWait(started time.Time) {
	waited := int64(time.Since(started))
	coldSlotWaits.Add(1)
	coldSlotWaitNanos.Add(waited)
	storeMaxInt64(&coldSlotWaitMax, waited)
}

func storeMaxInt64(target *atomic.Int64, value int64) {
	for {
		current := target.Load()
		if value <= current || target.CompareAndSwap(current, value) {
			return
		}
	}
}

// coldSlotHolders counts the COLD slots held process-wide.
var coldSlotHolders, coldSlotRefusals atomic.Int64

// coldSlotAcquisitions counts COLD slot acquisitions process-wide.
var coldSlotAcquisitions atomic.Int64

// ColdSlotAcquisitionsForTesting reports how many times a COLD slot was taken.
func ColdSlotAcquisitionsForTesting() int64 { return coldSlotAcquisitions.Load() }

// ColdSlotsHeldForTesting reports how many COLD slots are held right now.
func ColdSlotsHeldForTesting() int64 { return coldSlotHolders.Load() }

// ColdSlotRefusalsForTesting reports how many COLD slot waits were refused.
func ColdSlotRefusalsForTesting() int64 { return coldSlotRefusals.Load() }

func envPositiveInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil && value > 0 {
		return value
	}
	return fallback
}

func envPositiveDuration(name string, fallback time.Duration) time.Duration {
	if value, err := time.ParseDuration(os.Getenv(name)); err == nil && value > 0 {
		return value
	}
	return fallback
}

// coldAccessorObservers report each legacy accessor a bounded store served
// through its legacy view (flag-on route sweep/a proven-bounded route makes none).
var coldAccessorLanes sync.Map // *metadataResidency -> chan struct{}

// accessorLane is the replica's legacy-view lane: FLOW_COLD_VIEW_LANES
// (default one per GiB of the memory ceiling, 1 to 4) decodes at once, each
// using the shared decoded image for read-only projection inputs.
func (r *metadataResidency) accessorLane() chan struct{} {
	if lane, ok := coldAccessorLanes.Load(r); ok {
		return lane.(chan struct{})
	}
	lane, _ := coldAccessorLanes.LoadOrStore(r, make(chan struct{}, metadataColdViewLanes()))
	return lane.(chan struct{})
}

// coldAccessorView returns a legacy store holding the installed image of the
// requested workspace (only fields, plus the workspace record, when fields is
// set), decoded from the installed logical source. handled is false when the
// store is not bounded, the read names only resident fields, or the store has
// no installed logical source (a test view without a capture keeps the
// resident skeleton). view is nil when the workspace does not exist. release
// must be called once the accessor's answer is built.
func (s *SQLiteStore) coldAccessorView(ctx context.Context, accessor, workspace string, fields []string) (view *SQLiteStore, release func(), handled bool) {
	view, release, handled, _ = s.coldAccessorViewKept(ctx, accessor, workspace, fields, false, false)
	return view, release, handled
}

// coldProjectionView lends an immutable image to a legacy accessor that
// deep-copies its projection before filtering or returning it.
func (s *SQLiteStore) coldProjectionView(ctx context.Context, accessor, workspace string) (view *SQLiteStore, release func(), handled bool) {
	view, release, handled, _ = s.coldAccessorViewKept(ctx, accessor, workspace, nil, false, true)
	return
}

// coldAccessorViewKept is coldAccessorView; with keep, release returns the
// lane and the installed source but leaves the decoded view usable (its
// values are its own memory) for the caller to keep.
func (s *SQLiteStore) coldAccessorViewKept(ctx context.Context, accessor, workspace string, fields []string, keep, borrow bool) (view *SQLiteStore, release func(), handled bool, err error) {
	r := s.metadataResidency
	if r == nil || s.coldParent != nil {
		return nil, nil, false, nil
	}
	if fields != nil {
		residency := metadataResidencyFields()
		resident := true
		for _, name := range fields {
			if mode := residency[name]; mode != "core" && mode != "policy" {
				resident = false
				accessor += "(" + name + ")"
				break
			}
		}
		if resident {
			return nil, nil, false, nil
		}
	}
	s.mu.RLock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	_, exists := s.workspaces[workspace]
	s.mu.RUnlock()
	r.mu.Lock()
	logical := r.logical[workspace] != nil
	r.mu.Unlock()
	if !exists {
		// Not found, as the legacy accessor answers.
		return nil, func() {}, true, nil
	}
	if !logical {
		// No installed logical image of this workspace (a test view that
		// captured another one): the resident read as before.
		return nil, nil, false, nil
	}
	if observe, ok := skeletalReadObservers.Load(s); ok {
		observe.(func(string))(accessor)
	}
	coldAccessorReads.Add(1)
	none := func() {}
	lane := r.accessorLane()
	if err := r.waitLegacyViewLane(ctx, lane, accessor); err != nil {
		return nil, none, true, err
	}
	release = func() { <-lane }
	s.mu.RLock()
	r.mu.Lock()
	source := r.logical[workspace]
	view = s.newColdFacadeLocked(1)
	view.lastWorkspaceKey = workspace
	if source == nil {
		err = ErrBoundedMetadataCoverage
	} else {
		err = source.Retain()
	}
	r.mu.Unlock()
	s.mu.RUnlock()
	if err != nil {
		coldAccessorFailures.Add(1)
		return nil, release, true, err
	}
	done := release
	release = func() {
		source.Release()
		if !keep {
			view.mu.Lock()
			view.workspaces, view.coldParent = nil, nil
			view.mu.Unlock()
		}
		done()
	}
	decodeStarted := time.Now()
	if err := view.decodeColdWorkspace(ctx, workspace, source, fields, borrow); err != nil {
		coldAccessorFailures.Add(1)
		release()
		return nil, none, true, err
	}
	decoded := int64(time.Since(decodeStarted))
	coldAccessorDecodeNanos.Add(decoded)
	storeMaxInt64(&coldAccessorDecodeMax, decoded)
	observeLegacyViewAccessor(accessor, decoded)
	return view, release, true, nil
}

// coldAccessorReads counts the legacy views served.
var coldAccessorReads atomic.Int64

// ColdAccessorReadsForTesting reports how many legacy accessor reads bounded
// stores served through their legacy view.
func ColdAccessorReadsForTesting() int64 { return coldAccessorReads.Load() }

// Decode cost of COLD facades and legacy views (the measured hydration time).
var coldFacadeDecodes, coldFacadeDecodeNanos, coldAccessorDecodeNanos atomic.Int64

// The longest single decode of each kind (the periodic stats line).
var coldFacadeDecodeMax, coldAccessorDecodeMax atomic.Int64

// legacyViewAccessors counts the decoded legacy views by accessor (a fixed
// code label, with the first non-resident field it asked for), so the
// periodic stats line names the callers behind viewDecodes.
var legacyViewAccessors sync.Map // string -> *legacyViewAccessorStats

type legacyViewAccessorStats struct{ reads, nanos, longest atomic.Int64 }

func observeLegacyViewAccessor(accessor string, decoded int64) {
	value, ok := legacyViewAccessors.Load(accessor)
	if !ok {
		value, _ = legacyViewAccessors.LoadOrStore(accessor, &legacyViewAccessorStats{})
	}
	stats := value.(*legacyViewAccessorStats)
	stats.reads.Add(1)
	stats.nanos.Add(decoded)
	storeMaxInt64(&stats.longest, decoded)
}

// LegacyViewAccessorsSnapshot reports each accessor's decoded legacy views:
// count, total decode nanoseconds and the longest decode.
func LegacyViewAccessorsSnapshot() map[string][3]int64 {
	result := map[string][3]int64{}
	legacyViewAccessors.Range(func(key, value any) bool {
		stats := value.(*legacyViewAccessorStats)
		result[key.(string)] = [3]int64{stats.reads.Load(), stats.nanos.Load(), stats.longest.Load()}
		return true
	})
	return result
}

// ColdHydrationStats reports the COLD facade decodes, their total time
// and the total time of legacy-view decodes so far.
func ColdHydrationStats() (facades int64, facadeTime, viewTime time.Duration) {
	return coldFacadeDecodes.Load(), time.Duration(coldFacadeDecodeNanos.Load()), time.Duration(coldAccessorDecodeNanos.Load())
}

// The shared write lock a COLD legacy write holds (HOT writers wait for it).
var coldWriteLocks, coldWriteLockNanos, coldWriteLockMax atomic.Int64

// Of the hold: bringing the facade to the installed generation (and taking
// the publication's base), and publishing the result.
var coldWriteSyncNanos, coldWritePublishNanos atomic.Int64

// Facade refreshes done outside the shared lock (coldWriteMutex.Lock).
var coldWriteRefreshes, coldWriteRefreshNanos atomic.Int64

// ColdWriteLockHoldStats reports how many times COLD legacy writes held
// the shared write lock, for how long in total and at most.
func ColdWriteLockHoldStats() (holds int64, total, longest time.Duration) {
	return coldWriteLocks.Load(), time.Duration(coldWriteLockNanos.Load()), time.Duration(coldWriteLockMax.Load())
}

// coldAccessorFailures counts legacy views that could not be decoded (the
// accessor then reports the workspace as missing, as skeletal workspace read refusal did).
var coldAccessorFailures atomic.Int64

// decodeColdWorkspace is decodeColdMetadataRead for one workspace, limited to
// fields (and the workspace record) when fields is set.
func (s *SQLiteStore) decodeColdWorkspace(ctx context.Context, workspace string, source *metadataLogicalSource, fields []string, borrow bool) error {
	if s.coldParent != nil && s.coldParent.metadataResidency != nil {
		r := s.coldParent.metadataResidency
		if borrow {
			image, _, err := r.residentImageBuild(ctx, workspace, source)
			if err != nil {
				return err
			}
			if image != nil {
				s.workspaces[workspace] = image.data
				return ctx.Err()
			}
		}
		data, err := r.decodeColdImage(ctx, workspace, source, fields)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.workspaces[workspace] = data
		s.mu.Unlock()
		return ctx.Err()
	}
	ctx = coldMetadataGenericDecodeContext(ctx, map[string]*metadataLogicalSource{workspace: source})
	ctx = withoutProjectProgress(ctx)
	var data domain.Bootstrap
	value := reflect.ValueOf(&data).Elem()
	index := 0
	err := source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		defer func() { index++ }()
		if fields != nil && name != "workspace" && !slices.Contains(fields, name) {
			return nil
		}
		decoded, err := node.Value(ctx, int(^uint(0)>>1))
		if err != nil {
			return err
		}
		value.Field(index).Set(decoded)
		return nil
	})
	if err != nil {
		return err
	}
	domain.RebuildTeamDirectory(&data)
	s.mu.Lock()
	s.workspaces[workspace] = data
	s.mu.Unlock()
	return ctx.Err()
}

type coldLegacyWriteKey struct{}
type coldLoopContractReadKey struct{}
type coldMutationFieldsKey struct{}

type coldMutationFields struct {
	workspace string
	fields    []string
}

// A COLD legacy write can hold a decoded facade while its first attempt waits
// for another replica's workspace lock. That lock attempt is side-effect free
// when it returns ErrWorkspaceLockBusy, so retry the complete legacy dispatch
// after the facade and slot have been released. Keep the retry count bounded
// by the request deadline and avoid retrying any other error.
const coldWorkspaceLockRetryAttempts = 3

var coldWorkspaceLockRetries atomic.Int64

func retryColdWorkspaceLock(ctx context.Context, run func() error) error {
	for attempt := 1; ; attempt++ {
		err := run()
		if MayHaveCommitted(err) || !errors.Is(err, coordination.ErrWorkspaceLockBusy) || attempt >= coldWorkspaceLockRetryAttempts {
			return err
		}
		coldWorkspaceLockRetries.Add(1)
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// coldLegacyWrite reports a default COLD legacy write (coldLegacyMutation).
func coldLegacyWrite(ctx context.Context) bool {
	selected, _ := ctx.Value(coldLegacyWriteKey{}).(bool)
	return selected
}

// coldLegacyMutation runs a COLD write that no migrated writer serves: the
// literal legacy dispatch on the scope's COLD facade, with the facade's write
// lock shared with the parent. Every legacy writer takes that lock around its
// base, transaction and install: right after it takes it the facade is
// brought to the parent's latest installed generation, and right before it
// returns it the parent reloads the workspace's installed image from SQL
// (a no-op when the writer published an exact image itself, as the full
// metadata writer does). Events, webhooks and realtime publications are the
// legacy writer's own.
func (s *SQLiteStore) coldLegacyMutation(ctx context.Context, workspace, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	// The team writer needs the directory before it can select the
	// subtree. Load a newly created workspace before pinning its image.
	if _, moving := teamParentChange(eventType, payload); moving && workspace != "" && !s.HasWorkspace(workspace) {
		if err := s.ReloadWorkspace(ctx, workspace); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrResourceAccessChanged
			}
			return PreWriteDatabaseError(err)
		}
	}
	if eventType == "loop.output_contract" && s.SmallRecordWritesEnabled() &&
		ctx.Value(coldMetadataReadKey{}) == nil && !projectRecordSelectionEnabled(ctx) && !UsesIssueRecordMutations(ctx) {
		_, scoped := mutationScopeFromContext(ctx)
		_, records := metadataRecordScopeFromContext(ctx)
		_, actor := actorFromContext(ctx)
		if !scoped && !records && !actor {
			return s.mutateBoundedLoopContract(ctx, workspace, payload, mutate)
		}
	}
	if s.dialect == "sqlite" && eventType == "loop.output_contract" &&
		!projectRecordSelectionEnabled(ctx) && ctx.Value(coldMetadataReadKey{}) == nil {
		ctx = context.WithValue(ctx, coldLoopContractReadKey{}, true)
	}
	if ctx.Value(coldMetadataReadKey{}) == nil {
		if fields := s.coldLegacyMutationFields(ctx, eventType, payload); len(fields) > 0 {
			if workspace == "" {
				s.mu.RLock()
				workspace = s.lastWorkspaceKey
				s.mu.RUnlock()
			}
			ctx = context.WithValue(ctx, coldMutationFieldsKey{}, coldMutationFields{workspace, fields})
		}
	}
	return s.coldLegacyWrite(ctx, workspace, func(ctx context.Context, facade *SQLiteStore) error {
		return facade.dispatchMutation(ctx, workspace, eventType, payload, mutate)
	})
}

func (s *SQLiteStore) coldLegacyMutationFields(ctx context.Context, event string, payload any) []string {
	if patch, input, ok := teamSettingsPatchFromContext(ctx, event, payload); ok {
		return teamSettingsPatchFields(input, patch.development(), s.webhookConfigured())
	}
	var fields []string
	switch event {
	case "sla_rule.created", "sla_rule.updated", "sla_rule.reordered":
		if scope, ok := mutationScopeFromContext(ctx); ok && scope.Resolve != nil {
			// The shared persistence step also reconciles pending import inputs.
			fields = append(slices.Clone(issueCallbackFields), "projects", "importJobs", "migrationJobs")
		}
	case "team.updated", "team.resource_pinned":
		if metadataOnlyMutation(event, payload) {
			fields, _ = metadataFieldsFromContext(ctx)
		}
	case "project.update_created", "project.update_updated":
		// The project and its update history are metadata. Creation's
		// resource scope loads reminder rows separately in the transaction.
		if scope, ok := metadataRecordScopeFromContext(ctx); ok {
			fields = append(metadataRecordFields(scope), "members")
		}
	}
	if len(fields) == 0 {
		return nil
	}
	fields = append(slices.Clone(fields), "viewer", "viewerRole")
	if s.webhookConfigured() {
		fields = append(fields, "webhooks", "loops", "integrationConnections")
	}
	return fields
}

// coldLegacyWrite runs one literal legacy writer (run, on the facade) as
// coldLegacyMutation describes.
//
// also names further workspace keys the write may create or remove (a
// rename's new key): each is published the same way, a key SQL no longer
// holds is dropped from the parent.
func (s *SQLiteStore) coldLegacyWrite(ctx context.Context, workspace string, run func(context.Context, *SQLiteStore) error, also ...string) error {
	ctx = context.WithValue(ctx, coldLegacyWriteKey{}, true)
	return retryColdWorkspaceLock(ctx, func() error {
		return s.withColdMutationStore(ctx, workspace, func(ctx context.Context, facade *SQLiteStore) error {
			facade.coldWrite.legacy = true
			requested := func() string {
				if key := facade.coldWrite.requested; key != "" {
					return key
				}
				facade.mu.RLock()
				defer facade.mu.RUnlock()
				return facade.lastWorkspaceKey
			}
			var locked time.Time
			var refreshFailure atomic.Pointer[error]
			// The store keeps installed logical sources (always in production;
			// a test view once it captured one): a key the write creates gets one.
			s.metadataResidency.mu.Lock()
			logical := len(s.metadataResidency.logical) != 0
			s.metadataResidency.mu.Unlock()
			// base: the inputs the installed generation is exact at when the
			// write takes the lock, so the publication can apply only what the
			// write changed (cold_incremental.go).
			var base *coldPublishBase
			// The lock callbacks run outside the mutation trace's lock window.
			// Refresh and publish with holder priority and their own allowance,
			// independently of the purge's selection and deletion pages.
			lockedCtx := ctx
			if ctx.Value(teamPurgeKey{}) != nil {
				lockedCtx = withCriticalAdmission(context.WithValue(ctx, metadataWorkLeaseKey{}, nil))
			}
			facade.writeMu.onLock = func() {
				ctx := lockedCtx
				locked = time.Now()
				refreshFailure.Store(nil)
				if s.coordinator != nil && logical {
					// Under the coordinator another replica may have committed
					// since this replica's installed generation: bring it up to
					// SQL incrementally, as the HOT writers do before their
					// write, so the facade syncs to an exact generation and the
					// legacy writer finds its copy current instead of reloading
					// the complete workspace from SQL under the lock. A failure
					// leaves that legacy reload to the writer.
					if err := s.reloadResidentWorkspace(context.WithValue(ctx, metadataWorkLeaseKey{}, nil), requested()); err != nil && ctx.Err() == nil {
						slog.Warn("bounded metadata: COLD legacy write could not reload its workspace incrementally", "workspace", requested(), "error", err)
					}
				}
				if err := facade.syncColdLegacyWriteLocked(ctx, requested()); err != nil {
					refreshFailure.Store(&err)
				}
				synced := time.Now()
				coldWriteSyncNanos.Add(int64(synced.Sub(locked)))
				if logical && !slices.ContainsFunc(also, func(key string) bool { return key != requested() }) {
					var reason string
					if base, reason = s.captureColdPublishBase(ctx, requested()); base == nil {
						noteColdPublishFallback(reason)
					}
				}
				facade.coldWrite.publishBase = base
			}
			facade.writeMu.onUnlock = func() {
				ctx := lockedCtx
				published := time.Now()
				workspace := requested()
				incremental := s.publishColdLegacyWriteLocked(ctx, workspace, logical, base)
				if revision, ok := facade.copyRevisionOf(workspace); ok && revision.progressChecks != nil {
					r := s.metadataResidency
					r.mu.Lock()
					r.logical[workspace].rememberProjectProgressChecks(revision.progressChecks)
					r.mu.Unlock()
				}
				base.release()
				base = nil
				facade.coldWrite.publishBase = nil
				for _, key := range also {
					if incremental && key == requested() {
						// Published exact at the stored stamp already.
						continue
					}
					s.publishColdLegacyWriteLocked(ctx, key, logical, nil)
				}
				coldWritePublishNanos.Add(int64(time.Since(published)))
				held := int64(time.Since(locked))
				coldWriteLocks.Add(1)
				coldWriteLockNanos.Add(held)
				for {
					longest := coldWriteLockMax.Load()
					if held <= longest || coldWriteLockMax.CompareAndSwap(longest, held) {
						break
					}
				}
			}
			facade.writeMu.stale = func() bool { return facade.coldFacadeStale(ctx, requested()) }
			facade.writeMu.refresh = func() {
				started := time.Now()
				// A failure is left to onLock, which refreshes (or withdraws the
				// workspace) under the lock.
				_ = facade.refreshColdMetadataRead(ctx, requested())
				coldWriteRefreshes.Add(1)
				coldWriteRefreshNanos.Add(int64(time.Since(started)))
			}
			defer func() {
				facade.writeMu.onLock, facade.writeMu.onUnlock = nil, nil
				facade.writeMu.stale, facade.writeMu.refresh = nil, nil
			}()
			err := run(ctx, facade)
			if err != nil {
				// Withdrawing a facade can make the writer report a missing
				// workspace. Preserve the failure that withdrew it.
				if cause := refreshFailure.Load(); cause != nil {
					return *cause
				}
			}
			return err
		})
	})
}

// coldReceiver is an empty legacy store sharing s's database and services,
// for a legacy method that reads SQL only (no installed workspace).
func (s *SQLiteStore) coldReceiver() *SQLiteStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.newColdFacadeLocked(0)
}

// coldFacadeStale reports whether the facade's base of workspace is not the
// parent's installed generation (syncColdLegacyWriteLocked would refresh it).
func (s *SQLiteStore) coldFacadeStale(ctx context.Context, workspace string) bool {
	read, ok := ctx.Value(coldMetadataReadKey{}).(*coldMetadataRead)
	parent := s.coldParent
	if !ok || parent == nil {
		return false
	}
	r := parent.metadataResidency
	r.mu.Lock()
	current := r.logical[workspace]
	r.mu.Unlock()
	read.mu.Lock()
	pinned := read.sources[workspace]
	read.mu.Unlock()
	return current == nil || current != pinned
}

// syncColdLegacyWriteLocked brings the facade to the parent's installed
// generation of workspace. The caller holds the parent's write lock. When the
// refresh fails the workspace is withdrawn from the facade, so the legacy
// writer fails (workspace not found) instead of writing from a stale base.
// The caller receives the refresh error.
func (s *SQLiteStore) syncColdLegacyWriteLocked(ctx context.Context, workspace string) error {
	read, ok := ctx.Value(coldMetadataReadKey{}).(*coldMetadataRead)
	parent := s.coldParent
	if !ok || parent == nil {
		return nil
	}
	r := parent.metadataResidency
	r.mu.Lock()
	current := r.logical[workspace]
	r.mu.Unlock()
	read.mu.Lock()
	pinned := read.sources[workspace]
	read.mu.Unlock()
	if current != nil && current == pinned {
		return nil
	}
	if err := s.refreshColdMetadataRead(ctx, workspace); err != nil {
		s.mu.Lock()
		delete(s.workspaces, workspace)
		s.mu.Unlock()
		return err
	}
	return nil
}

// publishColdLegacyWriteLocked publishes the parent's installed image of
// workspace after a COLD legacy write committed: from base and the records
// the write changed when that is shown exact (cold_incremental.go),
// else reloaded from SQL. The caller holds the parent's write lock.
// reloadResidentWorkspace keeps an image whose stamp already matches SQL.
// The write kept the catalog collections current in its own transaction, so
// either path checks only the journal (validateResidentCoverage).
func (s *SQLiteStore) publishColdLegacyWriteLocked(ctx context.Context, workspace string, logical bool, base *coldPublishBase) (incremental bool) {
	ctx = withMetadataWritePublication(context.WithoutCancel(ctx))
	if base != nil && base.workspace == workspace && s.publishColdLegacyWriteIncremental(ctx, base) {
		return true
	}
	started := time.Now()
	defer func() {
		coldPublishFulls.Add(1)
		coldPublishFullNanos.Add(int64(time.Since(started)))
	}()
	var present int
	switch err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&present); {
	case err != nil:
		s.markUnpublished(workspace)
		slog.Error("bounded metadata: COLD legacy write could not publish its workspace", "workspace", workspace, "error", err)
		return false
	case present == 0:
		// The legacy writer removed the key (a rename's old key).
		s.dropResidentWorkspace(workspace)
		return false
	}
	if base != nil && base.workspace == workspace {
		// The known publication was tried already.
		ctx = context.WithValue(ctx, coldReloadFullKey{}, true)
	}
	if err := s.reloadResidentWorkspaceLogical(ctx, workspace, logical); err != nil {
		s.markUnpublished(workspace)
		slog.Error("bounded metadata: COLD legacy write could not publish its workspace", "workspace", workspace, "error", err)
		return false
	}
	return false
}

// coldInstallHookForTesting runs inside a COLD write's install, while the
// facade's lock is held.
var coldInstallHookForTesting atomic.Pointer[func()]

// SetColdInstallHookForTesting sets (nil clears) the COLD install hook.
func SetColdInstallHookForTesting(hook func()) {
	if hook == nil {
		coldInstallHookForTesting.Store(nil)
		return
	}
	coldInstallHookForTesting.Store(&hook)
}

type workspaceRemovalProbe struct {
	mark   any
	source *metadataLogicalSource
}

// dropResidentWorkspace removes workspace from the bounded store's installed
// image after a COLD legacy write removed it from SQL (a rename's old key):
// the resident copy, its installed logical source, stamps and policy charge.
// A reader supplies the mark and source observed before checking SQL.
func (s *SQLiteStore) dropResidentWorkspace(workspace string, expected ...workspaceRemovalProbe) bool {
	return s.dropResidentWorkspaceSelecting(workspace, "", expected...)
}

func (s *SQLiteStore) dropResidentWorkspaceSelecting(workspace, replacement string, expected ...workspaceRemovalProbe) bool {
	r := s.metadataResidency
	s.mu.Lock()
	r.mu.Lock()
	if mark, _ := r.unpublished.Load(workspace); len(expected) != 0 && (mark != expected[0].mark || r.logical[workspace] != expected[0].source) {
		r.mu.Unlock()
		s.mu.Unlock()
		return false
	}
	delete(s.workspaces, workspace)
	if s.lastWorkspaceKey == workspace {
		if _, ok := s.workspaces[replacement]; !ok {
			replacement = firstWorkspaceKey(s.workspaces)
		}
		s.lastWorkspaceKey = replacement
	}
	s.forgetCopyRevisionLocked(workspace)
	source := r.logical[workspace]
	delete(r.logical, workspace)
	r.forgetWorkspaceMemos(workspace, source != nil)
	delete(r.stamps, workspace)
	delete(r.applied, workspace)
	r.policyBytes -= r.policy[workspace]
	delete(r.policy, workspace)
	displaced := retireCatalogPublications(r, map[string]*metadataLogicalSource{workspace: source}, nil)
	r.mu.Unlock()
	s.mu.Unlock()
	for _, removed := range displaced {
		removed.Release()
	}
	r.forgetColdImage(workspace)
	if source != nil {
		source.Release()
	}
	s.retireWorkspaceCaches(workspace)
	return true
}

type cachePublishHookKey struct{}

func beforeCachePublish(ctx context.Context) {
	if hook, ok := ctx.Value(cachePublishHookKey{}).(func()); ok {
		hook()
	}
}

func (s *SQLiteStore) retireWorkspaceCaches(workspace string) {
	s.forgetChatSnapshotFlag(workspace)
	s.issueGroupCounts.drop(workspace)
	if r := s.metadataResidency; r != nil {
		r.residentBuilds.clearVerdict(residentImageBudgetKey{workspace: workspace})
		r.residentBuilds.clearVerdict(residentImageBudgetKey{workspace: workspace, bootstrap: true})
		r.residentBuilds.clearVerdict(residentImageBudgetKey{workspace: workspace, bootstrap: true, stripped: true})
	}
}

// setLastWorkspaceKey records the workspace the legacy writer last wrote, as
// the legacy store does after a workspace update.
func (s *SQLiteStore) setLastWorkspaceKey(workspace string) {
	s.mu.Lock()
	if _, ok := s.workspaces[workspace]; ok {
		s.lastWorkspaceKey = workspace
	}
	s.mu.Unlock()
}
