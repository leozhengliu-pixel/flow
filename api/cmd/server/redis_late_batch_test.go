package main

import (
	"strconv"
	"testing"

	"flow/api/internal/domain"
)

func TestRemoteLateBatchResync(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f := scaleNewFixture(t, 1)
	s, ws := f.service, f.workspace
	a := scaleRename(t, f, "first")
	b := scaleRename(t, f, "second")
	c := scaleRename(t, f, "third")
	d := scaleRename(t, f, "fourth")
	if a.Seq <= 0 || b.Seq != a.Seq+1 || c.Seq != b.Seq+1 || d.Seq != c.Seq+1 {
		t.Fatal("missing durable sequence")
	}
	d.ClientID = "fourth-client"
	if _, err := s.coordinator.CacheIncr(t.Context(), s.workspaceVersionKey(ws)); err != nil {
		t.Fatal(err)
	}
	s.realtime = newTestRealtimeHub(t)
	s.realtime.ordered = true
	ch, stop := s.realtime.subscribe(ws)
	defer stop()
	s.realtime.publish(ws, c)
	if got := drainRealtime(ch); len(got) != 1 || got[0].ID != c.ID {
		t.Fatal("missing initial cursor")
	}
	apply := func(batch ...domain.RealtimeEvent) {
		for _, e := range batch {
			s.remoteEvents.push(ws, e, false, func(string) {})
		}
		s.applyLegacyRemoteEvents(ws)
	}
	apply(b, a, d)
	got := drainRealtime(ch)
	lateA, lateB := a, b
	lateA.Seq, lateB.Seq = 0, 0
	// Live SQL snapshot delivery preserves late peer events (Seq=0 so cursors
	// never regress) instead of dropping them into workspace.resync_required.
	if len(got) != 3 || !sameLegacyProjectEnvelope(got[0], lateA) || !sameLegacyProjectEnvelope(got[1], lateB) || !sameLegacyProjectEnvelope(got[2], d) {
		t.Fatalf("wanted sorted late events and next envelope, got %d frames: %+v", len(got), got)
	}
	resumed, closeReplay := s.realtime.subscribeSince(ws, c.ID)
	defer closeReplay()
	replay := drainRealtime(resumed)
	if len(replay) != 3 || !sameLegacyProjectEnvelope(replay[0], lateA) || !sameLegacyProjectEnvelope(replay[1], lateB) || !sameLegacyProjectEnvelope(replay[2], d) {
		t.Fatal("resume did not cover the late events and next event")
	}
	after, closeAfter := s.realtime.subscribeSince(ws, got[1].ID)
	defer closeAfter()
	if tail := drainRealtime(after); len(tail) != 1 || !sameLegacyProjectEnvelope(tail[0], d) {
		t.Fatal("event ID did not resume at the next event")
	}
	apply(b, a)
	apply(a, b)
	for _, stream := range []<-chan domain.RealtimeEvent{ch, resumed, after} {
		events := drainRealtime(stream)
		if len(events) != 4 || !sameLegacyProjectEnvelope(events[0], lateA) || !sameLegacyProjectEnvelope(events[1], lateB) ||
			!sameLegacyProjectEnvelope(events[2], lateA) || !sameLegacyProjectEnvelope(events[3], lateB) {
			t.Fatalf("unexpected late delivery frames: %d", len(events))
		}
	}
}

func TestLateBatchBoundaries(t *testing.T) {
	h := newTestRealtimeHub(t)
	h.ordered = true
	const ws = "w"
	ch, stop := h.subscribe(ws)
	defer stop()
	anchor := domain.RealtimeEvent{ID: "anchor", Seq: 10, Type: "project.updated"}
	h.publish(ws, anchor)
	drainRealtime(ch)
	first := domain.RealtimeEvent{ID: "a", Seq: 4, Type: "issue.updated"}
	for _, other := range []domain.RealtimeEvent{
		{ID: "future", Seq: 11, Type: "issue.updated"},
		{ID: "zero", Type: "issue.updated"},
		{ID: "signal", Seq: 5, Type: "presence.updated"},
		{ID: "reset", Seq: 5, Type: "workspace.updated"},
		{Seq: 5, Type: "issue.updated"},
	} {
		if h.publishLateRun(ws, []domain.RealtimeEvent{first, other}) != 0 || len(ch) != 0 {
			t.Fatalf("unexpected coalescing with %s", other.ID)
		}
	}
	run := []domain.RealtimeEvent{first, {ID: "b", Seq: 3, Type: "document.updated"}, {ID: "c", Seq: 6, Type: "team_member.updated"}, {ID: "d", Seq: 11, Type: "project.updated"}}
	if h.publishLateRun("other", run) != 0 {
		t.Fatal("shared a sequence across workspaces")
	}
	if n := h.publishLateRun(ws, run); n != 3 {
		t.Fatalf("consumed %d events, expected only the late prefix", n)
	}
	h.publish(ws, run[3])
	got := drainRealtime(ch)
	if len(got) != 2 || got[0].Type != "workspace.resync_required" || got[1].ID != "d" {
		t.Fatal("lost the marker or advanced the live cursor")
	}
	h.followPeerReplay(ws, 11)
	if h.publishLateRun(ws, run) != 0 || len(ch) != 0 {
		t.Fatal("changed SQL replay")
	}
}

func TestLateBatchOverflow(t *testing.T) {
	h := newTestRealtimeHub(t)
	h.ordered = true
	ch, stop := h.subscribe("w")
	defer stop()
	for i := 1; i <= cap(ch); i++ {
		h.publish("w", domain.RealtimeEvent{ID: strconv.Itoa(i), Seq: int64(i), Type: "issue.updated"})
	}
	var batch [65]domain.RealtimeEvent
	for i := range batch {
		batch[i] = domain.RealtimeEvent{ID: "late-" + strconv.Itoa(i), Seq: 1, Type: "issue.updated"}
	}
	n := h.publishLateRun("w", batch[:])
	if n != 64 || h.publishLateRun("w", batch[n:]) != 0 {
		t.Fatalf("unexpected batch limit %d", n)
	}
	if events := drainRealtime(ch); len(events) != 1 || events[0].Type != "workspace.resync_required" {
		t.Fatal("overflow lost the invalidation")
	}
	h.publish("w", batch[n])
	if events := drainRealtime(ch); len(events) != 1 || events[0].Type != "workspace.resync_required" {
		t.Fatal("lost the tail of the batch")
	}
}
