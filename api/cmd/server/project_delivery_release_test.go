package main

import (
	"context"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/domain"
)

// B looks up an event while A is flushing a later frame. Only unfinished
// entries can still join B's projection, including duplicates in A's tail.
func TestProjectDeliveryBatchRelease(t *testing.T) {
	e := domain.RealtimeEvent{ID: "first", Type: "loop_run.progress", Payload: []byte(`{"runId":"1"}`)}
	f := domain.RealtimeEvent{ID: "last", Type: "loop_run.progress", Payload: []byte(`{"runId":"2"}`)}
	replayed := domain.RealtimeEvent{ID: "old", Type: "project.updated", Seq: 7}
	hidden := domain.RealtimeEvent{ID: "hidden", Type: "agent_task.updated", Payload: []byte(`{}`)}
	for _, tc := range []struct {
		name   string
		events []domain.RealtimeEvent
		writes []int
	}{
		{"two frames", []domain.RealtimeEvent{e, f}, []int{0, 1}},
		{"duplicate", []domain.RealtimeEvent{e, e, f}, []int{0, 1, 2}},
		{"replayed and hidden", []domain.RealtimeEvent{replayed, hidden, f}, []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const ws = "batch-release"
			h := newRealtimeHub()
			srv := &server{realtime: h, authDisabled: true}
			a, stopA := h.subscribeTransport(ws, "", "", false, h.budget.acquire)
			defer stopA()
			b, stopB := h.subscribeTransport(ws, "", "", false, h.budget.acquire)
			defer stopB()
			r := scaleRequest(ws, domain.User{})
			batch := make([]domain.RealtimeEvent, len(tc.events))
			for i, event := range tc.events {
				h.publish(ws, event)
				batch[i] = <-a.channel
			}
			check := func(next int) {
				t.Helper()
				var retained int64
				for _, event := range tc.events[next:] {
					retained += int64(realtimeEventBytes(event))
				}
				if a.retained != retained {
					t.Fatalf("at %d retained=%d want=%d", next, a.retained, retained)
				}
				for i, event := range tc.events {
					want := event
					if i < next {
						want = domain.RealtimeEvent{}
					}
					if !reflect.DeepEqual(batch[i], want) {
						t.Fatalf("at %d wrong contents in batch[%d]", next, i)
					}
					ready := 1 // B still holds every event.
					for _, pending := range tc.events[next:] {
						if eventKey(pending) == eventKey(event) {
							ready++
							break
						}
					}
					d, _ := srv.eventDeliveryRequest(r, event).Context().Value(eventDeliveryKey{}).(eventDelivery)
					if d.viewers != 2 || d.ready != ready {
						t.Fatalf("at %d %s viewers=%d ready=%d want=2/%d", next, event.ID, d.viewers, d.ready, ready)
					}
				}
			}
			check(0) // Cache both readers before A releases anything.
			out := httptest.NewRecorder()
			writes, offset := 0, 0
			rec := encodingFlushRecorder{ResponseRecorder: out, onFlush: func() {
				if writes == len(tc.writes) {
					check(len(batch)) // Optional final flush.
					return
				}
				index := tc.writes[writes]
				if !strings.HasPrefix(out.Body.String()[offset:], "id: "+tc.events[index].ID+"\n") {
					t.Fatalf("missing frame at %d", index)
				}
				check(index)
				offset = out.Body.Len()
				writes++
			}}
			w := &realtimeBudgetWriter{ResponseWriter: rec, budget: h.budget}
			if !srv.writeRealtimeBatch(w, r, a, batch, true, 7) || offset != out.Body.Len() || writes != len(tc.writes) {
				t.Fatalf("unexpected batch output %q", out.Body.String())
			}
			check(len(batch))
			for range batch {
				b.releaseEvent(<-b.channel)
			}
			if got := h.budget.used.Load() - a.base - b.base; got != 0 {
				t.Fatalf("event budget still charged %d bytes", got)
			}
		})
	}
}

func TestProjectDeliveryBatchAbort(t *testing.T) {
	for _, mode := range []string{"flush error", "cancel after first frame"} {
		t.Run(mode, func(t *testing.T) {
			const ws = "batch-abort"
			h := newRealtimeHub()
			srv := &server{realtime: h, authDisabled: true}
			a, stop := h.subscribeTransport(ws, "", "", false, h.budget.acquire)
			defer stop()
			e := domain.RealtimeEvent{ID: "first", Type: "loop_run.progress", Payload: []byte(`{}`)}
			old := domain.RealtimeEvent{ID: "old", Type: "presence.updated", Payload: []byte(`{"presence":[]}`)}
			f := domain.RealtimeEvent{ID: "new", Type: "presence.updated", Payload: []byte(`{"presence":[]}`)}
			for _, event := range []domain.RealtimeEvent{old, e, f, e} {
				h.publish(ws, event)
			}
			batch := []domain.RealtimeEvent{<-a.channel, <-a.channel, <-a.channel}
			r := scaleRequest(ws, domain.User{})
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			r = r.WithContext(ctx)
			out := httptest.NewRecorder()
			w := &realtimeBudgetWriter{ResponseWriter: &scaleDeadlineWriter{ResponseRecorder: out}, budget: h.budget}
			if mode == "cancel after first frame" {
				w.ResponseWriter = encodingFlushRecorder{ResponseRecorder: out, onFlush: func() {
					if a.held[eventKey(old)].count != 0 || batch[0].Payload != nil {
						t.Fatal("superseded roster retained through the next frame")
					}
					cancel()
				}}
			}
			if srv.writeRealtimeBatch(w, r, a, batch, false, 0) || !strings.HasPrefix(out.Body.String(), "id: first\n") || strings.Count(out.Body.String(), "data: ") != 1 {
				t.Fatalf("expected abort after first write, got %q", out.Body.String())
			}
			if !reflect.DeepEqual(batch, make([]domain.RealtimeEvent, len(batch))) {
				t.Fatal("aborted batch still references payloads")
			}
			// The next queued copy shares the first frame's key. Releasing
			// the processed prefix twice would silently consume its hold.
			if a.retained != int64(realtimeEventBytes(e)) || a.held[eventKey(e)].count != 1 {
				t.Fatal("abort must release only the dequeued batch")
			}
			a.releaseEvent(<-a.channel)
			if got := h.budget.used.Load() - a.base; got != 0 {
				t.Fatalf("abort leaked %d bytes", got)
			}
		})
	}
}

