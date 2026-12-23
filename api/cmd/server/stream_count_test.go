package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func countStreamsFor(t *testing.T) func() map[string]int64 {
	previous := streamCounting
	streamCounting = true
	t.Cleanup(func() { streamCounting = previous })
	before := streamCountSnapshot()
	return func() map[string]int64 {
		after := streamCountSnapshot()
		for name, value := range before {
			after[name] -= value
		}
		return after
	}
}

func sumStream(counts map[string]int64, kind string, points ...string) (total int64) {
	for _, point := range points {
		total += counts[point+"."+kind]
	}
	return total
}

func TestStreamCountersBalanceInTheQueue(t *testing.T) {
	counts := countStreamsFor(t)
	hub := newRealtimeHub()
	hub.ordered = true
	reader, stopReader := hub.subscribeTransport("w", "", false)
	_, stopStalled := hub.subscribeTransport("w", "", false)
	event := func(seq int64) domain.RealtimeEvent {
		return domain.RealtimeEvent{ID: fmt.Sprint("count-", seq), Seq: seq, Type: "issue.updated", CreatedAt: time.Now()}
	}
	countStreamReceived(event(3))
	hub.publish("w", event(1))
	hub.publish("w", event(4)) // 2 and 3 are missing
	time.Sleep(realtimeReorderWait + 150*time.Millisecond)
	hub.publish("w", event(3)) // too late
	for seq := int64(5); seq < 100; seq++ {
		hub.publish("w", event(seq))
	}
	batch := []domain.RealtimeEvent{<-reader.channel, <-reader.channel}
	countStreamTaken(reader, batch)
	stopReader()
	stopStalled()
	got := counts()
	check := func(name string, want int64) {
		t.Helper()
		if got[name] != want {
			t.Errorf("%s = %d, want %d", name, got[name], want)
		}
	}
	check("arrived.local", 97)
	check("arrived.remote", 1)
	check("late.remote", 1)
	check("late.local", 0)
	check("gaps", 1)
	check("gapSkipped", 2)
	check("held.local", 1)
	check("released.local", 1)
	check("delivered.local", 97)
	check("delivered.marker", 1)
	check("fanout.local", 2*97)
	check("onlineNanos", got["onlineNanos"])
	if got["refusedFull.local"] == 0 || got["collapsed.local"] == 0 || got["onlineNanos"] <= 0 {
		t.Errorf("the queue never overflowed: %v", got)
	}
	if fanout, pushed := got["fanout.local"], sumStream(got, "local", "pushed", "refusedClosed", "refusedBytes", "refusedShared", "refusedFull"); fanout != pushed {
		t.Errorf("fanout %d, pushed or refused %d", fanout, pushed)
	}
	for _, kind := range []string{"local", "marker"} {
		if pushed, left := got["pushed."+kind], sumStream(got, kind, "taken", "collapsed", "closedQueue"); pushed != left {
			t.Errorf("%s pushed %d, taken or discarded %d", kind, pushed, left)
		}
	}
}

func TestStreamCountersBalanceInTheProjection(t *testing.T) {
	counts := countStreamsFor(t)
	t.Run("visibility", TestPagedRealtimeDeliversPulseEventsByProjectVisibility)
	t.Run("policy", TestRealtimeDefaultEventsFollowReadAccess)
	t.Run("issue", TestRealtimeIssueQueryAccessIsRecheckedOnTheSameConnection)
	time.Sleep(200 * time.Millisecond)
	got := counts()
	raw, _ := json.Marshal(got)
	t.Logf("counts %s", raw)
	for _, kind := range streamKindNames {
		var frames int64
		for _, result := range streamResultNames {
			frames += got["frame."+kind+"."+result]
		}
		if got["started."+kind] != frames {
			t.Errorf("%s: started %d, finished %d", kind, got["started."+kind], frames)
		}
		if taken := sumStream(got, kind, "started", "skipped", "abandoned"); got["taken."+kind] != taken {
			t.Errorf("%s: taken %d, projected, skipped or abandoned %d", kind, got["taken."+kind], taken)
		}
	}
	if got["frame.local.delivered"] == 0 || got["frame.local.hidden"] == 0 || got["published.local"] == 0 {
		t.Error("no record event was delivered and hidden")
	}
	if got["sql.build.main.statements"] == 0 || got["sql.build.main.wait"] > got["sql.build.main.nanos"] {
		t.Errorf("a source build has no statements: %v", got)
	}
	for _, step := range []string{"authority", "policy", "access", "source", "validate", "write"} {
		if got["step.record."+step+"~sum"] == 0 && got["path.record.shared"] != 0 {
			t.Errorf("step %s has no time", step)
		}
	}
}

