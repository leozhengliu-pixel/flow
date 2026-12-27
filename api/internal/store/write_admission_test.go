package store

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/telemetry"
)

func interactiveWriteContext(t *testing.T, deadline time.Duration) (context.Context, *WriteAdmission) {
	t.Helper()
	return WithInteractiveWrite(t.Context(), time.Now().Add(deadline))
}

// budgetHoldContext admits a test's stand-in for concurrent work as a write,
// which may hold the whole budget (reads cannot use the write reserve).
func budgetHoldContext(t *testing.T) context.Context {
	t.Helper()
	return WithWriteReserveForTesting(t.Context())
}

// lockedWriteContext is a person's write that holds the write lock: its
// metadata work may use the write reserve.
func lockedWriteContext(t *testing.T, deadline time.Duration) (context.Context, *WriteAdmission) {
	t.Helper()
	ctx, admission := interactiveWriteContext(t, deadline)
	admission.locked.Store(true)
	return ctx, admission
}

// Reads that hold all the room they may take never refuse a write whose work
// fits the write reserve, with or without waiting.
func TestMetadataWorkReadsCannotExhaustWriteReserve(t *testing.T) {
	const limit = 256 << 20
	repo := &SQLiteStore{metadataResidency: &metadataResidency{work: newMetadataWorkBudget(limit)}}
	reserve := repo.metadataResidency.work.reserve()
	if reserve <= 0 || reserve > limit/4 {
		t.Fatalf("write reserve = %d of %d", reserve, limit)
	}
	_, releaseReads, err := repo.tryAdmitAdditionalMetadataWork(t.Context(), limit-reserve)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseReads()
	readCtx, _ := withMetadataWorkDemand(t.Context())
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(readCtx, 1); !MetadataWorkContended(err) {
		t.Fatalf("a read past the read share = %v, want a contention refusal", err)
	}
	// Writes still queued for their lock (their authorization) share the
	// reserve, less what a writer refused under its lock has claimed.
	queuedCtx, _ := interactiveWriteContext(t, time.Minute)
	_, releaseQueued, err := repo.tryAdmitAdditionalMetadataWork(queuedCtx, reserve/2)
	if err != nil {
		t.Fatalf("a queued write's small admission was refused: %v", err)
	}
	budget := repo.metadataResidency.work
	budget.mu.Lock()
	unclaim := budget.claimWriteNeed(reserve)
	budget.mu.Unlock()
	queuedAttempt, _ := withMetadataWorkDemand(queuedCtx)
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(queuedAttempt, 1); !MetadataWorkContended(err) {
		t.Fatalf("queued writes took room a waiting lock holder claimed: %v", err)
	}
	pageCtx := context.WithValue(t.Context(), metadataPageWorkKey{}, true)
	_, releasePage, err := repo.tryAdmitAdditionalMetadataWork(pageCtx, reserve/4)
	if err != nil {
		t.Fatalf("page policy was refused despite its reserved share: %v", err)
	}
	defer releasePage()
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(queuedAttempt, 1); !MetadataWorkContended(err) {
		t.Fatalf("queued writes took the page share: %v", err)
	}
	budget.mu.Lock()
	unclaim()
	budget.mu.Unlock()
	_, releaseSecond, err := repo.tryAdmitAdditionalMetadataWork(queuedCtx, reserve/4)
	if err != nil {
		t.Fatalf("a second queued write within the reserve was refused: %v", err)
	}
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(queuedAttempt, 1); !MetadataWorkContended(err) {
		t.Fatalf("queued writes took more than their share: %v", err)
	}
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(pageCtx, 1); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("a late page exceeded the limit: %v", err)
	}
	releasePage()
	releaseSecond()
	releaseQueued()
	// The write holding the lock, and the sign-in check, use the reserve.
	writeCtx, admission := lockedWriteContext(t, time.Minute)
	_, releaseWrite, err := repo.tryAdmitAdditionalMetadataWork(writeCtx, reserve/2)
	if err != nil {
		t.Fatalf("a write that fits the reserve was refused while reads held their share: %v", err)
	}
	releaseWrite()
	_, releaseCheck, err := repo.tryAdmitAdditionalMetadataWork(withCriticalAdmission(t.Context()), 2<<20)
	if err != nil {
		t.Fatalf("the sign-in check was refused while reads held their share: %v", err)
	}
	releaseCheck()
	started := time.Now()
	_, releaseWrite, err = repo.metadataResidency.work.acquire(writeCtx, reserve)
	if err != nil || time.Since(started) > time.Second {
		t.Fatalf("a waiting write admission = %v after %s, want admitted at once", err, time.Since(started))
	}
	releaseWrite()
	if stage, cause := admission.Refusal(); stage != "" || cause != "" {
		t.Fatalf("an admitted write recorded a refusal %s/%s", stage, cause)
	}
}

