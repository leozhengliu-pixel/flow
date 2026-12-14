package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type snapshotRecoveryTestKey struct{}

// Concurrent and retried reads of one stale generation share one snapshot
// recovery (#330). Each waiter keeps its own deadline, and a waiter takes
// over when the leader's request ends first.
func TestScaleSnapshotRecoverySingleFlight(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	stale := func() {
		t.Helper()
		f.metadataResidency.mu.Lock()
		source := f.metadataResidency.logical[workspace]
		f.metadataResidency.mu.Unlock()
		if source == nil {
			t.Fatal("workspace has no installed source")
		}
		source.behind.Store(true)
	}
	waiting := func() int {
		flights := &f.metadataResidency.snapshotRecoveries
		flights.mu.Lock()
		defer flights.mu.Unlock()
		n := 0
		for _, flight := range flights.flights {
			n += flight.waiters
		}
		return n
	}
	awaitWaiters := func(want int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for waiting() != want {
			if time.Now().After(deadline) {
				t.Fatalf("waiters=%d, want %d", waiting(), want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	var leaders atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	hook := func(ctx context.Context) {
		if ctx.Value(snapshotRecoveryTestKey{}) == nil {
			return
		}
		leaders.Add(1)
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	snapshotRecoveryLeading.Store(&hook)
	t.Cleanup(func() {
		snapshotRecoveryLeading.Store(nil)
		releaseOnce.Do(func() { close(release) })
	})
	base := context.WithValue(t.Context(), snapshotRecoveryTestKey{}, true)
	type result struct {
		read *SnapshotRead
		err  error
	}
	begin := func(ctx context.Context, results chan<- result) {
		read, err := f.BeginSnapshotRead(ctx, workspace, "", true)
		results <- result{read, err}
	}

	stale()
	results := make(chan result, 8)
	go begin(base, results)
	<-started
	// The fixture pool has four connections; every waiter holds its snapshot.
	const followers = 2
	for range followers {
		go begin(base, results)
	}
	awaitWaiters(followers)
	// A waiter gives up at its own deadline while the leader still runs.
	short, cancelShort := context.WithTimeout(base, 50*time.Millisecond)
	defer cancelShort()
	shortResult := make(chan result, 1)
	go begin(short, shortResult)
	if got := <-shortResult; !errors.Is(got.err, context.DeadlineExceeded) || got.read != nil {
		t.Fatalf("waiter ignored its deadline: %v", got.err)
	}
	awaitWaiters(followers)
	releaseOnce.Do(func() { close(release) })
	var shared *metadataLogicalSource
	reads := []*SnapshotRead{}
	for range followers + 1 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		reads = append(reads, got.read)
		if shared == nil {
			shared = got.read.owner.source
		} else if got.read.owner.source != shared {
			t.Error("a concurrent read recovered its own source")
		}
		if got.read.Snapshot.Data.Workspace.URLKey != workspace {
			t.Error("shared recovery returned another workspace")
		}
	}
	if n := leaders.Load(); n != 1 {
		t.Fatalf("%d recoveries ran for one stale generation", n)
	}
	for _, read := range reads {
		read.Close()
	}
	if used := f.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("shared recovery left %d bytes of work admitted", used)
	}

	// The leader's request ends: a waiting read recovers in its own snapshot.
	leaders.Store(0)
	release = make(chan struct{})
	releaseOnce = sync.Once{}
	leaderCtx, cancelLeader := context.WithCancel(base)
	leaderResult := make(chan result, 1)
	go begin(leaderCtx, leaderResult)
	<-started
	go begin(base, results)
	awaitWaiters(1)
	cancelLeader()
	if got := <-leaderResult; !errors.Is(got.err, context.Canceled) {
		t.Fatalf("cancelled leader: %v", got.err)
	}
	<-started
	releaseOnce.Do(func() { close(release) })
	got := <-results
	if got.err != nil {
		t.Fatal("waiter did not take over the recovery:", got.err)
	}
	got.read.Close()
	if n := leaders.Load(); n != 2 {
		t.Fatalf("leaders=%d, want the cancelled leader and its successor", n)
	}
	if waiting() != 0 {
		t.Fatal("a flight outlived its readers")
	}
	if used := f.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("recovery hand-off left %d bytes of work admitted", used)
	}
}
