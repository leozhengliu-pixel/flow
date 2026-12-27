package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/store"
	"github.com/alicebob/miniredis/v2"
)

func TestSearchSnapshotCheckpoint(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc, receipt := f.seed(t, "Checkpoint lookup")
	peer := newSearchCheckpointPeer(t, f)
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

func newSearchCheckpointPeer(t *testing.T, f *checkpointHTTPFixture) *server {
	t.Helper()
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
	return peer
}

func TestSemanticSearchCheckpointDuringPeerLag(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "fold", true: "replacement"}[reuse], func(t *testing.T) {
			f := newCheckpointHTTPFixture(t)
			original := f.db.bootstrap(t)
			peer := newSearchCheckpointPeer(t, f)
			doc, _ := f.seed(t, "Checkpoint orchard")
			holdBrowserInstall(t, peer, f.db.key)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			moved := false
			// The continuation lookup is after the fold and before redispatch.
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(sql string, args []any) {
				if !reuse || moved || !strings.Contains(sql, "SELECT document_id FROM document_checkpoints") || len(args) != 2 || args[1] != doc.ID {
					return
				}
				moved = true
				renamed := original.Workspace
				renamed.URLKey += "-moved"
				if _, err := f.db.repo.UpdateWorkspace(workspaceFixtureContext(t.Context()), f.db.key, renamed); err != nil {
					t.Fatal(err)
				}
				f.db.workspaces[0] = renamed.URLKey
				replacement, err := f.db.repo.CreateWorkspace(store.ContextWithActor(t.Context(), original.Viewer), "Replacement", f.db.key, "us")
				if err != nil {
					t.Fatal(err)
				}
				f.db.workspaces = append(f.db.workspaces, f.db.key)
				if replacement.Workspace.ID == original.Workspace.ID {
					t.Fatal("same workspace after replacement")
				}
			})
			const path = "/api/search/semantic"
			req := httptest.NewRequestWithContext(ctx, "GET", f.address+path+"?q=orchard&sort=title&includeArchived=true&limit=40&types=document", nil)
			req.Header.Set("X-Workspace-Key", f.db.key)
			for _, cookie := range f.owner.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			mux := http.NewServeMux()
			calls := 0
			mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Context().Value(issueReadSnapshotKey{}) == nil || (calls == 2) != (r.Context().Value(searchCheckpointAttemptKey{}) != nil) {
					t.Fatal("unexpected search snapshot")
				}
				peer.semanticSearch(w, r)
			})
			w := httptest.NewRecorder()
			peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
			if reuse {
				if !moved || calls != 1 || w.Code != 403 || strings.Contains(w.Body.String(), "results") {
					t.Fatalf("moved %t, status %d, dispatches %d", moved, w.Code, calls)
				}
			} else if calls != 2 || w.Code != 200 || !strings.Contains(w.Body.String(), doc.ID) {
				t.Fatalf("status %d, dispatches %d", w.Code, calls)
			}
			key := f.db.workspaces[0]
			if head, err := f.db.repo.DocumentCheckpoint(t.Context(), key, doc.ID); err != nil || head.Receipt != "" {
				t.Fatalf("pending checkpoint: %v", err)
			}
		})
	}
}