// A write the budget refused under its lock waits to run again ahead of
// reads: while it waits, reads are kept out of up to another reserve's worth
// of room, and it may run again as soon as earlier reads end. A write still
// queued for its lock claims nothing from reads.
func TestMetadataWorkWaitingWriteGoesAheadOfReads(t *testing.T) {
	const limit = 256 << 20
	repo := &SQLiteStore{metadataResidency: &metadataResidency{work: newMetadataWorkBudget(limit)}}
	budget := repo.metadataResidency.work
	reserve := budget.reserve()
	_, releaseReads, err := repo.tryAdmitAdditionalMetadataWork(t.Context(), limit-reserve)
	if err != nil {
		t.Fatal(err)
	}
	// A write queued for its lock (waiting in acquire) claims no room.
	queuedCtx, cancelQueued := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelQueued()
	queued, _ := WithInteractiveWrite(queuedCtx, time.Now().Add(time.Minute))
	if _, release, err := budget.acquire(queued, reserve+10<<20); err == nil {
		release()
		t.Fatal("a write larger than the free room was admitted")
	}
	budget.mu.Lock()
	claimed := budget.writeNeed
	budget.mu.Unlock()
	if claimed != 0 {
		t.Fatalf("a write waiting in acquire claimed %d bytes from reads", claimed)
	}
	// An attempt refused under its lock.
	writeCtx, admission := interactiveWriteContext(t, time.Minute)
	attemptCtx, demand := withMetadataWorkDemand(writeCtx)
	need := reserve + 10<<20
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(attemptCtx, need); !MetadataWorkContended(err) {
		t.Fatalf("an attempt larger than the free room = %v, want contention", err)
	}
	ready := make(chan bool, 1)
	go func() { ready <- repo.awaitMetadataWork(writeCtx, demand, time.Now().Add(5*time.Second)) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		budget.mu.Lock()
		claimed := budget.writeNeed
		budget.mu.Unlock()
		if claimed == need {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the waiting write did not claim its room")
		}
		time.Sleep(time.Millisecond)
	}
	releaseReads()
	if !<-ready {
		t.Fatal("the waiting write could not run again when the reads ended")
	}
	if waited, waits := admission.WorkWait(); waits != 1 || waited <= 0 {
		t.Fatalf("the write's work wait = %s over %d waits", waited, waits)
	}
	// While a claim is held, reads keep at most another reserve away.
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.writeNeed != 0 || budget.used != 0 {
		t.Fatalf("after the wait: claimed %d, used %d", budget.writeNeed, budget.used)
	}
	budget.writeNeed = limit
	if budget.readRoom() != limit-2*reserve {
		t.Fatal("claims kept more than a reserve's worth from reads")
	}
	budget.writeNeed = 0
}

// A write whose room stays held waits only until its admission deadline and
// is refused as contention with the stage and cause recorded.
func TestMetadataWorkWriteWaitEndsAtAdmissionDeadline(t *testing.T) {
	const limit = 256 << 20
	repo := &SQLiteStore{metadataResidency: &metadataResidency{work: newMetadataWorkBudget(limit)}}
	restore := SetMetadataWorkRetryWaitForTesting(time.Minute)
	defer restore()
	release, err := repo.HoldMetadataWorkForTesting(limit)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	writeCtx, admission := interactiveWriteContext(t, 100*time.Millisecond)
	started := time.Now()
	_, _, err = repo.metadataResidency.work.acquire(writeCtx, 1<<20)
	if !MetadataWorkContended(err) || time.Since(started) > 5*time.Second {
		t.Fatalf("a write against a held budget = %v after %s, want a contention refusal at its deadline", err, time.Since(started))
	}
	if stage, cause := admission.Refusal(); stage != telemetry.WriteWorkWait.String() || cause != "work_budget" {
		t.Fatalf("refusal = %s/%s", stage, cause)
	}
	// The retry wait of an attempt refused under the write lock ends there too.
	attemptCtx, demand := withMetadataWorkDemand(writeCtx)
	if _, _, err := repo.tryAdmitAdditionalMetadataWork(attemptCtx, 1<<20); !MetadataWorkContended(err) {
		t.Fatalf("an admission under the lock = %v, want contention", err)
	}
	if repo.awaitMetadataWork(writeCtx, demand, time.Now().Add(time.Minute)) {
		t.Fatal("the retry wait outlasted the write's admission deadline")
	}
	repo.metadataResidency.work.mu.Lock()
	defer repo.metadataResidency.work.mu.Unlock()
	if repo.metadataResidency.work.writeNeed != 0 {
		t.Fatalf("a refused write left %d bytes claimed", repo.metadataResidency.work.writeNeed)
	}
}

