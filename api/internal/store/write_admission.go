package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/telemetry"
)

// Writes share admission across the projection, COLD, work and lock queues.
// The work budget reserves room for writes. The lock serves interactive
// writes first, subject to the starvation limits below.

// ErrWriteLockBusy reports that an interactive write waited for the store's
// write lock until its admission deadline. Nothing was written; the request
// may be retried (503 + Retry-After).
var ErrWriteLockBusy = errors.New("the workspace is busy saving other changes; retry in a moment")

// WriteLockBusyRetryAfter is the retry delay answered with ErrWriteLockBusy.
const WriteLockBusyRetryAfter = 2 * time.Second

// InteractiveWriteAdmissionBudget limits waits across the admission queues.
func InteractiveWriteAdmissionBudget() time.Duration {
	if budget := interactiveWriteAdmissionBudget.Load(); budget > 0 {
		return time.Duration(budget)
	}
	return 12 * time.Second
}

// interactiveWriteAdmissionBudget replaces the budget in tests (zero: none).
var interactiveWriteAdmissionBudget atomic.Int64

// SetInteractiveWriteAdmissionBudgetForTesting replaces the admission budget
// until the returned restore runs.
func SetInteractiveWriteAdmissionBudgetForTesting(budget time.Duration) func() {
	if !testing.Testing() {
		return func() {}
	}
	previous := interactiveWriteAdmissionBudget.Swap(int64(budget))
	return func() { interactiveWriteAdmissionBudget.Store(previous) }
}

// Background writers yield to interactive ones but are never starved: one
// that has waited backgroundWriteStarvation, or was passed over
// backgroundWriteBypassLimit times in a row, is served next.
const (
	backgroundWriteStarvation  = 10 * time.Second
	backgroundWriteBypassLimit = 16
)

// WriteAdmission is one write request's record of its admission: the time
// it waited for room in the work budget and for the write lock, and, when it
// was refused, the stage and the cause. It is safe for concurrent use.
type WriteAdmission struct {
	sqliteWriters    atomic.Int32
	mayHaveCommitted *atomic.Bool
	deadline         time.Time
	transfer         atomic.Int64
	queueWait        atomic.Int64 // waits outside workWait and lockWait
	// locked: the write holds the store's write lock (coldWriteMutex sets
	// and clears it); its metadata work may then use the write reserve.
	locked                atomic.Bool
	workWait, lockWait    atomic.Int64
	workWaits, lockWaits  atomic.Int64
	mu                    sync.Mutex
	refusedStage, refused string
	retryLockDeadline     time.Time
}

type interactiveWriteKey struct{}

// WithInteractiveWrite gives a request write priority. Standalone SQLite
// spends its allowance only in queues. Other writes use the given deadline
// capped at one admission budget from now.
func WithInteractiveWrite(ctx context.Context, deadline time.Time, owner ...*SQLiteStore) (context.Context, *WriteAdmission) {
	if existing := WriteAdmissionFrom(ctx); existing != nil {
		return ctx, existing
	}
	limit := time.Now().Add(InteractiveWriteAdmissionBudget())
	if deadline.IsZero() || deadline.After(limit) {
		deadline = limit
	}
	sqlite := len(owner) > 0 && owner[0].databaseDriver() == "sqlite"
	if sqlite && (owner[0].db == nil || !owner[0].db.sqliteCoordinated.Load()) {
		deadline = time.Time{}
	}
	admission := &WriteAdmission{deadline: deadline, mayHaveCommitted: new(atomic.Bool)}
	return context.WithValue(ctx, interactiveWriteKey{}, admission), admission
}

// WriteAdmissionFrom returns the write admission record ctx carries.
func WriteAdmissionFrom(ctx context.Context) *WriteAdmission {
	if ctx == nil {
		return nil
	}
	admission, _ := ctx.Value(interactiveWriteKey{}).(*WriteAdmission)
	return admission
}

// InteractiveWrite reports whether ctx is a person's write request.
func InteractiveWrite(ctx context.Context) bool {
	return WriteAdmissionFrom(ctx) != nil
}

