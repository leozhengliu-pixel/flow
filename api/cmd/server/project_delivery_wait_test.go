package main

import (
	"context"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectDeliveryWaiters(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{{"both", 2}, {"joined-late", 1}, {"finished", 1}, {"handshaking", 1}, {"closed", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRealtimeHub()
			srv := &server{realtime: h}
			const ws = "waiters"
			first, stopFirst := h.subscribeTransport(ws, "", "", false, h.budget.acquire)
			defer stopFirst()
			event := domain.RealtimeEvent{ID: "delivered", Type: "project.updated", AggregateID: "project-waiters"}
			if tc.name == "joined-late" {
				h.publish(ws, event)
			}
			second, stopSecond := h.subscribeLockedMode(ws, "", "", "", true, tc.name == "handshaking", h.budget.acquire)
			if tc.name == "closed" {
				stopSecond()
			} else {
				defer stopSecond()
			}
			if tc.name != "joined-late" {
				h.publish(ws, event)
			}
			if tc.name == "finished" {
				second.releaseEvent(<-second.channel)
			}
			current := <-first.channel
			defer first.releaseEvent(current)
			if current.ID != event.ID {
				t.Fatal("unexpected first event")
			}
			r := scaleRequest(ws, domain.User{})
			request := srv.eventDeliveryRequest(r, current)
			d, ok := request.Context().Value(eventDeliveryKey{}).(eventDelivery)
			total := 2
			if tc.name == "closed" {
				total = 1
			}
			if !ok || d.viewers != total || d.ready != tc.want {
				t.Errorf("viewers=%d ready=%d want %d/%d", d.viewers, d.ready, total, tc.want)
			}
			replay := r.WithContext(context.WithValue(r.Context(), eventDeliverySuppressKey{}, true))
			if srv.eventDeliveryRequest(replay, current) != replay {
				t.Fatal("replay joined the live batch")
			}
			if tc.name == "both" || tc.name == "handshaking" {
				got := <-second.channel
				if got.ID != event.ID {
					t.Fatal("lost queued event")
				}
				second.releaseEvent(got)
			}
		})
	}
}
