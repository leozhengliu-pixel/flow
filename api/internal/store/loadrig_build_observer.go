//go:build loadtest

package store

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Each slot id names one uninterrupted population of owners and waiters.
// Workspace keys never enter the ring or the exported trace.
type LoadRigBuildSpan struct {
	Slot  uint64 `json:"slot"`
	ID    uint64 `json:"id"`
	Role  string `json:"role"`
	Phase string `json:"phase"`
	Kind  string `json:"kind"`
	Start int64  `json:"start"`
	End   int64  `json:"end"`

	// PoolWaitStarts counts all new waits on the selected pool. Only
	// PoolMeasured distinguishes a zero upper bound from missing evidence.
	PoolMeasured   bool  `json:"poolMeasured,omitempty"`
	PoolWaitMaxNs  int64 `json:"poolWaitMaxNs,omitempty"`
	PoolWaitStarts int64 `json:"poolWaitStarts,omitempty"`
}

type LoadRigBuildTrace struct {
	PID      int                `json:"pid"`
	From     int64              `json:"from"`
	Until    int64              `json:"until"`
	Lost     int                `json:"lost"`
	Overflow int                `json:"overflow"`
	Spans    []LoadRigBuildSpan `json:"spans"`
}

type buildSlotKey struct {
	builds    *residentImageBuilds
	workspace string
}

type buildSlot struct {
	id   uint64
	refs int
}

const (
	buildRingSize  = 16384
	buildLiveLimit = 512
)

// A snapshot of an active phase never exports a partial measurement.
// Each transition drops the sample, even if the same phase starts again.
type liveBuildSpan struct {
	LoadRigBuildSpan
	pool *buildPoolSample
}

type buildPoolSample struct {
	maxNs, starts   int64
	valid, repeated bool
}

type buildRecorder struct {
	mu       sync.Mutex
	origin   time.Time
	next     uint64
	slots    map[buildSlotKey]buildSlot
	active   map[uint64]liveBuildSpan
	ring     [buildRingSize]LoadRigBuildSpan
	written  int
	overflow int
}

type buildTicket struct {
	recorder *buildRecorder
	id       uint64
}

type buildTicketKey struct{}
type discussionBuildKey struct{}

var rigBuilds atomic.Pointer[buildRecorder]

func newBuildRecorder() *buildRecorder {
	return &buildRecorder{
		origin: time.Now(),
		slots:  make(map[buildSlotKey]buildSlot),
		active: make(map[uint64]liveBuildSpan),
	}
}

// EnableLoadRigBuilds is owned by the loopback metrics listener.
func EnableLoadRigBuilds() func() {
	r := newBuildRecorder()
	rigBuilds.Store(r)
	return func() { rigBuilds.CompareAndSwap(r, nil) }
}

func LoadRigBuildSnapshot() LoadRigBuildTrace {
	if r := rigBuilds.Load(); r != nil {
		return r.snapshot()
	}
	return LoadRigBuildTrace{}
}

func (r *buildRecorder) now() int64 {
	return r.origin.UnixNano() + int64(time.Since(r.origin))
}

func (r *buildRecorder) snapshot() LoadRigBuildTrace {
	out := LoadRigBuildTrace{PID: os.Getpid(), From: r.origin.UnixNano(), Spans: make([]LoadRigBuildSpan, 0, buildRingSize+buildLiveLimit)}
	r.mu.Lock()
	defer r.mu.Unlock()
	out.Until = r.now()
	out.Overflow = r.overflow
	out.Lost = max(0, r.written-buildRingSize)
	for i := out.Lost; i < r.written; i++ {
		out.Spans = append(out.Spans, r.ring[i%buildRingSize])
	}
	for _, span := range r.active {
		span.End = out.Until
		out.Spans = append(out.Spans, span.LoadRigBuildSpan)
	}
	return out
}

