package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
)

// This test can run unchanged before the routing change. A failed install
// makes any dependency on workspace freshness fail before dispatch.
func TestProjectProgressHistoryDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := issueBootstrapRoutesSeed(t, writer)
	workspace := f.data.Workspace.URLKey
	selected := scaleKey(t, f.scalePlatformFixture, []string{"read"}, []string{f.public})
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: workspace, ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)

	date := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	points := []domain.ProjectProgressHistoryPoint{{Date: date, Value: 3}, {Date: date.AddDate(0, 0, 7), Value: 4}}
	const moved = "progress-history-moved"
	var private []string
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.progress_lag", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			p := &data.Projects[i]
			if p.ID == "m2-unrelated" {
				private = append([]string(nil), p.TeamIDs...)
			}
			switch p.ID {
			case f.project, "m2-unrelated":
				p.ProgressHistory = points
				p.Progress = 0.5
			}
		}
		data.Projects = append(data.Projects, domain.Project{ID: moved, Name: "Progress moved", TeamIDs: []string{f.public}, ProgressHistory: points})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(private) == 0 {
		t.Fatal("fixture has no private team")
	}
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: done, err: errors.New("peer installation unavailable")}}
	peer.workspaceVersions.mu.Unlock()
	behind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("expected lagging replica, current=%t err=%v", state.Current, err)
		}
	}
	behind()
	get := func(id, query, token string, attempts int, afterAuth func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		mux := http.NewServeMux()
		dispatches := 0
		mux.HandleFunc("GET /api/projects/{id}/progress-history", func(w http.ResponseWriter, r *http.Request) {
			dispatches++
			if afterAuth != nil && dispatches == 1 {
				afterAuth(r)
			}
			peer.getProjectProgressHistory(w, r)
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, f.host.URL+"/api/projects/"+id+"/progress-history?"+query, nil)
		req.Header.Set("X-Workspace-Key", workspace)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else {
			for _, cookie := range f.admin.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
		}
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		if dispatches != attempts {
			t.Fatalf("dispatches=%d status=%d", dispatches, w.Code)
		}
		return w
	}
	newest := get(f.project, "limit=1", "", 1, nil)
	first := decodeRecorder[domain.ProjectProgressHistory](t, newest, http.StatusOK)
	if len(first.ProgressHistory) != 1 || first.ProgressHistory[0] != points[1] || first.Before != "2026-11-08" || newest.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("newest page: %+v", first)
	}
	second := decodeRecorder[domain.ProjectProgressHistory](t, get(f.project, "limit=1&before="+first.Before, selected, 1, nil), http.StatusOK)
	if len(second.ProgressHistory) != 1 || second.ProgressHistory[0] != points[0] {
		t.Fatalf("selected page: %+v", second)
	}
	if w := get("m2-unrelated", "", "", 1, nil); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "progressHistory") {
		t.Fatalf("private project status=%d", w.Code)
	}
	// The original snapshot still contains the public project. Discard its
	// page and authorize against the new team assignment before delivery.
	retried := get(moved, "", "", 2, func(*http.Request) {
		if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.progress_moved", "", nil, func(data *domain.Bootstrap) error {
			for i := range data.Projects {
				if data.Projects[i].ID == moved {
					data.Projects[i].TeamIDs = private
					return nil
				}
			}
			return errors.New("missing project")
		}); err != nil {
			t.Fatal(err)
		}
	})
	if retried.Code != http.StatusNotFound || strings.Contains(retried.Body.String(), "progressHistory") {
		t.Fatalf("moved project status=%d", retried.Code)
	}
	denied := get(f.project, "", "", 1, func(r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
	})
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), "progressHistory") {
		t.Fatalf("revoked session status=%d", denied.Code)
	}
	behind()
}
