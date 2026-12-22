package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestRouteReadModeProjectDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	open := func() *store.SQLiteStore {
		t.Helper()
		repo, err := store.OpenDatabaseContext(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}
	writer := open()
	f := resourceAccessScaleFixture(t, writer)
	workspace := f.data.Workspace.URLKey
	team := f.data.Teams[0].ID
	other := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams",
		map[string]any{"name": "Other team", "key": "RONE"}, "", http.StatusCreated)
	create := func(name, team string) domain.Project {
		t.Helper()
		return authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
			map[string]any{"name": name, "teamIds": []string{team}}, workspace, http.StatusCreated)
	}
	visible := create("Routing witness A", team)
	hidden := create("Other team's project", other.ID)
	selected := scaleKey(t, f, []string{"read"}, []string{team})

	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: workspace, ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: open(), coordinator: coordinator, uploadPath: t.TempDir()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)

	has := func(items []domain.Project, id string) bool {
		return slices.ContainsFunc(items, func(project domain.Project) bool { return project.ID == id })
	}
	list := func(query, token string, wantPin bool, wantAttempts int, afterAuth func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		mux := http.NewServeMux()
		attempts := 0
		mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if pinnedProjectList(r) != wantPin {
				t.Fatalf("project query %q snapshot=%t, want %t", query, !wantPin, wantPin)
			}
			if afterAuth != nil {
				afterAuth(r)
			}
			connectionOr(peer.listProjectRecords, peer.listProjectsConnection)(w, r)
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, f.host.URL+"/api/projects"+query, nil)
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
		if attempts != wantAttempts {
			t.Fatalf("project query %q dispatched %d times, want %d, status %d", query, attempts, wantAttempts, w.Code)
		}
		return w
	}
	current := decodeRecorder[store.ProjectRecordPage](t, list("", "", true, 1, nil), http.StatusOK)
	if !has(current.Items, visible.ID) || !has(current.Items, hidden.ID) {
		t.Fatal("unrestricted record page missing an accessible project")
	}
	conn := decodeRecorder[connection[domain.Project]](t, list("?first=1", "", false, 1, nil), http.StatusOK)
	if len(conn.Nodes) != 1 {
		t.Fatalf("connection returned %d nodes", len(conn.Nodes))
	}
	restricted := decodeRecorder[store.ProjectRecordPage](t, list("", selected, false, 1, nil), http.StatusOK)
	if !has(restricted.Items, visible.ID) || has(restricted.Items, hidden.ID) {
		t.Fatal("selected credential lost its team scope")
	}

	// Hold the reload open. Both pages must see the peer commit even
	// though this server cannot install anything from the writer.
	committed := create("Routing witness B", team)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{})
	defer close(blocked)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: blocked}}
	peer.workspaceVersions.mu.Unlock()
	assertBehind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("expected lagging peer, current=%t err=%v", state.Current, err)
		}
	}
	assertBehind()
	const query = "?limit=1&q=Routing+witness&includeTotal=true"
	first := decodeRecorder[store.ProjectRecordPage](t, list(query, "", true, 1, nil), http.StatusOK)
	if len(first.Items) != 1 || !first.HasMore || first.NextCursor == "" || first.Total != 2 {
		t.Fatal("first page did not include both commits in its count and cursor")
	}
	second := decodeRecorder[store.ProjectRecordPage](t, list(query+"&cursor="+url.QueryEscape(first.NextCursor), "", true, 1, nil), http.StatusOK)
	both := append(first.Items, second.Items...)
	if len(second.Items) != 1 || second.HasMore || !has(both, visible.ID) || !has(both, committed.ID) {
		t.Fatal("cursor lost or repeated a project across the two pages")
	}
	// A name edit changes the data but leaves authorization intact. The
	// snapshot must retain the old name until the next request.
	const renamed = "Routing witness renamed"
	during := decodeRecorder[store.ProjectRecordPage](t, list("", "", true, 1, func(*http.Request) {
		authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+committed.ID,
			map[string]string{"name": renamed}, workspace, http.StatusOK)
	}), http.StatusOK)
	after := decodeRecorder[store.ProjectRecordPage](t, list("", "", true, 1, nil), http.StatusOK)
	nameIs := func(items []domain.Project, name string) bool {
		return slices.ContainsFunc(items, func(project domain.Project) bool {
			return project.ID == committed.ID && project.Name == name
		})
	}
	if !nameIs(during.Items, committed.Name) || !nameIs(after.Items, renamed) {
		t.Fatal("authorization and page did not use one request snapshot")
	}

	// Adding a project changes the authorized set. Discard the first
	// attempt and deliver only the page read after reauthorization.
	var added domain.Project
	retried := decodeRecorder[store.ProjectRecordPage](t, list("", "", true, 2, func(*http.Request) {
		if added.ID == "" {
			added = create("New authorized project", team)
		}
	}), http.StatusOK)
	if added.ID == "" || !has(retried.Items, added.ID) {
		t.Fatal("retried response missed the authorized project")
	}

	denied := list(query, "", true, 1, func(r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
	})
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), "Routing witness") {
		t.Fatalf("delivered a revoked session's page, status %d", denied.Code)
	}
	assertBehind()
}