func (r *buildRecorder) enter(key buildSlotKey, role string) buildTicket {
	if r == nil {
		return buildTicket{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.active) >= buildLiveLimit {
		r.overflow++
		return buildTicket{}
	}
	r.next++
	slot := r.slots[key]
	if slot.refs == 0 {
		slot.id = r.next
	}
	slot.refs++
	r.slots[key] = slot
	span := LoadRigBuildSpan{Slot: slot.id, ID: r.next, Role: role, Kind: "waiting", Start: r.now()}
	r.active[r.next] = liveBuildSpan{LoadRigBuildSpan: span}
	return buildTicket{r, r.next}
}

func (r *buildRecorder) append(live liveBuildSpan) {
	span := live.LoadRigBuildSpan
	if p := live.pool; p != nil && p.valid && !p.repeated {
		span.PoolMeasured, span.PoolWaitMaxNs, span.PoolWaitStarts = true, p.maxNs, p.starts
	}
	r.ring[r.written%buildRingSize] = span
	r.written++
}

func (t buildTicket) phase(phase string) {
	r := t.recorder
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	span, ok := r.active[t.id]
	if !ok || span.Phase == phase {
		return
	}
	span.End = r.now()
	span.Kind = "hold"
	if span.Phase == "" {
		span.Kind = "wait"
	}
	r.append(span)
	span.pool = nil
	span.Start, span.End, span.Kind, span.Phase = span.End, 0, "active", phase
	r.active[t.id] = span
}

func (t buildTicket) finish(key buildSlotKey, kind string) {
	r := t.recorder
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	span := r.active[t.id]
	span.End, span.Kind = r.now(), kind
	if kind == "busy" {
		span.Start = span.End
	}
	r.append(span)
	delete(r.active, t.id)
	slot := r.slots[key]
	slot.refs--
	if slot.refs == 0 {
		delete(r.slots, key)
	} else {
		r.slots[key] = slot
	}
}

func (t buildTicket) acquired(ctx context.Context, key buildSlotKey, unlock func()) (context.Context, func()) {
	if t.recorder == nil {
		return ctx, unlock
	}
	t.phase("setup")
	if trace := workspaceReloadTrace(ctx); trace != nil {
		trace.BuildID = t.id
	}
	return context.WithValue(ctx, buildTicketKey{}, t), func() {
		// Record before handing the token to the next owner. The small
		// scheduling gap at handoff must not be charged to either owner.
		t.finish(key, "hold")
		unlock()
	}
}

func (b *residentImageBuilds) acquireReload(ctx context.Context, workspace, role string) (context.Context, func(), error) {
	key := buildSlotKey{b, workspace}
	t := rigBuilds.Load().enter(key, role)
	ctx, unlock, err := b.lockReload(ctx, workspace)
	if err != nil {
		t.finish(key, "canceled")
		return ctx, nil, err
	}
	ctx, unlock = t.acquired(ctx, key, unlock)
	return ctx, unlock, nil
}

func (b *residentImageBuilds) tryReload(ctx context.Context, workspace, role string) (context.Context, func(), bool) {
	key := buildSlotKey{b, workspace}
	t := rigBuilds.Load().enter(key, role)
	unlock, ok := b.tryLock(workspace)
	if !ok {
		t.finish(key, "busy")
		return ctx, nil, false
	}
	ctx, unlock = t.acquired(ctx, key, unlock)
	return ctx, unlock, true
}

func (t buildTicket) startPoolSample() *buildPoolSample {
	r := t.recorder
	r.mu.Lock()
	defer r.mu.Unlock()
	span := r.active[t.id]
	if span.Phase != "delta.begin" {
		return nil
	}
	if span.pool != nil {
		span.pool.repeated = true
		return nil
	}
	span.pool = &buildPoolSample{}
	r.active[t.id] = span
	return span.pool
}

// database/sql increments WaitCount before waiting and adds WaitDuration
// before returning the connection or cancellation. The two snapshots bracket
// all attempts inside DB.BeginTx. Other callers can inflate both deltas.
func buildPoolBound(before, after sql.DBStats, elapsed time.Duration) (maxNs, starts int64, valid bool) {
	if before.WaitCount < 0 || before.WaitDuration < 0 || elapsed < 0 ||
		after.WaitCount < before.WaitCount || after.WaitDuration < before.WaitDuration {
		return 0, 0, false
	}
	starts = after.WaitCount - before.WaitCount
	if starts == 0 {
		return 0, 0, true
	}
	return int64(min(elapsed, after.WaitDuration-before.WaitDuration)), starts, true
}

func beginBuildPoolTx(ctx context.Context, pool *sql.DB, options *sql.TxOptions) (*sql.Tx, error) {
	r := rigBuilds.Load()
	if r == nil {
		return pool.BeginTx(ctx, options)
	}
	t, _ := ctx.Value(buildTicketKey{}).(buildTicket)
	if t.recorder != r {
		return pool.BeginTx(ctx, options)
	}
	sample := t.startPoolSample()
	if sample == nil {
		return pool.BeginTx(ctx, options)
	}
	before := pool.Stats()
	start := time.Now()
	tx, err := pool.BeginTx(ctx, options)
	elapsed := time.Since(start)
	after := pool.Stats()

	// If the phase ended while BeginTx was running, its copy in the
	// ring is already unmeasured. The new phase owns a different sample.
	r.mu.Lock()
	sample.maxNs, sample.starts, sample.valid = buildPoolBound(before, after, elapsed)
	r.mu.Unlock()
	return tx, err
}

func markBuildPhase(ctx context.Context, phase string) {
	if rigBuilds.Load() != nil {
		if t, ok := ctx.Value(buildTicketKey{}).(buildTicket); ok {
			t.phase(phase)
		}
	}
}

func withDiscussionBuild(ctx context.Context) context.Context {
	if rigBuilds.Load() == nil {
		return ctx
	}
	return context.WithValue(ctx, discussionBuildKey{}, true)
}

func reloadBuildRole(ctx context.Context, role string) string {
	if ctx.Value(discussionBuildKey{}) == true {
		return "comment"
	}
	return role
}
