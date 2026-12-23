package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"github.com/alicebob/miniredis/v2"
)

// This fixture also runs on the parent revision. Any attempt to wait for
// installation observes a failed reload before the handler is dispatched.
func TestDirectoriesDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := setupPolicyDifferential(t, writer)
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
	config.MaxOpenConns = 1
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)

	prefix := idgen.New("directory-peer-")
	private, _ := seedPublicDirectory(t, f, prefix)
	member, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Directory member", prefix+"@example.test", "member", f.public)
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.directory_lag", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels,
			domain.IssueLabel{ID: prefix + "label", Scope: "workspace", Name: "Directory label", ResourceType: "issue"},
			domain.IssueLabel{ID: prefix + "hidden", Scope: private, Name: "Restricted label", ResourceType: "issue"})
		data.Initiatives = append(data.Initiatives, domain.Initiative{
			ID: prefix + "initiative", Name: "Directory initiative", LeadTeamID: f.public, Creator: data.Viewer,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: done, err: errors.New("directory install unavailable")}}
	peer.workspaceVersions.mu.Unlock()
	behind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("expected a lagging replica, current=%t err=%v", state.Current, err)
		}
	}
	behind()
	gate := newMetadataReadGate(1, 0, 50*time.Millisecond, 0)
	handlers := map[string]http.HandlerFunc{
		"teams": peer.listTeamsConnection, "users": peer.listUsersConnection, "workflow-states": peer.listWorkflowStatesConnection,
		"labels": peer.listWorkspaceLabels, "issue-labels": peer.listIssueLabelsConnection, "initiatives": peer.listInitiativesConnection,
	}
	get := func(t *testing.T, path string, client *http.Client, token string, attempts int, during func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/"+path+"?first=100", nil)
		req.Header.Set("X-Workspace-Key", workspace)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else {
			for _, cookie := range client.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
		}
		calls := 0
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/"+path, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if _, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !pinned {
				t.Fatal("directory request had no authorization snapshot")
			}
			if calls == 1 && during != nil {
				during(r)
			}
			handlers[path](w, r)
		})
		w := httptest.NewRecorder()
		gate.holdProjections(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux))).ServeHTTP(w, req)
		if len(gate.slots) != 0 {
			t.Fatalf("route=%s retained projection admission", path)
		}
		if calls != attempts {
			t.Fatalf("route=%s dispatches=%d expected=%d status=%d", path, calls, attempts, w.Code)
		}
		return w
	}
	for _, spec := range []struct{ route, want, hidden string }{
		{"teams", "Public directory team", private},
		{"users", user.ID, ""},
		{"workflow-states", prefix + "0-started", prefix + "1-started"},
		{"issue-labels", prefix + "label", prefix + "hidden"},
		{"labels", prefix + "label", prefix + "hidden"},
		{"initiatives", prefix + "initiative", ""},
	} {
		t.Run(spec.route, func(t *testing.T) {
			// An admin can list private team settings without joining.
			// Test the private label boundary with a regular member.
			client := f.admin
			if spec.route == "issue-labels" {
				client = member
			}
			got := get(t, spec.route, client, "", 1, nil)
			if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), spec.want) || spec.hidden != "" && strings.Contains(got.Body.String(), spec.hidden) {
				t.Fatalf("route=%s missing visible or included private record, status=%d", spec.route, got.Code)
			}
		})
	}
	if t.Failed() {
		return
	}
	if page := get(t, "teams", nil, selected, 1, nil); page.Code != http.StatusOK || !strings.Contains(page.Body.String(), f.public) || strings.Contains(page.Body.String(), private) {
		t.Fatalf("selected team scope status=%d", page.Code)
	}
	// The peer writes the key's last use in the background. A membership change
	// that has only read so far cannot start to write meanwhile on SQLite.
	if err := peer.store.DrainCredentialActivity(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, private, user.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	if page := get(t, "issue-labels", member, "", 1, nil); page.Code != http.StatusOK || !strings.Contains(page.Body.String(), prefix+"hidden") {
		t.Fatalf("private grant missing before revocation, status=%d", page.Code)
	}
	revoked := get(t, "issue-labels", member, "", 2, func(*http.Request) {
		if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, private, user.ID, "member", false); err != nil {
			t.Fatal(err)
		}
	})
	if revoked.Code != http.StatusOK || strings.Contains(revoked.Body.String(), prefix+"hidden") || !strings.Contains(revoked.Body.String(), prefix+"label") {
		t.Fatalf("incorrect page after revocation, status=%d", revoked.Code)
	}
	denied := get(t, "users", member, "", 1, func(r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
	})
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), user.ID) {
		t.Fatalf("revoked session status=%d", denied.Code)
	}
	behind()
}
