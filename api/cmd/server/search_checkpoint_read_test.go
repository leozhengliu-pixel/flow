package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"github.com/alicebob/miniredis/v2"
)

func TestSearchSnapshotCheckpoint(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc, receipt := f.seed(t, "Checkpoint lookup")
	config := f.db.config
	config.MaxOpenConns = 1
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: f.db.key, ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir(), realtime: newRealtimeHub()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)
	run := func(extra string, status, dispatches int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.address+"/api/search?q=checkpoint&types=document"+extra, nil)
		req.Header.Set("X-Workspace-Key", f.db.key)
		for _, cookie := range f.owner.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		mux := http.NewServeMux()
		calls := 0
		mux.HandleFunc("GET /api/search", func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
			if !pinned || (r.Context().Value(searchCheckpointAttemptKey{}) != nil) != (calls == 2) {
				t.Fatalf("unexpected snapshot on dispatch %d", calls)
			}
			peer.searchWorkspace(w, r)
		})
		before := peer.store.MetadataWorkUsedForTesting()
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		if w.Code != status || calls != dispatches {
			t.Fatalf("status=%d attempts=%d", w.Code, calls)
		}
		// This test peer has no background sweeper. Expire only the cache
		// reference installed during checkpoint folding before checking leases.
		peer.documentSnapshots.releaseIdle(time.Now().Add(2 * time.Minute))
		if after := peer.store.MetadataWorkUsedForTesting(); after != before {
			t.Fatalf("metadata work %d -> %d", before, after)
		}
	}
	run("&createdAfter=invalid", http.StatusBadRequest, 1)
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || head.Receipt != receipt.Receipt {
		t.Fatalf("invalid search affected checkpoint: %v", err)
	}
	run("", http.StatusOK, 2)
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || head.Receipt != "" {
		t.Fatalf("search did not fold checkpoint: %v", err)
	}
	history, err := f.db.repo.SearchHistory(t.Context(), f.db.workspaceID, f.db.users[0].ID, 8)
	if err != nil || len(history) != 1 || history[0].UseCount != 1 {
		t.Fatalf("expected one search history entry, count=%d err=%v", len(history), err)
	}
}
