package main

import (
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestPeerInitialHintBoundary(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	f := scaleNewFixture(t, 1)
	ws := f.workspace
	receiver := &server{store: f.peer, coordinator: f.service.coordinator, realtime: newTestRealtimeHub(t)}
	receiver.realtime.ordered = true
	queue := &receiver.remoteEvents
	push := func(event domain.RealtimeEvent) { queue.push(ws, event, true, func(string) {}) }
	// Overflow before the initial SQL observation must not suppress a
	// later hint. The head notification itself must stay queued.
	push(domain.RealtimeEvent{Type: peerHeadEventType, ID: "old", Seq: 1, ClientID: strings.Repeat("x", peerClientHintMaxBytes)})
	if !queue.hintOverflow[ws] {
		t.Fatal("fixture did not overflow")
	}
	var next domain.RealtimeEvent
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		// This is the first statement of ApplyCommittedPage, after H0
		// has been read but before the initial baseline is installed.
		if next.ID != "" || query != "SELECT workspace_key FROM workspace_states WHERE workspace_id=?" {
			return
		}
		next = scaleRename(t, f, "during activation")
		next.ClientID = "tab-after-head"
		raw, err := f.writer.RecordJournalEventSeq(t.Context(), next.ID)
		if err != nil {
			t.Fatal(err)
		}
		head, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || head <= 0 {
			t.Fatalf("journal head=%d err=%v", head, err)
		}
		push(domain.RealtimeEvent{ID: next.ID, Type: peerHeadEventType, Seq: head, ClientID: next.ClientID})
	})
	if err := receiver.syncPeerWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	c := queue.consumer(ws)
	if next.ID == "" || next.Seq <= c.eventCursor || !queue.waking[ws] {
		t.Fatalf("fixture missed the interval, cursor=%d next=%d wake=%v", c.eventCursor, next.Seq, queue.waking[ws])
	}
	stream, stop := receiver.realtime.subscribe(ws)
	defer stop()
	receiver.applyRemoteEvents(ws)
	got := drainRealtime(stream)
	if len(got) != 1 || got[0].ID != next.ID || got[0].Seq != next.Seq || got[0].ClientID != next.ClientID {
		t.Fatalf("delivery count=%d cursor=%d missing=%d want=%d", len(got), c.eventCursor, c.missingHintSeq, next.Seq)
	}
	if c.eventCursor != next.Seq || c.missingHintSeq != 0 || queue.hintOverflow[ws] || len(queue.clients[ws]) != 0 || queue.clientBytes[ws] != 0 {
		t.Fatal("cursor or client hint accounting did not converge")
	}
	if err := receiver.syncPeerWorkspace(t.Context(), ws); err != nil || len(drainRealtime(stream)) != 0 {
		t.Fatalf("repeat poll failed or duplicated delivery: %v", err)
	}
}
