package main

import (
	"context"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestLegacyProjectFirstBatchOrder(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f := scaleNewFixture(t, 1)
	s, ws := f.service, f.workspace
	first := scaleRename(t, f, "first")
	second := scaleRename(t, f, "second")
	if first.Seq <= 0 || second.Seq != first.Seq+1 {
		t.Fatalf("expected consecutive commits, got %d and %d", first.Seq, second.Seq)
	}
	first.ClientID, second.ClientID = "first-client", "second-client"
	if _, err := s.coordinator.CacheIncr(t.Context(), s.workspaceVersionKey(ws)); err != nil {
		t.Fatal(err)
	}
	s.realtime = newTestRealtimeHub(t)
	s.realtime.ordered = true
	original := []domain.RealtimeEvent{second, first}
	var positions [64]int
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, mode := range []string{"workspace", "event", "project", "cancelled"} {
		candidate := slices.Clone(original)
		key, ctx := ws, t.Context()
		switch mode {
		case "workspace":
			key += "-replaced"
		case "event":
			candidate[1].ID += "-other"
		case "project":
			candidate[0].AggregateID += "-other"
		case "cancelled":
			ctx = cancelled
		}
		if s.initialProjectOrder(ctx, key, candidate, positions[:]) != nil {
			t.Fatalf("accepted %s", mode)
		}
	}
	t.Run("concurrent first publish", func(t *testing.T) {
		h := newTestRealtimeHub(t)
		h.ordered = true
		ch, closeStream := h.subscribe(ws)
		defer closeStream()
		h.publish(ws, second)
		if h.startProjectBatch(ws, first) {
			t.Fatal("replaced the concurrent publisher's cursor")
		}
		if events := drainRealtime(ch); len(events) != 1 || !sameLegacyProjectEnvelope(events[0], second) {
			t.Fatal("published an earlier event over a live cursor")
		}
	})
	ch, stop := s.realtime.subscribe(ws)
	defer stop()
	// Independent Redis publishers can finish in reverse commit order.
	for _, event := range []domain.RealtimeEvent{second, first} {
		s.remoteEvents.push(ws, event, false, func(string) {})
	}
	s.applyLegacyRemoteEvents(ws)
	got := drainRealtime(ch)
	if len(got) != 2 {
		t.Fatalf("delivered %d events", len(got))
	}
	t.Logf("delivery %s seq=%d then %s seq=%d", got[0].Type, got[0].Seq, got[1].Type, got[1].Seq)
	if !sameLegacyProjectEnvelope(got[0], first) || !sameLegacyProjectEnvelope(got[1], second) {
		t.Fatal("lost a committed event or its original client association")
	}
	calls := 0
	traced := store.WithSQLStatementObserver(t.Context(), func(string) { calls++ })
	if s.initialProjectOrder(traced, ws, original, positions[:]) != nil || calls != 0 {
		t.Fatalf("established order probed SQL %d times", calls)
	}
	resumed, closeReplay := s.realtime.subscribeSince(ws, first.ID)
	defer closeReplay()
	replay := drainRealtime(resumed)
	if len(replay) != 1 || !sameLegacyProjectEnvelope(replay[0], second) {
		t.Fatal("replay did not cover the second commit")
	}
	if err := s.ensureCurrentWorkspace(t.Context(), ws); err != nil || scaleName(t, f) != "second" {
		t.Fatalf("legacy freshness did not lazily install the second commit: %v", err)
	}
}

func TestLegacyProjectBatchOrderBoundaries(t *testing.T) {
	reversed := func(n int) []domain.RealtimeEvent {
		batch := make([]domain.RealtimeEvent, n)
		for i := range batch {
			id := strconv.Itoa(n - i)
			batch[i] = domain.RealtimeEvent{ID: "event-" + id, Type: "project.updated", Seq: int64(n - i), ClientID: "client-" + id}
		}
		return batch
	}
	var positions [64]int
	for _, n := range []int{0, 1, 2, 3, 64} {
		batch := reversed(n)
		order := projectBatchOrder(batch, positions[:])
		if n > 1 && len(order) != n {
			t.Fatalf("no order for %d events", n)
		}
		for i, index := range order {
			if batch[index].Seq != int64(i+1) {
				t.Fatalf("incorrect order for %d events", n)
			}
		}
		slices.Reverse(batch)
		if projectBatchOrder(batch, positions[:]) != nil {
			t.Fatal("unnecessary check for ordered events")
		}
	}
	for _, mode := range []string{"mixed", "missing", "unsequenced", "gap", "duplicate", "large", "overflow"} {
		t.Run(mode, func(t *testing.T) {
			batch := reversed(4)
			switch mode {
			case "mixed":
				batch[1].Type = "team.updated"
			case "missing":
				batch[0].ID = ""
			case "unsequenced":
				batch[1].Seq = 0
			case "gap":
				batch[0].Seq++
			case "duplicate":
				batch[1].Seq = batch[2].Seq
			case "large":
				batch = reversed(65)
			case "overflow":
				batch[0].Seq = 1<<63 - 1
			}
			before := slices.Clone(batch)
			if projectBatchOrder(batch, positions[:]) != nil || !reflect.DeepEqual(before, batch) {
				t.Fatal("changed an unproven batch")
			}
		})
	}
}
