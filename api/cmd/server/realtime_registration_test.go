package main

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestRealtimeRegistrationWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary bool
	}{{"events", false}, {"summary", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRealtimeHub()
			// The head query has selected its result, then a writer commits
			// and publishes before that result returns to the stream.
			sub, stop, head, err := h.subscribeWithHead("ws", "", "", "", false, tc.summary, h.budget.acquire, func() (int64, error) {
				h.publish("ws", domain.RealtimeEvent{ID: "only", Type: "project.updated", Seq: 42})
				return 41, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			if head != 41 {
				t.Fatalf("unexpected initial head %d", head)
			}
			select {
			case event, ok := <-sub.channel:
				if !ok || event.ID != "only" {
					t.Fatalf("missing wakeup, got %+v", event)
				}
				sub.releaseEvent(event)
			default:
				t.Fatal("publication after the captured head was lost before registration")
			}
		})
	}
}

func TestRealtimeRegistrationCleanup(t *testing.T) {
	h := newRealtimeHub()
	failure := errors.New("head unavailable")
	_, _, _, err := h.subscribeWithHead("ws", "", "", "", false, true, h.budget.acquire, func() (int64, error) {
		h.publish("ws", domain.RealtimeEvent{ID: "first", Type: "project.updated", Seq: 2})
		return 0, failure
	})
	if !errors.Is(err, failure) || len(h.subscribers) != 0 || h.budget.used.Load() != 0 {
		t.Fatalf("err=%v subscriptions=%d budget=%d", err, len(h.subscribers), h.budget.used.Load())
	}
}

func TestRealtimeRegistrationFull(t *testing.T) {
	h := newRealtimeHub()
	h.budget.limit = 1
	_, _, _, err := h.subscribeWithHead("ws", "", "", "", false, false, h.budget.acquire, func() (int64, error) {
		t.Fatal("read head without a usable subscription")
		return 0, nil
	})
	if err == nil || len(h.subscribers) != 0 || h.budget.used.Load() != 0 {
		t.Fatalf("err=%v subscriptions=%d budget=%d", err, len(h.subscribers), h.budget.used.Load())
	}
}

func TestRealtimeRegistrationOverflow(t *testing.T) {
	h := newRealtimeHub()
	sub, stop, _, err := h.subscribeWithHead("ws", "", "", "", false, true, h.budget.acquire, func() (int64, error) {
		h.publish("ws", domain.RealtimeEvent{ID: "large", Type: "project.updated", Payload: make([]byte, 33<<10)})
		return 1, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case event := <-sub.channel:
		if event.Type != "workspace.resync_required" {
			t.Fatal(event.Type)
		}
		sub.releaseEvent(event)
	default:
		t.Fatal("no resync marker on overflow")
	}
}
