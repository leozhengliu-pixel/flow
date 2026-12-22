package store

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type documentParkTest struct {
	*testing.T
	q documentSaveQueues
}

func (p *documentParkTest) enter(id string) *documentSaveAdmission {
	p.Helper()
	a, err := p.q.acquire(p.Context(), "ws", id, time.Second)
	if err != nil {
		p.Fatalf("admit %q: %v", id, err)
	}
	return a
}

type documentParkWaiter struct {
	id  string
	a   *documentSaveAdmission
	err error
}

// Wait synchronizes reads of the result and ensures this caller has reached
// the queue before the next caller starts, without advancing the fake clock.
func (p *documentParkTest) enqueue(ctx context.Context, id string) *documentParkWaiter {
	p.Helper()
	w := &documentParkWaiter{id: id}
	go func() {
		w.a, w.err = p.q.acquire(ctx, "ws", id, time.Second)
	}()
	p.blocked(w)
	return w
}

func (p *documentParkTest) blocked(waiters ...*documentParkWaiter) {
	p.Helper()
	synctest.Wait()
	for _, w := range waiters {
		if w.a != nil || w.err != nil {
			p.Fatalf("waiter %q returned early: %v", w.id, w.err)
		}
	}
}

func (p *documentParkTest) admitted(w *documentParkWaiter) *documentSaveAdmission {
	p.Helper()
	synctest.Wait()
	if w.a == nil || w.err != nil {
		p.Fatalf("waiter %q not admitted: %v", w.id, w.err)
	}
	return w.a
}

func (p *documentParkTest) drained() {
	p.Helper()
	synctest.Wait()
	if len(p.q.locks) != 0 || len(p.q.windows) != 0 {
		p.Fatalf("retained %d locks and %d windows", len(p.q.locks), len(p.q.windows))
	}
}

func TestDocumentSaveParkAliasOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &documentParkTest{T: t}
		first := p.enter("one")
		var alias, nextAlias, second, third *documentParkWaiter
		ok, err := first.duringRefresh(t.Context(), func() bool {
			// Both slots are free. An alias waiting outside the preparation
			// queue would let the two later editors take both of them.
			alias = p.enqueue(t.Context(), "")
			nextAlias = p.enqueue(t.Context(), "")
			second = p.enqueue(t.Context(), "two")
			third = p.enqueue(t.Context(), "three")
			return true
		})
		if !ok || err != nil {
			t.Fatalf("resume ahead of alias: refreshed=%t err=%v", ok, err)
		}
		p.blocked(alias, nextAlias, second, third)
		first.release()

		exclusive := p.admitted(alias)
		ok, err = exclusive.duringRefresh(t.Context(), func() bool {
			p.blocked(nextAlias, second, third)
			return false
		})
		if ok || err != nil {
			t.Fatalf("exclusive refresh: refreshed=%t err=%v", ok, err)
		}
		exclusive.release()
		next := p.admitted(nextAlias)
		p.blocked(second, third)
		next.release()
		p.admitted(second).release()
		p.admitted(third).release()
		p.drained()
	})
}

func TestDocumentSaveParkResumePriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &documentParkTest{T: t}
		first := p.enter("one")
		var third *documentSaveAdmission
		var same, fourth *documentParkWaiter
		ok, err := first.duringRefresh(t.Context(), func() bool {
			same = p.enqueue(t.Context(), "one")
			second := p.enter("two")
			third = p.enter("three")
			fourth = p.enqueue(t.Context(), "four")
			go func() {
				// Give the next slot to the resuming editor even though
				// "four" was already waiting when the refresh finished.
				synctest.Wait()
				second.release()
			}()
			return true
		})
		if !ok || err != nil {
			t.Fatalf("resume ahead of new editor: refreshed=%t err=%v", ok, err)
		}
		p.blocked(same, fourth)
		third.release()
		p.admitted(fourth).release()
		p.blocked(same)
		first.release()
		p.admitted(same).release()
		p.drained()
	})
}

func TestDocumentSaveParkCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &documentParkTest{T: t}
		first := p.enter("one")
		second := p.enter("two")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		check := func(active, paused int) {
			t.Helper()
			w := first.window
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.active != active || w.paused != paused {
				t.Fatalf("active/paused = %d/%d, want %d/%d", w.active, w.paused, active, paused)
			}
		}
		ok, err := first.duringRefresh(t.Context(), func() bool {
			third := p.enter("three")
			ok, err := second.duringRefresh(t.Context(), func() bool {
				var fourth *documentParkWaiter
				_, err := third.duringRefresh(ctx, func() bool {
					check(0, 3)
					fourth = p.enqueue(t.Context(), "four")
					cancel()
					return true
				})
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled resume: %v", err)
				}
				third.release()
				admitted := p.admitted(fourth)
				check(1, 2)
				admitted.release()
				return false
			})
			if ok || err != nil {
				t.Fatalf("second resume: refreshed=%t err=%v", ok, err)
			}
			check(1, 1)
			return true
		})
		if !ok || err != nil {
			t.Fatalf("first resume: refreshed=%t err=%v", ok, err)
		}
		check(2, 0)
		first.release()
		second.release()
		check(0, 0)
		p.drained()
	})
}

func TestDocumentSaveParkResumeFailure(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &documentParkTest{T: t}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				first := p.enter("one")
				first.remaining = 10 * time.Millisecond
				start := time.Now()
				var second, third *documentSaveAdmission
				_, err := first.duringRefresh(ctx, func() bool {
					second, third = p.enter("two"), p.enter("three")
					if want == context.Canceled {
						go func() {
							synctest.Wait()
							cancel()
						}()
					}
					return true
				})
				if !errors.Is(err, want) {
					t.Fatalf("resume: got %v, want %v", err, want)
				}
				if want == context.DeadlineExceeded && (ctx.Err() != nil || time.Since(start) != 10*time.Millisecond) {
					t.Fatalf("resume exceeded queue budget: elapsed=%v parent=%v", time.Since(start), ctx.Err())
				}
				first.release()
				// A failed resume must not return another editor's slot.
				retry := p.enqueue(t.Context(), "one")
				second.release()
				p.admitted(retry).release()
				third.release()
				p.drained()
			})
		})
	}
}

func TestDocumentSaveParkCancelAlias(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &documentParkTest{T: t}
		first := p.enter("one")
		_, err := first.duringRefresh(t.Context(), func() bool {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			alias := p.enqueue(ctx, "")
			second := p.enqueue(t.Context(), "two")
			cancel()
			synctest.Wait()
			if !errors.Is(alias.err, context.Canceled) {
				t.Fatalf("cancel alias: %v", alias.err)
			}
			// Removing the head must wake its successor before any release.
			p.admitted(second).release()
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		first.release()
		p.drained()
	})
}

func TestDocumentSaveParkPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &documentParkTest{T: t}
		first := p.enter("one")
		var alias *documentParkWaiter
		func() {
			defer func() {
				if got := recover(); got != "refresh" {
					t.Fatalf("unexpected panic: %v", got)
				}
			}()
			defer first.release()
			first.duringRefresh(t.Context(), func() bool {
				alias = p.enqueue(t.Context(), "")
				panic("refresh")
			})
		}()
		p.admitted(alias).release()
		p.drained()
	})
}
