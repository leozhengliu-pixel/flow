package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// A session user can list application principals even when the caller itself
// is not an application. The roster must not decorate those rows using the
// replica's older public-team grants.
func TestDirectoryAppMemberDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := setupPolicyDifferential(t, writer)
	workspace, home := f.data.Workspace.URLKey, f.data.Teams[0].ID
	installed, err := writer.InstallApplication(store.ContextWithActor(t.Context(), f.data.Viewer), workspace, domain.ApplicationInstallation{
		ClientID: idgen.New("directory-client-"), Name: "Directory app", InstalledBy: f.data.Viewer.ID,
		Active: true, AllPublicTeams: true, Scopes: []string{"read"},
	}, idgen.New("directory-test-"))
	if err != nil {
		t.Fatal(err)
	}
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{workspace, installed.UserID})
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
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/users", func(w http.ResponseWriter, r *http.Request) {
		if _, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !pinned {
			t.Fatal("directory request missing its authorization snapshot")
		}
		peer.listUsersConnection(w, r)
	})
	roster := func(query string, public bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/users?first=100"+query, nil)
		req.Header.Set("X-Workspace-Key", workspace)
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		var page struct{ Nodes []domain.User }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("user directory failed, status=%d", w.Code)
		}
		for _, user := range page.Nodes {
			if user.ID != installed.UserID {
				continue
			}
			if !user.App || !user.Active || len(user.AppScopes) != 0 || !slices.Contains(user.AppTeamIDs, home) {
				t.Fatal("app identity, scopes or unaffected team changed")
			}
			if slices.Contains(user.AppTeamIDs, f.public) != public {
				t.Fatalf("stale application membership in user directory, expected public=%t", public)
			}
			return
		}
		t.Fatal("application member missing from roster")
	}
	roster("", true)
	if err := writer.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "teams", "teamSettings"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			if data.Teams[i].ID == f.public {
				data.Teams[i].Private = true
				settings := data.TeamSettings[f.public]
				settings.Access = "private"
				data.TeamSettings[f.public] = settings
				return nil
			}
		}
		return errors.New("missing public team")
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
	roster("", false)
	roster("&includeDisabled=true", false)
	if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
		t.Fatalf("expected lagging replica, current=%t err=%v", state.Current, err)
	}
}