// Both transports held this update at the first lookup. After the first
// leaves, only the second can still enter a fresh read for this event.
func TestProjectDeliveryAfterRelease(t *testing.T) {
	for _, kind := range []string{"release", "disconnect", "overflow"} {
		t.Run(kind, func(t *testing.T) {
			const ws = "delivery-release"
			h := newRealtimeHub()
			srv := &server{realtime: h}
			a, stopA := h.subscribeTransport(ws, "", "", false, h.budget.acquire)
			b, stopB := h.subscribeTransport(ws, "", "", false, h.budget.acquire)
			defer stopB()
			if kind != "disconnect" {
				defer stopA()
			}
			e := domain.RealtimeEvent{ID: "pending", Type: "project.updated", AggregateID: "p"}
			h.publish(ws, e)
			r := scaleRequest(ws, domain.User{})
			estimate := func(want int) {
				t.Helper()
				d, ok := srv.eventDeliveryRequest(r, e).Context().Value(eventDeliveryKey{}).(eventDelivery)
				if !ok || d.viewers != 2 || d.ready != want {
					t.Errorf("projection=%d ready=%d want=2/%d", d.viewers, d.ready, want)
				}
			}
			estimate(2)
			switch kind {
			case "release":
				a.releaseEvent(<-a.channel)
			case "disconnect":
				stopA()
			case "overflow":
				a.collapse(e)
			}
			estimate(1)
			b.releaseEvent(<-b.channel)
			estimate(0)
		})
	}
}

func TestProjectDeliveryDuplicateAndEviction(t *testing.T) {
	const ws = "duplicate"
	h := newRealtimeHub()
	start := h.budget.used.Load()
	sub, stop := h.subscribeTransport(ws, "", "", false, h.budget.acquire)
	defer stop()
	e := domain.RealtimeEvent{ID: "retained", Type: "project.updated", AggregateID: "p"}
	if !sub.push(e) || !sub.push(e) {
		t.Fatal("enqueue failed")
	}
	estimate := func(want int) {
		t.Helper()
		v := h.eventDeliveryViewers(ws, "key", true, eventKey(e))
		if v.total != 1 || v.ready != want {
			t.Fatalf("total=%d ready=%d want=%d", v.total, v.ready, want)
		}
	}
	estimate(1)
	sub.releaseEvent(<-sub.channel)
	estimate(1)
	for i := range eventSourceCacheEntries {
		h.eventDeliveryViewers(ws, string(rune('A'+i)), true)
	}
	estimate(1)
	sub.releaseEvent(<-sub.channel)
	estimate(0)
	if h.budget.used.Load() != start+sub.base {
		t.Fatal("retained after last release")
	}
}

// A release can race the first lookup. Count each hold at most once and
// exclude it from every lookup after its last reference has left.
func TestProjectDeliveryConcurrentRelease(t *testing.T) {
	const ws = "release-race"
	h := newRealtimeHub()
	before := h.budget.used.Load()
	const n = 64
	var subs [n]*realtimeSubscriber
	var stops [n]func()
	for i := range n {
		subs[i], stops[i] = h.subscribeTransport(ws, "", "", false, h.budget.acquire)
	}
	t.Cleanup(func() {
		for _, stop := range stops {
			stop()
		}
		if h.budget.used.Load() != before {
			t.Error("event memory still held")
		}
	})
	e := domain.RealtimeEvent{ID: "concurrent-release", Type: "project.updated", AggregateID: "p"}
	h.publish(ws, e)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, sub := range subs[:n-1] {
		wg.Go(func() { <-start; sub.releaseEvent(<-sub.channel) })
	}
	close(start)
	lookup := func() int {
		v := h.eventDeliveryViewers(ws, "race", true, eventKey(e))
		if v.total != n || v.ready < 0 || v.ready > n {
			t.Fatalf("total=%d ready=%d", v.total, v.ready)
		}
		return v.ready
	}
	first := lookup()
	wg.Wait()
	if first < 1 || lookup() != 1 {
		t.Fatalf("first=%d final=%d", first, lookup())
	}
	last := subs[n-1]
	last.releaseEvent(<-last.channel)
	if lookup() != 0 {
		t.Fatal("last hold survived release")
	}
}
