package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type queuedReloadResult struct {
	WorkspaceReloadTrace
	scans, bodies int
	err           error
}

// Pause after preparation, outside SQL and writeMu. A timeout is only a
// deadlock guard. The ordering assertions use slot membership and hooks.
type reloadQueueTest struct {
	t       *testing.T
	ctx     context.Context
	view    *SQLiteStore
	ws      string
	install chan chan struct{}
	wg      sync.WaitGroup
}

func newReloadQueueTest(t *testing.T, view *SQLiteStore, ws string) *reloadQueueTest {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	q := &reloadQueueTest{t: t, ctx: ctx, view: view, ws: ws, install: make(chan chan struct{})}
	hook := func() {
		resume := make(chan struct{})
		select {
		case q.install <- resume:
			select {
			case <-resume:
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
	}
	residentReloadBeforeInstall.Store(&hook)
	t.Cleanup(func() {
		cancel()
		q.wg.Wait()
		residentReloadBeforeInstall.Store(nil)
	})
	return q
}

func (q *reloadQueueTest) start(ctx context.Context, fallback func()) <-chan queuedReloadResult {
	done := make(chan queuedReloadResult, 1)
	q.wg.Go(func() {
		var result queuedReloadResult
		ctx := WithWorkspaceReloadTrace(WithPeerInstall(ctx), &result.WorkspaceReloadTrace)
		ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
			if strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") && strings.HasSuffix(query, "WHERE r.workspace_key=?") {
				result.scans++
			}
			if len(args) == 4 && args[1] == q.ws && args[2] == "projects" && strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") {
				result.bodies++
			}
			// Snapshot read at the start of the third attempt.
			if fallback != nil && result.DeltaRaces == 2 && query == "SELECT "+metadataStampColumns+" FROM workspace_states WHERE workspace_key=?" {
				fallback()
				fallback = nil
			}
		})
		result.err = q.view.ReloadWorkspace(ctx, q.ws)
		done <- result
	})
	return done
}

func (q *reloadQueueTest) pause(done <-chan queuedReloadResult) chan struct{} {
	q.t.Helper()
	select {
	case resume := <-q.install:
		return resume
	case got := <-done:
		q.t.Fatal("no candidate prepared", got)
	case <-q.ctx.Done():
		q.t.Fatal(q.ctx.Err())
	}
	return nil
}

func (q *reloadQueueTest) finish(done <-chan queuedReloadResult) queuedReloadResult {
	q.t.Helper()
	for {
		select {
		case resume := <-q.install:
			// A redundant candidate may race and retry on the old path.
			close(resume)
		case got := <-done:
			return got
		case <-q.ctx.Done():
			q.t.Fatal(q.ctx.Err())
		}
	}
}

func (q *reloadQueueTest) members() int {
	builds := &q.view.metadataResidency.reloadBuilds
	builds.mu.Lock()
	defer builds.mu.Unlock()
	if b := builds.locks[q.ws]; b != nil {
		if b.waiters == 0 {
			q.t.Fatal("unused build slot was not removed")
		}
		return b.waiters
	}
	return 0
}

