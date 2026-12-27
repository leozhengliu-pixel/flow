package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestRealtimeRegistrationViewers(t *testing.T) {
	h := newRealtimeHub()
	_, stopLive := h.subscribe("ws")
	defer stopLive()
	check := func(id string, ready int) {
		t.Helper()
		got := h.eventDeliveryViewers("ws", id, true)
		if got.total != 2 || got.ready != ready {
			t.Errorf("%s got total=%d ready=%d want 2/%d", id, got.total, got.ready, ready)
		}
	}
	sub, stop, _, err := h.subscribeWithHead("ws", "", "", "", false, false, h.budget.acquire, func() (int64, error) {
		check("during-head", 1)
		h.publish("ws", domain.RealtimeEvent{ID: "new", Type: "project.updated", Seq: 2})
		return 1, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if len(sub.channel) != 1 {
		t.Fatal("handshake must buffer live writes")
	}
	check("during-replay", 1)
	sub.beginLiveDelivery()
	check("live", 2)
	check("during-head", 1)
}

func TestRealtimeRegistrationProjectJournal(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
			url := f.host.URL + "/api/projects"
			project := authRequest[domain.Project](t, f.admin, http.MethodPost, url, map[string]any{"name": "Subscription", "teamIds": []string{f.data.Teams[0].ID}}, ws, http.StatusCreated)
			sub, stop, cursor, err := f.service.realtime.subscribeWithHead(ws, "", "", "", false, true, f.service.realtime.budget.acquire, func() (int64, error) {
				head, err := repo.RecordJournalHead(t.Context(), id)
				if err != nil {
					return 0, err
				}
				authRequest[domain.Project](t, f.admin, http.MethodPatch, url+"/"+project.ID, map[string]string{"summary": "During handshake"}, ws, http.StatusOK)
				return strconv.ParseInt(head, 10, 64)
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			r := scaleRequest(ws, f.data.Viewer)
			r.Header.Set("X-Flow-Sync", "summary")
			r = f.service.attachSyncStream(r, id, cursor)
			state := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream)
			sub.beginLiveDelivery()
			var wake domain.RealtimeEvent
			for len(sub.channel) > 0 {
				e := <-sub.channel
				if e.Type == "project.updated" && e.AggregateID == project.ID {
					wake = e
					break
				}
				sub.releaseEvent(e)
			}
			if wake.ID == "" {
				t.Fatal("real project update did not wake subscriber")
			}
			w := httptest.NewRecorder()
			if !f.service.writeRealtimeBatch(w, r, sub, []domain.RealtimeEvent{wake}, false, 0) {
				t.Fatal("replay stopped")
			}
			head, err := repo.RecordJournalHead(t.Context(), id)
			if err != nil || state.cursor <= cursor || strconv.FormatInt(state.cursor, 10) != head || !strings.Contains(w.Body.String(), "sync.delta") || !strings.Contains(w.Body.String(), "projects") {
				t.Fatalf("no project delta cursor=%d got=%d want=%s err=%v body=%s", cursor, state.cursor, head, err, w.Body)
			}
			w = httptest.NewRecorder()
			if !f.service.writeSyncV2Batch(w, r, state, []domain.RealtimeEvent{wake}) || w.Body.Len() != 0 || strconv.FormatInt(state.cursor, 10) != head {
				t.Fatal("duplicate wake advanced or repeated the journal delivery")
			}
		})
	}
}
