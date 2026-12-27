package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type currentAuditFixture struct {
	db           *scaleDatabase
	worker, peer *server
	now          time.Time
	url          string
	requests     chan string
	pause        chan struct{}
}

func newCurrentAuditFixture(t *testing.T, count int) *currentAuditFixture {
	t.Helper()
	enableConnectorSecrets(t)
	db := newScaleDatabase(t)
	f := &currentAuditFixture{now: time.Now().UTC().Add(time.Hour), requests: make(chan string, 64), pause: make(chan struct{})}
	var first atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wait := first.CompareAndSwap(false, true)
		f.requests <- r.URL.Path + "/" + strings.TrimPrefix(r.Header.Get("X-Flow-Delivery"), db.key+"-")
		if wait {
			select {
			case <-f.pause:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(target.Close)
	f.url = target.URL
	f.db, f.worker = seedSettingsCollections(t, db, func(data *domain.Bootstrap) {
		data.Webhooks = []domain.Webhook{{ID: data.Workspace.ID, URL: target.URL + "/old", AuditLog: true, Enabled: true, AuditCursorAt: &f.now}}
	})
	if err := db.repo.SetAuditStreamSecret(t.Context(), db.key, db.workspaceID, db.key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.repo.DeleteAuditStreamSecret(context.Background(), db.workspaceID); err != nil {
			t.Error(err)
		}
	})
	f.peer = &server{store: openScaleServerTestStore(t, f.db.config), authDisabled: true}
	for _, suffix := range []string{"one", "two", "three"}[:count] {
		entry := domain.AuditLogEntry{ID: f.db.key + "-" + suffix, Actor: f.db.users[0], Action: "updated", ResourceType: "loop", CreatedAt: f.now.Add(time.Second)}
		if err := f.db.repo.AppendAuditEntries(t.Context(), f.db.workspaceID, entry); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *currentAuditFixture) edit(t *testing.T, change func(*domain.Webhook)) {
	t.Helper()
	if err := f.peer.store.MutateWorkspaceScoped(t.Context(), f.db.key, "webhook.updated", "audit_log_stream", nil, auditStreamScope(), func(data *domain.Bootstrap) error {
		change(&data.Webhooks[auditStreamWebhook(data)])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *currentAuditFixture) check(t *testing.T, cursor string, paths ...string) {
	t.Helper()
	if len(f.requests) != len(paths) {
		t.Fatalf("got %d requests, want %d", len(f.requests), len(paths))
	}
	for _, path := range paths {
		if got := <-f.requests; got != path {
			t.Fatalf("got %q, want %q", got, path)
		}
	}
	hook, err := f.db.repo.WebhookForDelivery(t.Context(), f.db.key, f.db.workspaceID)
	if cursor != "" {
		cursor = f.db.key + "-" + cursor
	}
	if err != nil || hook.AuditCursorID != cursor || (hook.AuditCursorSeq == 0) != (cursor == "") || hook.DeliveryAttempts != 0 {
		t.Fatalf("stored cursor %q seq %d attempts %d, want %q: %v", hook.AuditCursorID, hook.AuditCursorSeq, hook.DeliveryAttempts, cursor, err)
	}
}

func TestAuditStreamCurrentPeerSettings(t *testing.T) {
	for _, change := range []string{"stop", "url", "secret"} {
		t.Run(change, func(t *testing.T) {
			f := newCurrentAuditFixture(t, 1)
			close(f.pause)
			f.edit(t, func(h *domain.Webhook) {
				switch change {
				case "stop":
					h.Enabled = false
				case "url":
					h.URL = f.url + "/new"
				case "secret":
					h.SecretPrefix = "updated"
				}
			})
			f.worker.streamAuditLog(t.Context(), f.db.key, f.now)
			f.check(t, "")
			if change == "url" {
				f.worker.streamAuditLog(t.Context(), f.db.key, f.now)
				f.check(t, "one", "/new/one")
			}
		})
	}
}

func (f *currentAuditFixture) duringFirst(t *testing.T, change func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.worker.streamAuditLog(t.Context(), f.db.key, f.now)
	}()
	select {
	case got := <-f.requests:
		defer func() { close(f.pause); <-done }()
		if got != "/old/one" {
			t.Fatalf("unexpected first request %q", got)
		}
		change()
	case <-done:
		t.Fatal("first request did not start")
	}
}

func (f *currentAuditFixture) refresh(t *testing.T) {
	t.Helper()
	if err := f.worker.store.RefreshMetadataRecord(t.Context(), f.db.key, "webhooks", f.db.workspaceID); err != nil {
		t.Fatal(err)
	}
}

func TestAuditStreamCurrentDuringBatch(t *testing.T) {
	for _, change := range []string{"url", "url-refreshed", "rename"} {
		t.Run(change, func(t *testing.T) {
			f := newCurrentAuditFixture(t, 3)
			f.duringFirst(t, func() {
				f.edit(t, func(h *domain.Webhook) {
					if change == "rename" {
						h.Name = "Renamed"
					} else {
						h.URL = f.url + "/new"
					}
				})
				if change == "url-refreshed" {
					f.refresh(t)
				}
			})
			if change == "rename" {
				f.check(t, "three", "/old/two", "/old/three")
				hook, err := f.peer.store.WebhookForDelivery(t.Context(), f.db.key, f.db.workspaceID)
				if err != nil || hook.Name != "Renamed" {
					t.Fatalf("stored name %q, want Renamed: %v", hook.Name, err)
				}
				f.worker.streamAuditLog(t.Context(), f.db.key, f.now)
				f.check(t, "three")
				return
			}
			f.check(t, "one")
			f.worker.streamAuditLog(t.Context(), f.db.key, f.now)
			f.check(t, "three", "/new/two", "/new/three")
		})
	}
}

func TestAuditStreamCurrentCursor(t *testing.T) {
	t.Run("already saved", func(t *testing.T) {
		f := newCurrentAuditFixture(t, 1)
		var saves atomic.Int32
		f.worker.store.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
			if e.Type == "webhook.audit_stream_progress" {
				saves.Add(1)
			}
		})
		defer f.worker.store.SetRealtimeSink(nil)
		f.duringFirst(t, func() {
			f.peer.streamAuditLog(t.Context(), f.db.key, f.now)
			f.refresh(t)
		})
		f.check(t, "one", "/old/one")
		if saves.Load() != 0 {
			t.Fatal("worker saved the peer's cursor again")
		}
	})
	t.Run("peer ahead", func(t *testing.T) {
		f := newCurrentAuditFixture(t, 3)
		f.duringFirst(t, func() {
			f.peer.streamAuditLog(t.Context(), f.db.key, f.now)
		})
		f.check(t, "three", "/old/one", "/old/two", "/old/three")
		f.worker.streamAuditLog(t.Context(), f.db.key, f.now)
		f.check(t, "three")
	})
}

func TestAuditStreamCurrentReadFailure(t *testing.T) {
	f := newCurrentAuditFixture(t, 3)
	close(f.pause)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM workspace_metadata_records") && strings.Contains(query, "field='webhooks'") {
			reads++
			if reads == 2 {
				cancel()
			}
		}
	})
	f.worker.streamAuditLog(ctx, f.db.key, f.now)
	if reads != 2 {
		t.Fatalf("got %d webhook point reads, want 2", reads)
	}
	f.check(t, "one", "/old/one")
	f.worker.streamAuditLog(t.Context(), f.db.key, f.now)
	f.check(t, "three", "/old/two", "/old/three")
}