func (q *reloadQueueTest) awaitPair(done <-chan queuedReloadResult) {
	q.t.Helper()
	for q.members() != 2 {
		select {
		case got := <-done:
			q.t.Fatal("early return", got)
		case <-q.ctx.Done():
			q.t.Fatal(q.ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

func (q *reloadQueueTest) check(f scaleFixture) {
	q.t.Helper()
	if q.members() != 0 {
		q.t.Fatal("build slot still held")
	}
	want, head, _, err := q.view.readResidentPublicationStamp(q.ctx, q.ws, f.data.Workspace.ID)
	stamp, applied, ok := q.view.residentStamp(q.ws)
	if err != nil || !ok || stamp != want || applied != head {
		q.t.Fatalf("reload stamp or head mismatch: %v", err)
	}
	coldIncrementalAssertExact(q.t, f, q.view, q.ws, "queued peer reload")
}

func TestWorkspaceReloadQueueAfterDeltaRaces(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, ws)
	edit := func(summary string) {
		t.Helper()
		if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), peer, ws, summary, nil); err != nil {
			t.Fatal(err)
		}
	}
	edit("one")
	q := newReloadQueueTest(t, view, ws)
	fallback, proceed := make(chan struct{}), make(chan struct{})
	a := q.start(q.ctx, func() {
		close(fallback)
		select {
		case <-proceed:
		case <-q.ctx.Done():
		}
	})
	first := q.pause(a)
	b := q.start(q.ctx, nil)
	q.awaitPair(b)
	edit("two")
	close(first)
	second := q.pause(a)
	edit("three")
	close(second)
	select {
	case <-fallback:
	case got := <-a:
		t.Fatal("missed third reload", got)
	case <-q.ctx.Done():
		t.Fatal(q.ctx.Err())
	}
	// B was already queued. If A released its slot before fallback, B
	// can finish preparing the very revision A is about to reconstruct.
	var duplicate chan struct{}
	if q.members() == 1 {
		duplicate = q.pause(b)
	}
	close(proceed)
	left := q.finish(a)
	if duplicate != nil {
		close(duplicate)
	}
	right := q.finish(b)
	q.check(f)
	if left.err != nil || right.err != nil || left.DeltaRaces != 2 || left.DeltaAttempts != 3 || right.DeltaRaces != 0 ||
		left.FullAttempts+right.FullAttempts != 0 || left.scans != 3 || left.bodies != 3 || right.scans != 0 || right.bodies != 0 {
		t.Fatalf("expected just one build of the last revision: first=%+v second=%+v", left, right)
	}
}

func TestWorkspaceReloadQueueMissingBase(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	writerPeerChange(t, f, ws, 1)
	forgetColdPublications(view.metadataResidency, ws)
	q := newReloadQueueTest(t, view, ws)
	a := q.start(q.ctx, nil)
	first := q.pause(a)
	holding := q.members() == 1
	b := q.start(q.ctx, nil)
	var duplicate chan struct{}
	if holding {
		q.awaitPair(b)
	} else {
		// An unprotected full recovery lets B prepare from the same base.
		duplicate = q.pause(b)
	}
	close(first)
	left := q.finish(a)
	if duplicate != nil {
		close(duplicate)
	}
	right := q.finish(b)
	q.check(f)
	if left.err != nil || right.err != nil || left.FullAttempts != 1 || right.FullAttempts != 0 || left.DeltaRaces+right.DeltaRaces != 0 || right.scans != 0 {
		t.Fatalf("expected one full recovery: first=%+v second=%+v", left, right)
	}
}

func TestWorkspaceReloadQueueCancellation(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		missing, cancelHolder bool
	}{
		{"holder", false, true},
		{"waiter", false, false},
		{"full-holder", true, true},
		{"full-waiter", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			writerPeerChange(t, f, ws, 1)
			wantFull := 0
			if tc.missing {
				forgetColdPublications(view.metadataResidency, ws)
				wantFull = 1
			}
			q := newReloadQueueTest(t, view, ws)
			ctx, cancel := context.WithCancel(q.ctx)
			defer cancel()
			first, second := q.ctx, ctx
			if tc.cancelHolder {
				first, second = ctx, q.ctx
			}
			a := q.start(first, nil)
			resume := q.pause(a)
			if q.members() != 1 {
				t.Fatal("released slot before candidate installation")
			}
			b := q.start(second, nil)
			q.awaitPair(b)
			cancel()
			var stopped, completed queuedReloadResult
			if !tc.cancelHolder {
				stopped = q.finish(b)
				if q.members() != 1 {
					t.Fatal("canceled waiter retained the slot or evicted the holder")
				}
				close(resume)
				completed = q.finish(a)
			} else {
				close(resume)
				stopped = q.finish(a)
				completed = q.finish(b)
			}
			waiter := stopped
			if tc.cancelHolder {
				waiter = completed
			}
			if waiter.BuildWait <= 0 || (!tc.cancelHolder && (waiter.DeltaAttempts != 0 || waiter.FullAttempts != 0 || waiter.InstallWait != 0)) {
				t.Fatalf("queued waiter timing or attempts: %+v", waiter)
			}
			if !errors.Is(stopped.err, context.Canceled) || completed.err != nil || completed.FullAttempts != wantFull || completed.scans != 1 {
				t.Fatalf("canceled=%+v completed=%+v", stopped, completed)
			}
			if q.members() != 0 {
				t.Fatal("slot still registered after cancellation and recovery")
			}
			// An independent call must still acquire, recheck and release the
			// same workspace's slot without any further recovery work.
			next := q.finish(q.start(q.ctx, nil))
			if next.err != nil || next.DeltaAttempts != 1 || next.DeltaRaces != 0 ||
				next.FullAttempts != 0 || next.scans != 0 || next.bodies != 0 {
				t.Fatalf("unexpected reload after cancellation: %+v", next)
			}
			q.check(f)
		})
	}
}