// writeLockHeld reports whether ctx's writer holds the store's write lock: a
// person's write that took it with LockContext, or a traced mutation between
// traceLocked and traceUnlocked.
func writeLockHeld(ctx context.Context) bool {
	if admission := WriteAdmissionFrom(ctx); admission != nil && admission.locked.Load() {
		return true
	}
	if trace := mutationTraceFrom(ctx); trace != nil && trace.holdsLock() {
		return true
	}
	return false
}

type toolWriteOutcomeKey struct{}

// WithToolWriteOutcome scopes commits and SQLite waits to one call.
// Nested tools share their caller's mark and queue allowance.
func WithToolWriteOutcome(ctx context.Context) context.Context {
	if ctx.Value(toolWriteOutcomeKey{}) != nil {
		return ctx
	}
	return WithAuxiliaryWrite(IndependentWriteWaits(ctx))
}

// WithAuxiliaryWrite keeps the admission but gives independent work a
// private commit mark, even inside a batch item.
func WithAuxiliaryWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolWriteOutcomeKey{}, new(atomic.Bool))
}

type batchItemOutcome struct {
	item           atomic.Bool
	batch, request *atomic.Bool
}

// WithBatchItemWriteOutcome gives one target its own result while keeping
// the batch's admission, including the remaining SQLite queue allowance.
func WithBatchItemWriteOutcome(ctx context.Context) context.Context {
	outcome := &batchItemOutcome{batch: writeCommitMark(ctx)}
	if admission := WriteAdmissionFrom(ctx); admission != nil {
		outcome.request = admission.mayHaveCommitted
	}
	return context.WithValue(ctx, toolWriteOutcomeKey{}, outcome)
}

func writeCommitMarks(ctx context.Context) (current, batch, request *atomic.Bool) {
	if ctx == nil {
		return nil, nil, nil
	}
	switch mark := ctx.Value(toolWriteOutcomeKey{}).(type) {
	case *batchItemOutcome:
		return &mark.item, mark.batch, mark.request
	case *atomic.Bool:
		return mark, nil, nil
	}
	if admission := WriteAdmissionFrom(ctx); admission != nil {
		return admission.mayHaveCommitted, nil, nil
	}
	return nil, nil, nil
}

// Publish to the enclosing scopes at commit time, including writes that
// finish after the item returns. Reads consult only their own mark.
func noteWriteCommit(ctx context.Context) {
	current, batch, request := writeCommitMarks(ctx)
	if request != nil {
		request.Store(true)
	}
	if batch != nil {
		batch.Store(true)
	}
	if current != nil {
		current.Store(true)
	}
}

func writeCommitMark(ctx context.Context) *atomic.Bool {
	current, _, _ := writeCommitMarks(ctx)
	return current
}

// WriteMayHaveCommitted reports whether a step of this batch item, tool call or REST
// request reached COMMIT without a confirmed rollback.
func WriteMayHaveCommitted(ctx context.Context) bool {
	mark := writeCommitMark(ctx)
	return mark != nil && mark.Load()
}

// QueueWaitOnly reports whether time outside admission queues is free.
func (a *WriteAdmission) QueueWaitOnly() bool { return a != nil && a.deadline.IsZero() }

// NoteQueueWait charges a queue without a dedicated wait counter.
func (a *WriteAdmission) NoteQueueWait(start time.Time) { a.queueWait.Add(int64(time.Since(start))) }

// Deadline bounds the next wait by the remaining request allowance.
func (a *WriteAdmission) Deadline() time.Time {
	if a == nil {
		return time.Time{}
	}
	if a.QueueWaitOnly() {
		used := a.workWait.Load() + a.lockWait.Load() + a.queueWait.Load()
		return time.Now().Add(InteractiveWriteAdmissionBudget() - time.Duration(used))
	}
	return a.deadline.Add(time.Duration(a.transfer.Load()))
}

// ExcludeTransfer preserves the transfer allowance on wall-clock deadlines.
func (a *WriteAdmission) ExcludeTransfer(d time.Duration) { a.transfer.Add(int64(d)) }

// IndependentWriteWaits renews the wait budget and retains the caller's commit mark.
func IndependentWriteWaits(ctx context.Context) context.Context {
	if WriteAdmissionFrom(ctx).QueueWaitOnly() {
		return context.WithValue(ctx, interactiveWriteKey{}, &WriteAdmission{mayHaveCommitted: writeCommitMark(ctx)})
	}
	return ctx
}