// The counters run on every event of every stream, so their own cost has to
// stay far below that of a queue operation's surroundings.
func TestStreamCounterCost(t *testing.T) {
	previous := streamCounting
	defer func() { streamCounting = previous }()
	for _, on := range []bool{false, true} {
		streamCounting = on
		result := testing.Benchmark(func(b *testing.B) {
			subscriber := &realtimeSubscriber{channel: make(chan domain.RealtimeEvent, 64), budget: newRealtimeBudget(), managed: true}
			event := domain.RealtimeEvent{ID: "cost", Seq: 1, Type: "issue.updated"}
			for b.Loop() {
				subscriber.push(event)
				batch := []domain.RealtimeEvent{<-subscriber.channel}
				countStreamTaken(subscriber, batch)
				subscriber.releaseEvent(event)
			}
		})
		t.Logf("counting=%t push and take: %s", on, result)
	}
}

func TestStreamCountersCoverSyncPages(t *testing.T) {
	counts := countStreamsFor(t)
	t.Run("pages", TestSyncChangesPulsePagesDifferential)
	t.Run("race", TestSyncChangesReprojectsAPageRacedByAWrite)
	// Every issue change of the two above comes with a record sync cannot
	// deliver, so none of its issues is read. This one has deliverable ones too.
	t.Run("deliverable", TestSyncUndeliverableChangeReadsNoIssue)
	got := counts()
	raw, _ := json.Marshal(got)
	t.Logf("counts %s", raw)
	if got["sync.pages"] == 0 || got["sync.attempts"] < got["sync.pages"] || got["sync.changes"] == 0 {
		t.Errorf("pages %d, attempts %d, changes %d", got["sync.pages"], got["sync.attempts"], got["sync.changes"])
	}
	if got["sql.sync.issueReads"] == 0 || got["sql.sync.issueSingles"] > got["sql.sync.issueReads"] {
		t.Errorf("issue reads %d, for a single issue %d", got["sql.sync.issueReads"], got["sql.sync.issueSingles"])
	}
	if got["sql.build.issueReads"] != 0 {
		t.Errorf("%d reads of a sync page counted for the streams", got["sql.build.issueReads"])
	}
}

func TestStreamCountersSplitFreshnessByRoute(t *testing.T) {
	counts := countStreamsFor(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/notifications", func(http.ResponseWriter, *http.Request) {})
	ctx := context.WithValue(t.Context(), coldAuthorizationMuxKey{}, mux)
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/notifications", nil)
	countFreshness(request, time.Second, nil)
	countFreshness(request, time.Second, context.DeadlineExceeded)
	countFreshness(request, time.Second, sql.ErrNoRows)
	gone, cancel := context.WithCancel(ctx)
	cancel()
	countFreshness(request.WithContext(gone), time.Second, context.Canceled)
	after := counts()
	for name, want := range map[string]int64{"fresh.GET_/api/notifications.requests": 4, "fresh.GET_/api/notifications.refused": 1, "fresh.GET_/api/notifications.canceled": 1,
		"freshWait.GET_/api/notifications~sum": int64(2 * time.Second), "freshRefusedAfter.GET_/api/notifications~sum": int64(time.Second)} {
		if got := after[name]; got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
}
