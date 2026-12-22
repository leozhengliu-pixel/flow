package store

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

// writeLockWaiting counts every waiter of q, whatever queue holds it.
func writeLockWaiting(q *writeLockQueue) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	waiters := 0
	v := reflect.ValueOf(q).Elem()
	for i := range v.NumField() {
		if field := v.Field(i); field.Kind() == reflect.Slice && field.Type().Elem() == reflect.TypeFor[*writeLockWaiter]() {
			waiters += field.Len()
		}
	}
	return waiters
}

func waitForWriteLockWaiting(t *testing.T, q *writeLockQueue, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for writeLockWaiting(q) != want {
		if time.Now().After(deadline) {
			t.Fatalf("write lock waiters %d, want %d", writeLockWaiting(q), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// lockTurns takes lock in goroutines and reports, in grant order, who got it;
// each holder keeps the lock until the test releases it.
type lockTurns struct {
	t      *testing.T
	lock   *coldWriteMutex
	served chan string
	mu     sync.Mutex
	held   map[string]chan struct{}
}

func newLockTurns(t *testing.T, lock *coldWriteMutex) *lockTurns {
	return &lockTurns{t: t, lock: lock, served: make(chan string, 64), held: map[string]chan struct{}{}}
}

func (l *lockTurns) queue(name string, take func() error) {
	release := make(chan struct{})
	l.mu.Lock()
	l.held[name] = release
	l.mu.Unlock()
	go func() {
		if err := take(); err != nil {
			l.t.Error(name, err)
			return
		}
		l.served <- name
		<-release
		l.lock.Unlock()
	}()
}

func (l *lockTurns) writer(name string, ctx context.Context) {
	l.queue(name, func() error { return l.lock.LockContext(ctx) })
}

func (l *lockTurns) install(name string, version int64) {
	l.queue(name, func() error {
		return l.lock.LockInstall(WithPeerInstall(context.Background()), reloadInstallKey{"workspace", copyStamp{"workspace-id", version}})
	})
}

// release lets name return the lock and returns who is served next.
func (l *lockTurns) release(name string) string {
	l.t.Helper()
	l.mu.Lock()
	release := l.held[name]
	l.mu.Unlock()
	close(release)
	select {
	case next := <-l.served:
		return next
	case <-time.After(10 * time.Second):
		l.t.Fatalf("no one was served after %s", name)
		return ""
	}
}

// A prepared reload install is served right after the current holder, ahead
// of every writer already waiting, whatever their class; the writers then
// keep their order.
func TestWriteLockServesReloadInstallBeforeQueuedWriters(t *testing.T) {
	var lock coldWriteMutex
	turns := newLockTurns(t, &lock)
	turns.queue("holder", func() error { lock.Lock(); return nil })
	if got := <-turns.served; got != "holder" {
		t.Fatal(got)
	}
	interactive, _ := interactiveWriteContext(t, time.Minute)
	turns.writer("background", WithColdWork(t.Context(), "test"))
	waitForWriteLockWaiting(t, &lock.local, 1)
	for i := range 3 {
		turns.writer(fmt.Sprintf("writer-%d", i), interactive)
		waitForWriteLockWaiting(t, &lock.local, i+2)
	}
	turns.install("install", 1)
	waitForWriteLockWaiting(t, &lock.local, 5)
	order := []string{turns.release("holder")}
	for len(order) < 5 {
		order = append(order, turns.release(order[len(order)-1]))
	}
	want := []string{"install", "writer-0", "writer-1", "writer-2", "background"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("served %v, want %v", order, want)
	}
	lock.Unlock()
}

// Peer commits that keep arriving cannot starve local writers: after an
// install was served ahead of a waiting writer, the writer is served next,
// and an install of a version that already jumped waits its turn.
func TestWriteLockReloadInstallsDoNotStarveWriters(t *testing.T) {
	var lock coldWriteMutex
	turns := newLockTurns(t, &lock)
	interactive, _ := interactiveWriteContext(t, time.Minute)
	turns.queue("holder", func() error { lock.Lock(); return nil })
	<-turns.served
	holder := "holder"
	for round := range 10 {
		writer, install := fmt.Sprintf("writer-%d", round), fmt.Sprintf("install-%d", round)
		turns.writer(writer, interactive)
		waitForWriteLockWaiting(t, &lock.local, 1)
		turns.install(install, int64(round+1))
		waitForWriteLockWaiting(t, &lock.local, 2)
		if round%2 == 0 {
			// The install goes ahead of the waiting writer, which is next.
			if got := turns.release(holder); got != install {
				t.Fatalf("round %d: %s was served after %s, want %s", round, got, holder, install)
			}
			if got := turns.release(install); got != writer {
				t.Fatalf("round %d: %s was served after the install, want %s", round, got, writer)
			}
			holder = writer
			continue
		}
		if got := turns.release(holder); got != install {
			t.Fatalf("round %d: %s was served after %s, want %s", round, got, holder, install)
		}
		holder = install
		// A newer peer commit arrives while the install holds the lock and a
		// writer waits: the writer goes before it.
		next := fmt.Sprintf("install-%d-next", round)
		turns.install(next, int64(1000+round))
		waitForWriteLockWaiting(t, &lock.local, 2)
		if got := turns.release(holder); got != writer {
			t.Fatalf("round %d: %s was served after an install that jumped, want the waiting %s", round, got, writer)
		}
		if got := turns.release(writer); got != next {
			t.Fatalf("round %d: %s was served after %s, want %s", round, got, writer, next)
		}
		holder = next
	}
	// An install of the version that last jumped waits behind writers.
	turns.writer("writer-last", interactive)
	waitForWriteLockWaiting(t, &lock.local, 1)
	turns.queue("same-version", func() error {
		return lock.LockInstall(WithPeerInstall(context.Background()), reloadInstallKey{"workspace", copyStamp{"workspace-id", 1009}})
	})
	waitForWriteLockWaiting(t, &lock.local, 2)
	if got := turns.release(holder); got != "writer-last" {
		t.Fatalf("%s was served, want the writer ahead of a second install of version 1009", got)
	}
	if got := turns.release("writer-last"); got != "same-version" {
		t.Fatal(got)
	}
	lock.Unlock()
}

// A reload prepared while writers queue on the replica's write lock installs
// after at most the writer that holds the lock: every queued writer then
// finds the peer's commit installed instead of a stale generation.
// A peer install (WithPeerInstall) goes ahead of writers already queued; a
// reload a writer runs for its own stale copy keeps its place behind them.
func TestReloadInstallGoesAheadOfQueuedWriters(t *testing.T) {
	for _, peer := range []bool{true, false} {
		for _, path := range []string{"incremental", "full"} {
			name := "writer-refresh/" + path
			if peer {
				name = "peer/" + path
			}
			t.Run(name, func(t *testing.T) { reloadInstallOrder(t, peer, path) })
		}
	}
}

func reloadInstallOrder(t *testing.T, peer bool, path string) {
	f, view, workspace := coldIncrementalFixture(t)
	if path == "full" {
		forgetColdPublications(view.metadataResidency, workspace)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	before, _, _ := view.residentStamp(workspace)
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'`,
		[]byte(`{"id":"ci-key-1","name":"Peer ahead","prefix":"flw_1","scopes":["read"],"teamIds":[]}`), workspace); err != nil {
		t.Fatal(err)
	}
	target, _, _, err := view.readResidentPublicationStamp(ctx, workspace, f.data.Workspace.ID)
	if err != nil || target == before {
		t.Fatalf("peer commit stamp %v (before %v): %v", target, before, err)
	}
	prepared, resume := make(chan struct{}), make(chan struct{})
	var pause sync.Once
	hook := func() { pause.Do(func() { close(prepared); <-resume }) }
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	reloaded := make(chan error, 1)
	reloadCtx := ctx
	if peer {
		reloadCtx = WithPeerInstall(ctx)
	}
	go func() { reloaded <- view.ReloadWorkspace(reloadCtx, workspace) }()
	select {
	case <-prepared:
	case err := <-reloaded:
		t.Fatalf("reload skipped preparation: %v", err)
	}
	// A writer holds the lock and others queue while the reload's
	// generation is ready.
	view.writeMu.Lock()
	const writers = 4
	type seen struct {
		interactive bool
		installed   copyStamp
	}
	saw := make(chan seen, writers)
	for i := range writers {
		writerCtx, _ := WithInteractiveWrite(ctx, time.Now().Add(time.Minute))
		interactive := i != writers-1
		if !interactive {
			writerCtx = WithColdWork(ctx, "test")
		}
		go func() {
			if err := view.writeMu.LockContext(writerCtx); err != nil {
				t.Error(err)
				saw <- seen{interactive: interactive}
				return
			}
			installed, _, _ := view.residentStamp(workspace)
			saw <- seen{interactive, installed}
			view.writeMu.Unlock()
		}()
		waitForWriteLockWaiting(t, &view.writeMu.local, i+1)
	}
	close(resume)
	waitForWriteLockWaiting(t, &view.writeMu.local, writers+1)
	view.writeMu.Unlock()
	stale, staleInteractive := 0, 0
	for range writers {
		if got := <-saw; got.installed != target {
			stale++
			if got.interactive {
				staleInteractive++
			}
		}
	}
	if err := <-reloaded; err != nil {
		t.Fatal(err)
	}
	if peer && stale != 0 {
		t.Fatalf("%d of %d writers queued before the install took the lock ahead of it and found the stale generation", stale, writers)
	}
	if !peer && staleInteractive != writers-1 {
		t.Fatalf("a writer's own reload went ahead of %d of %d interactive writers queued before it", writers-1-staleInteractive, writers-1)
	}
	coldIncrementalAssertExact(t, f, view, workspace, "after the reload")
}

func TestWriteLockOnlyOneQueuedInstallJumpsPerVersion(t *testing.T) {
	var lock coldWriteMutex
	turns := newLockTurns(t, &lock)
	turns.queue("holder", func() error { lock.Lock(); return nil })
	<-turns.served
	turns.writer("first", t.Context())
	waitForWriteLockWaiting(t, &lock.local, 1)
	turns.writer("second", t.Context())
	waitForWriteLockWaiting(t, &lock.local, 2)
	turns.install("peer", 7)
	waitForWriteLockWaiting(t, &lock.local, 3)
	turns.install("duplicate", 7)
	waitForWriteLockWaiting(t, &lock.local, 4)
	order := []string{turns.release("holder")}
	for len(order) < 4 {
		order = append(order, turns.release(order[len(order)-1]))
	}
	close(turns.held[order[3]])
	if want := []string{"peer", "first", "second", "duplicate"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("served %v, want %v", order, want)
	}
}