// Conflict refreshes can take the lock through the original request
// context. Share one lock window with the rerun, leaving the request's
// other admission limits and wait accounting intact.
func (a *WriteAdmission) beginLockRetry() func() {
	a.mu.Lock()
	previous := a.retryLockDeadline
	a.retryLockDeadline = time.Now().Add(InteractiveWriteAdmissionBudget())
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.retryLockDeadline = previous
		a.mu.Unlock()
	}
}

func (a *WriteAdmission) lockDeadline() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.retryLockDeadline.IsZero() {
		return a.retryLockDeadline
	}
	return a.Deadline()
}

// WorkWait is the total time the write waited for room in the work budget,
// and how many waits that was.
func (a *WriteAdmission) WorkWait() (time.Duration, int64) {
	if a == nil {
		return 0, 0
	}
	return time.Duration(a.workWait.Load()), a.workWaits.Load()
}

// LockWait is the total time the write waited for the write lock, and how
// many waits that was.
func (a *WriteAdmission) LockWait() (time.Duration, int64) {
	if a == nil {
		return 0, 0
	}
	return time.Duration(a.lockWait.Load()), a.lockWaits.Load()
}

// Refusal is the stage and cause of the write's refusal, if it was refused.
func (a *WriteAdmission) Refusal() (stage, cause string) {
	if a == nil {
		return "", ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refusedStage, a.refused
}

// Refuse records a refusal of the write: the admission stage it was in (a
// telemetry stage) and the cause. The latest refusal is the one a 503
// reports; an earlier one the write recovered from (an attempt it ran again)
// is replaced.
func (a *WriteAdmission) Refuse(stage telemetry.Stage, cause string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refusedStage, a.refused = stage.String(), cause
}

func (a *WriteAdmission) noteWorkWait(waited time.Duration) {
	if a != nil && waited > 0 {
		a.workWait.Add(int64(waited))
		a.workWaits.Add(1)
	}
}

func (a *WriteAdmission) noteLockWait(waited time.Duration) {
	if a != nil {
		a.lockWait.Add(int64(waited))
		a.lockWaits.Add(1)
	}
}

// writeLockClass orders waiters for the write lock.
type writeLockClass uint8

const (
	// writeLockNormal: an unclassified writer; served in arrival order with
	// interactive writers and waits until it gets the lock.
	writeLockNormal writeLockClass = iota
	// writeLockInteractive: a person's write; served in arrival order ahead
	// of background writers, waits until its admission deadline.
	writeLockInteractive
	// writeLockBackground: a background job's write (WithColdWork); served
	// after interactive and unclassified writers, within the starvation bound.
	writeLockBackground
)

func (c writeLockClass) String() string {
	switch c {
	case writeLockInteractive:
		return "interactive"
	case writeLockBackground:
		return "background"
	}
	return "normal"
}

func writeLockClassFrom(ctx context.Context) writeLockClass {
	if InteractiveWrite(ctx) {
		return writeLockInteractive
	}
	if ctx != nil {
		if _, background := ctx.Value(coldWorkKey{}).(string); background {
			return writeLockBackground
		}
	}
	return writeLockNormal
}

// writeLockQueue is a mutual exclusion lock whose waiters are served by
// class: interactive and unclassified writers first, in arrival order, then
// background writers, except that a background writer that waited
// backgroundWriteStarvation or was passed over backgroundWriteBypassLimit
// times is served next. A waiter can give up (its context ends or its
// deadline passes) without taking the lock. The zero value is unlocked.
//
// Peer installs may bypass waiting writers once per version, with a writer served between jumps.
type writeLockQueue struct {
	mu          sync.Mutex
	held        bool
	front, back []*writeLockWaiter
	install     []*writeLockWaiter
	// bypassed counts grants to front waiters while a background one waited.
	bypassed int
	// jumped: the latest grant was an install served ahead of waiting
	// writers; lastJump is the version it installed.
	jumped   bool
	lastJump any
}

type writeLockWaiter struct {
	ready   chan struct{}
	granted bool
	since   time.Time
	// installKey is the version an install waiter installs (nil: a writer).
	installKey any
}

func (q *writeLockQueue) tryLock() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held {
		return false
	}
	q.held = true
	return true
}

