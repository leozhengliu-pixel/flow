package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"flow/api/internal/coordination"
	"flow/api/internal/idgen"
)

// Replicas sharing a coordinator run each scheduler tick once, and one
// replica's tick per interval: every replica used to run every due workflow,
// and all but one waited for the workspace lock and then found the run no
// longer due. A leader that stops holding its
// lock (a replica that died mid-tick) leaves the next tick to another
// replica, so a due run is not lost; without a coordinator (a single SQLite
// process) the tick runs as before.
func TestWorkflowScheduleTickRunsOnOneReplica(t *testing.T) {
	redis := miniredis.RunT(t)
	prefix := idgen.New("workflow-leader-")
	replica := func() *server {
		coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: prefix, ConnectTimeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = coordinator.Close() })
		return &server{coordinator: coordinator}
	}
	replicas := []*server{replica(), replica(), replica()}

	t.Run("concurrent", func(t *testing.T) {
		var ran, attempted atomic.Int64
		release := make(chan struct{})
		var wg sync.WaitGroup
		for _, s := range replicas {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer attempted.Add(1)
				s.electedWorkflowScheduleTick(t.Context(), 0, func() {
					ran.Add(1)
					// Hold the tick until every replica has tried it.
					select {
					case <-release:
					case <-time.After(10 * time.Second):
					}
				})
			}()
		}
		deadline := time.Now().Add(10 * time.Second)
		for attempted.Load() < int64(len(replicas))-1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
		wg.Wait()
		if got := ran.Load(); got != 1 {
			t.Fatalf("%d replicas ran the same scheduler tick", got)
		}
	})

	t.Run("next-tick", func(t *testing.T) {
		var ran atomic.Int64
		for _, s := range replicas {
			s.electedWorkflowScheduleTick(t.Context(), 0, func() { ran.Add(1) })
		}
		if got := ran.Load(); got != int64(len(replicas)) {
			t.Fatalf("%d of %d consecutive ticks ran: a finished leader kept the lock", got, len(replicas))
		}
	})

	t.Run("interval", func(t *testing.T) {
		ticked, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			replicas[0].electedWorkflowScheduleTick(t.Context(), 300*time.Millisecond, func() { close(ticked) })
		}()
		<-ticked
		ran := false
		replicas[1].electedWorkflowScheduleTick(t.Context(), 0, func() { ran = true })
		if ran {
			t.Fatal("a second replica ran a tick in the interval of the leader's tick")
		}
		<-done
		replicas[1].electedWorkflowScheduleTick(t.Context(), 0, func() { ran = true })
		if !ran {
			t.Fatal("no replica ran a tick after the leader's interval")
		}
	})

	t.Run("lapsed-leader", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			replicas[0].electedWorkflowScheduleTick(t.Context(), 0, func() {
				close(started)
				<-release
			})
		}()
		<-started
		ran := false
		replicas[1].electedWorkflowScheduleTick(t.Context(), 0, func() { ran = true })
		if ran {
			t.Fatal("a second replica ran a tick while the leader held it")
		}
		// The leader stops refreshing its lock: it expires.
		redis.FastForward(time.Minute)
		replicas[1].electedWorkflowScheduleTick(t.Context(), 0, func() { ran = true })
		close(release)
		<-done
		if !ran {
			t.Fatal("no replica ran the tick after the leader's lock lapsed")
		}
	})

	t.Run("single-process", func(t *testing.T) {
		ran := 0
		(&server{}).electedWorkflowScheduleTick(t.Context(), 0, func() { ran++ })
		if ran != 1 {
			t.Fatal("a server without a coordinator skipped its tick")
		}
	})
}