// A read larger than the read share still runs when the budget is idle.
func TestMetadataWorkOversizeReadRunsAlone(t *testing.T) {
	const limit = 256 << 20
	budget := newMetadataWorkBudget(limit)
	_, release, err := budget.acquire(t.Context(), limit-budget.reserve()/2)
	if err != nil {
		t.Fatalf("an oversize read on an idle budget = %v", err)
	}
	release()
}

func TestWriteLockServesInteractiveBeforeBackground(t *testing.T) {
	var lock coldWriteMutex
	lock.Lock()
	order := make(chan string, 2)
	background := WithColdWork(t.Context(), "test")
	go func() {
		if err := lock.LockContext(background); err != nil {
			t.Error(err)
			return
		}
		order <- "background"
		lock.Unlock()
	}()
	waitForWriteLockWaiters(t, &lock, 0, 1)
	interactive, _ := interactiveWriteContext(t, time.Minute)
	go func() {
		if err := lock.LockContext(interactive); err != nil {
			t.Error(err)
			return
		}
		order <- "interactive"
		lock.Unlock()
	}()
	waitForWriteLockWaiters(t, &lock, 1, 1)
	lock.Unlock()
	if first, second := <-order, <-order; first != "interactive" || second != "background" {
		t.Fatalf("served %s then %s, want the interactive write first", first, second)
	}
}

func TestWriteLockInteractiveWaitIsBounded(t *testing.T) {
	var lock coldWriteMutex
	lock.Lock()
	defer lock.Unlock()
	ctx, admission := interactiveWriteContext(t, 100*time.Millisecond)
	started := time.Now()
	if err := lock.LockContext(ctx); !errors.Is(err, ErrWriteLockBusy) {
		t.Fatalf("an interactive write behind a held lock = %v, want ErrWriteLockBusy", err)
	}
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("the refusal took %s", waited)
	}
	if stage, cause := admission.Refusal(); stage != telemetry.WriteLockWait.String() || cause != "write_lock_busy" {
		t.Fatalf("refusal = %s/%s", stage, cause)
	}
	if waited, waits := admission.LockWait(); waits != 1 || waited <= 0 {
		t.Fatalf("lock wait = %s over %d", waited, waits)
	}
	if front, back := lock.local.waitersForTesting(); front != 0 || back != 0 {
		t.Fatalf("a refused waiter stayed queued: %d/%d", front, back)
	}
	// An unclassified writer still waits until it gets the lock.
	done := make(chan struct{})
	go func() {
		lock.Lock()
		close(done)
		lock.Unlock()
	}()
	waitForWriteLockWaiters(t, &lock, 1, 0)
}

func TestWriteLockBackgroundWriterIsNotStarved(t *testing.T) {
	var lock coldWriteMutex
	lock.Lock()
	served := make(chan string, backgroundWriteBypassLimit+2)
	go func() {
		if err := lock.LockContext(WithColdWork(t.Context(), "test")); err != nil {
			t.Error(err)
			return
		}
		served <- "background"
		lock.Unlock()
	}()
	waitForWriteLockWaiters(t, &lock, 0, 1)
	for i := 0; i < backgroundWriteBypassLimit+1; i++ {
		go func() {
			ctx, _ := WithInteractiveWrite(context.Background(), time.Now().Add(time.Minute))
			if err := lock.LockContext(ctx); err != nil {
				t.Error(err)
				return
			}
			served <- "interactive"
			lock.Unlock()
		}()
	}
	waitForWriteLockWaiters(t, &lock, backgroundWriteBypassLimit+1, 1)
	lock.Unlock()
	position := -1
	for i := 0; i < backgroundWriteBypassLimit+2; i++ {
		if <-served == "background" {
			position = i
		}
	}
	if position != backgroundWriteBypassLimit {
		t.Fatalf("the background writer was served at %d, want after %d interactive writes", position, backgroundWriteBypassLimit)
	}
}