// lock waits for the lock. done and expired end the wait early (nil: never);
// expired's end is reported as ErrWriteLockBusy. A non-nil installKey makes
// the waiter a reload install of that version (see writeLockQueue).
func (q *writeLockQueue) lock(done <-chan struct{}, doneErr func() error, expired <-chan time.Time, class writeLockClass, installKey any) error {
	q.mu.Lock()
	if !q.held {
		q.held = true
		q.mu.Unlock()
		return nil
	}
	waiter := &writeLockWaiter{ready: make(chan struct{}), since: time.Now()}
	switch {
	case installKey != nil && !q.installAlreadyPrioritized(installKey):
		waiter.installKey = installKey
		q.install = append(q.install, waiter)
	case class == writeLockBackground:
		q.back = append(q.back, waiter)
	default:
		q.front = append(q.front, waiter)
	}
	q.mu.Unlock()
	var err error
	select {
	case <-waiter.ready:
		return nil
	case <-done:
		err = doneErr()
	case <-expired:
		err = ErrWriteLockBusy
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if waiter.granted {
		// Handed the lock while giving up: keep it; the caller unlocks.
		return nil
	}
	q.front = removeWriteLockWaiter(q.front, waiter)
	q.back = removeWriteLockWaiter(q.back, waiter)
	q.install = removeWriteLockWaiter(q.install, waiter)
	return err
}

// Called with q.mu held. Two peer listeners can prepare the same version
// before either has received the lock. Only the first may bypass writers.
func (q *writeLockQueue) installAlreadyPrioritized(key any) bool {
	if q.lastJump == key {
		return true
	}
	for _, pending := range q.install {
		if pending.installKey == key {
			return true
		}
	}
	return false
}

func removeWriteLockWaiter(waiters []*writeLockWaiter, waiter *writeLockWaiter) []*writeLockWaiter {
	for i, candidate := range waiters {
		if candidate == waiter {
			return append(waiters[:i], waiters[i+1:]...)
		}
	}
	return waiters
}

func (q *writeLockQueue) unlock() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.held {
		panic("store: unlock of an unlocked write lock")
	}
	var next *writeLockWaiter
	writers := len(q.front)+len(q.back) > 0
	switch {
	case len(q.install) > 0 && (!q.jumped || !writers):
		// An install goes first, but never twice in a row past waiting writers.
		next, q.install = q.install[0], q.install[1:]
		q.lastJump, q.jumped = next.installKey, writers
	case len(q.back) > 0 && (len(q.front) == 0 || q.bypassed >= backgroundWriteBypassLimit || time.Since(q.back[0].since) >= backgroundWriteStarvation):
		next, q.back, q.bypassed, q.jumped = q.back[0], q.back[1:], 0, false
	case len(q.front) > 0:
		next, q.front, q.jumped = q.front[0], q.front[1:], false
		if len(q.back) > 0 {
			q.bypassed++
		}
	}
	if next == nil {
		q.held, q.jumped = false, false
		return
	}
	// The lock passes to next without being released.
	next.granted = true
	close(next.ready)
}

// reloadInstallKey names the version a reload install brings in: the
// workspace and the SQL stamp of the prepared generation.
type reloadInstallKey struct {
	workspace string
	stamp     copyStamp
}

// frontWaiting reports whether an interactive or unclassified writer, or a
// reload install (which those writers then wait for), waits for the lock.
func (q *writeLockQueue) frontWaiting() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.front) > 0 || len(q.install) > 0
}

// errBackgroundWriteYield: a background writer gave the write lock back to
// waiting interactive writers before committing anything; it runs again.
var errBackgroundWriteYield = errors.New("background write yielded the write lock to interactive writers")

// backgroundWriteYields bounds how often one background write yields.
const backgroundWriteYields = 3

// backgroundWriteYieldAfterNanos replaces the hold in tests (zero: none).
var backgroundWriteYieldAfterNanos atomic.Int64

// backgroundWriteYieldAfter is how long a background writer may hold the
// write lock while interactive writers wait before it yields at its next
// checkpoint. Most scheduled runs finish within it, so a yield rarely throws
// work away.
func backgroundWriteYieldAfter() time.Duration {
	if after := backgroundWriteYieldAfterNanos.Load(); after > 0 {
		return time.Duration(after)
	}
	return 2500 * time.Millisecond
}

type backgroundWriteYieldKey struct{}

type backgroundWriteYield struct {
	mu       sync.Mutex
	lockedAt time.Time
	yields   int
}

// withBackgroundWriteYield lets a background writer's attempts yield the
// write lock at their checkpoints (yieldToInteractiveWrites). Other writers
// never yield.
func withBackgroundWriteYield(ctx context.Context) context.Context {
	if writeLockClassFrom(ctx) != writeLockBackground {
		return ctx
	}
	return context.WithValue(ctx, backgroundWriteYieldKey{}, &backgroundWriteYield{})
}

// noteBackgroundWriteLocked starts the hold the yield checkpoints measure.
func noteBackgroundWriteLocked(ctx context.Context) {
	if state, ok := ctx.Value(backgroundWriteYieldKey{}).(*backgroundWriteYield); ok {
		state.mu.Lock()
		state.lockedAt = time.Now()
		state.mu.Unlock()
	}
}

// writeQueue is the lock queue s's writers wait in.
func (s *SQLiteStore) writeQueue() *writeLockQueue {
	if s.writeMu.shared != nil {
		return &s.writeMu.shared.local
	}
	return &s.writeMu.local
}

// yieldToInteractiveWrites is a background writer's checkpoint while it holds
// the write lock and has committed nothing: it returns
// errBackgroundWriteYield when the writer has held the lock for
// backgroundWriteYieldAfter while an interactive (or unclassified) writer
// waits, at most backgroundWriteYields times per write. The caller returns
// the error at once, so its transaction rolls back synchronously (a context
// cancelled mid-statement could leave the database holding its row locks).
func (s *SQLiteStore) yieldToInteractiveWrites(ctx context.Context) error {
	state, ok := ctx.Value(backgroundWriteYieldKey{}).(*backgroundWriteYield)
	if !ok {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.yields >= backgroundWriteYields || state.lockedAt.IsZero() ||
		time.Since(state.lockedAt) < backgroundWriteYieldAfter() || !s.writeQueue().frontWaiting() {
		return nil
	}
	state.yields++
	backgroundWriteYieldCount.Add(1)
	traceMark(ctx, "yield")
	return errBackgroundWriteYield
}

// backgroundWriteYieldCount counts background writes that yielded the lock.
var backgroundWriteYieldCount atomic.Int64

// BackgroundWriteYieldsForTesting reports how often background writes yielded.
func BackgroundWriteYieldsForTesting() int64 { return backgroundWriteYieldCount.Load() }

// HoldWriteLockForTesting takes the store's write lock as an unclassified
// writer until the returned release runs.
func (s *SQLiteStore) HoldWriteLockForTesting() func() {
	if !testing.Testing() {
		return func() {}
	}
	s.writeMu.Lock()
	return sync.OnceFunc(s.writeMu.Unlock)
}

// RunBackgroundWriteForTesting is a background writer that needs the write
// lock for hold in total, checking for waiting interactive writes every few
// milliseconds as a long background write's checkpoints do (with yieldAfter
// as backgroundWriteYieldAfter). It returns how often it yielded. locked is
// closed once it first holds the lock.
func (s *SQLiteStore) RunBackgroundWriteForTesting(ctx context.Context, hold, yieldAfter time.Duration, locked chan<- struct{}) (int, error) {
	if !testing.Testing() {
		return 0, ErrBoundedMetadataCoverage
	}
	previous := backgroundWriteYieldAfterNanos.Swap(int64(yieldAfter))
	defer backgroundWriteYieldAfterNanos.Store(previous)
	ctx = withBackgroundWriteYield(WithColdWork(ctx, "test-background-write"))
	state := ctx.Value(backgroundWriteYieldKey{}).(*backgroundWriteYield)
	once := sync.OnceFunc(func() { close(locked) })
	remaining := hold
	for {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return state.yields, err
		}
		once()
		noteBackgroundWriteLocked(ctx)
		started := time.Now()
		yielded := false
		for time.Since(started) < remaining && ctx.Err() == nil {
			if err := s.yieldToInteractiveWrites(ctx); err != nil {
				yielded = true
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		s.writeMu.Unlock()
		if !yielded {
			return state.yields, ctx.Err()
		}
		// As a yielding writer, it starts its work again.
	}
}