// A long background write holding the lock gives it back at its next
// checkpoint when a person's write waits, a bounded number of times.
func TestBackgroundWriteYieldsToWaitingInteractiveWrite(t *testing.T) {
	repo := &SQLiteStore{}
	ctx := withBackgroundWriteYield(WithColdWork(t.Context(), "test"))
	if err := repo.writeMu.LockContext(ctx); err != nil {
		t.Fatal(err)
	}
	noteBackgroundWriteLocked(ctx)
	state := ctx.Value(backgroundWriteYieldKey{}).(*backgroundWriteYield)
	state.lockedAt = time.Now().Add(-backgroundWriteYieldAfter())
	if err := repo.yieldToInteractiveWrites(ctx); err != nil {
		t.Fatalf("no one waits, yet the write yielded: %v", err)
	}
	interactive, _ := interactiveWriteContext(t, time.Minute)
	got := make(chan error, 1)
	go func() {
		err := repo.writeMu.LockContext(interactive)
		if err == nil {
			repo.writeMu.Unlock()
		}
		got <- err
	}()
	waitForWriteLockWaiters(t, &repo.writeMu, 1, 0)
	if err := repo.yieldToInteractiveWrites(ctx); !errors.Is(err, errBackgroundWriteYield) {
		t.Fatalf("checkpoint = %v, want a yield", err)
	}
	repo.writeMu.Unlock()
	if err := <-got; err != nil {
		t.Fatalf("the interactive write = %v", err)
	}
	// A short hold, or a write that has yielded its share, keeps the lock.
	noteBackgroundWriteLocked(ctx)
	state.yields = backgroundWriteYields
	state.lockedAt = time.Now().Add(-time.Hour)
	if err := repo.yieldToInteractiveWrites(ctx); err != nil {
		t.Fatalf("a write that yielded %d times yielded again", backgroundWriteYields)
	}
	if err := repo.yieldToInteractiveWrites(withBackgroundWriteYield(interactive)); err != nil {
		t.Fatal("an interactive write yielded")
	}
}

// waitersForTesting reports the front and background waiters.
func (q *writeLockQueue) waitersForTesting() (front, back int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.front), len(q.back)
}

func waitForWriteLockWaiters(t *testing.T, lock *coldWriteMutex, front, back int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		gotFront, gotBack := lock.local.waitersForTesting()
		if gotFront == front && gotBack == back {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("write lock waiters %d/%d, want %d/%d", gotFront, gotBack, front, back)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWriteLockConflictRetryAdmission(t *testing.T) {
	for _, scenario := range []string{"retry", "refresh", "saturated", "deadline"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				budget := InteractiveWriteAdmissionBudget()
				timeout := 3 * budget
				if scenario == "deadline" {
					timeout = budget + 2*time.Second
				}
				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				ctx, admission := WithInteractiveWrite(ctx, time.Time{})
				var lock coldWriteMutex
				acquire := func(ctx context.Context) error {
					if err := lock.LockContext(ctx); err != nil {
						return err
					}
					lock.Unlock()
					return nil
				}
				attempts := 0
				err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
					attempts++
					if attempts == 1 {
						time.Sleep(budget + time.Second)
						lock.Lock()
						if scenario == "retry" || scenario == "refresh" {
							time.AfterFunc(100*time.Millisecond, lock.Unlock)
						} else {
							t.Cleanup(lock.Unlock)
						}
						return ErrConcurrentWrite
					}
					return acquire(ctx)
				}, func(error) error {
					if scenario == "refresh" {
						return acquire(ctx)
					}
					return nil
				})
				waited, waits := admission.LockWait()
				stage, cause := admission.Refusal()
				t.Logf("attempts=%d waits=%d waited=%s refusal=%s", attempts, waits, waited, cause)
				if waits != 1 || attempts != 2 || admission.lockDeadline() != admission.Deadline() {
					t.Fatalf("unexpected retry count: %v", err)
				}
				switch scenario {
				case "saturated":
					if !errors.Is(err, ErrWriteLockBusy) || cause != "write_lock_busy" || stage != telemetry.WriteLockWait.String() || waited < budget/2 || waited > budget {
						t.Fatalf("expected bounded busy refusal, got %v", err)
					}
				case "deadline":
					if !errors.Is(err, context.DeadlineExceeded) || cause != "" {
						t.Fatalf("expected request deadline, got %v", err)
					}
				default:
					if err != nil || cause != "" {
						t.Fatalf("retry failed: %v", err)
					}
				}
			})
		})
	}
}

func TestSQLiteQueueBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &SQLiteStore{dialect: "sqlite", db: &sqlDatabase{}}
		ctx, admission := WithInteractiveWrite(t.Context(), time.Time{}, s)
		ctx, _, end := WithLegacyViewBusyRecorder(ctx)
		defer end()
		r := &metadataResidency{}
		lane := make(chan struct{}, 1)
		lane <- struct{}{}
		time.AfterFunc(2*time.Second, func() { <-lane })
		if err := r.waitLegacyViewLane(ctx, lane, "edit"); err != nil {
			t.Fatal(err)
		}
		defer func() { <-lane }()
		time.Sleep(time.Minute)
		q := &coldSlotQueue{slot: make(chan struct{}, 1)}
		q.limit.Store(1)
		q.timeout.Store(int64(time.Minute))
		if err := q.acquire(ctx); err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(time.Second, q.release)
		if err := q.acquire(ctx); err != nil {
			t.Fatal(err)
		}
		defer q.release()
		admission.noteWorkWait(time.Second)
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		started := time.Now()
		if err := s.writeMu.LockContext(ctx); !errors.Is(err, ErrWriteLockBusy) || time.Since(started) != InteractiveWriteAdmissionBudget()-4*time.Second {
			t.Fatalf("lock waited %v: %v", time.Since(started), err)
		}
		defer admission.beginLockRetry()()
		started = time.Now()
		if err := s.writeMu.LockContext(ctx); !errors.Is(err, ErrWriteLockBusy) || time.Since(started) != InteractiveWriteAdmissionBudget() {
			t.Fatalf("retry waited %v: %v", time.Since(started), err)
		}
	})
}

func TestSQLiteConflictWaitBudget(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		attemptWait, refreshWait time.Duration
		attempts, waits          int
		total                    time.Duration
		want                     error
	}{
		{"long work", time.Second, time.Second, 3, 5, 5 * time.Second, nil},
		{"retry", 4 * time.Second, time.Second, 3, 5, 12 * time.Second, ErrWriteLockBusy},
		{"refresh", 4 * time.Second, 3 * time.Second, 2, 4, 12 * time.Second, ErrWriteLockBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &SQLiteStore{dialect: "sqlite", db: &sqlDatabase{}}
				ctx, admission := WithInteractiveWrite(t.Context(), time.Time{}, s)
				wait := func(ctx context.Context, delay time.Duration) error {
					s.writeMu.Lock()
					timer := time.AfterFunc(delay, s.writeMu.Unlock)
					if err := s.writeMu.LockContext(ctx); err != nil {
						if timer.Stop() {
							s.writeMu.Unlock()
						}
						return err
					}
					s.writeMu.Unlock()
					return nil
				}
				attempts := 0
				err := mutationAttempts(ctx, 3, func(attempt context.Context) error {
					attempts++
					if attempts == 1 {
						// Work outside the queue may outlast the allowance.
						time.Sleep(time.Minute)
					}
					if err := wait(attempt, tc.attemptWait); err != nil {
						return err
					}
					if attempts < 3 {
						return ErrConcurrentWrite
					}
					return nil
				}, func(error) error {
					return wait(ctx, tc.refreshWait)
				})
				total, waits := admission.LockWait()
				if !errors.Is(err, tc.want) || attempts != tc.attempts || waits != int64(tc.waits) || total != tc.total {
					t.Fatalf("attempts=%d waits=%d total=%v err=%v", attempts, waits, total, err)
				}
			})
		})
	}
}
