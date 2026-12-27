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
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func projectDetailPeer(t *testing.T, config store.DatabaseConfig, workspace string) *server {
	t.Helper()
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
	return peer
}

func TestInstalledProjectRetryBudget(t *testing.T) {
	f := newEpochMoveFixture(t)
	reader, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Project reader", "project-retry-"+f.workspace+"@example.test", "member", "scope-public")
	const path = "/api/projects/scope-hidden-project"
	if w := resourceAccessScaleRead(t, f.scalePlatformFixture, reader, "", http.MethodGet, path, f.workspace); w.Code != http.StatusForbidden {
		t.Fatalf("initial access returned %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, f.host.URL+path, nil)
	r.Header.Set("X-Workspace-Key", f.workspace)
	for _, cookie := range reader.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	checks, deliveryChecks, deliveries := 0, 0, 0
	r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
		if !replyAccessStamp(query) {
			return
		}
		if deliveries > 0 {
			deliveryChecks++
			return
		}
		checks++
		if checks == 2 {
			// The live check of the initial denial must repeat preparation.
			if err := f.repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", user.ID, "member", true); err != nil {
				t.Fatal(err)
			}
		}
	}))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		deliveries++
		f.changeOtherAccess(t)
		f.service.getProjectRecord(w, r)
	})
	w := serveWorkspaceReadRetry(f.service, mux, r)
	if deliveries != 1 || checks < 3 || deliveryChecks != 1 || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("deliveries=%d checks=%d+%d status=%d", deliveries, checks, deliveryChecks, w.Code)
	}
}

func TestProjectDetailDuringPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := issueBootstrapRoutesSeed(t, writer)
	workspace := f.data.Workspace.URLKey
	peer := projectDetailPeer(t, config, workspace)

	edit := func(private bool) {
		t.Helper()
		err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_detail", "", nil, func(data *domain.Bootstrap) error {
			var target, hidden *domain.Project
			for i := range data.Projects {
				switch data.Projects[i].ID {
				case f.project:
					target = &data.Projects[i]
				case "m2-unrelated":
					hidden = &data.Projects[i]
				}
			}
			if target == nil || hidden == nil {
				return errors.New("missing fixture project")
			}
			target.Name = "Latest peer edit"
			target.TeamIDs = []string{f.public}
			if private {
				target.TeamIDs = hidden.TeamIDs
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
			t.Fatal(err)
		}
	}
	edit(false)
	blocked := make(chan struct{})
	timer := time.AfterFunc(4*time.Second, func() { close(blocked) })
	defer timer.Stop()
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: blocked}}
	peer.workspaceVersions.mu.Unlock()
	mux := http.NewServeMux()
	dispatches := 0
	mux.HandleFunc("GET /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		dispatches++
		if r.Context().Value(issueReadSnapshotKey{}) == nil {
			t.Error("detail has no authorization snapshot")
		}
		if dispatches == 2 {
			// Commit a change of visibility between selection and delivery.
			edit(true)
		}
		peer.getProjectRecord(w, r)
	})
	handler := peer.withColdMetadataRouteMux(mux, peer.authenticate(mux))
	get := func() *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, scaleSmallReadRequest(f.scalePlatformFixture, "/api/projects/"+f.project))
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("expected a lagging peer, current=%t err=%v", state.Current, err)
		}
		select {
		case <-blocked:
			t.Fatal("installation gate opened before delivery")
		default:
		}
		return w
	}
	got := decodeRecorder[domain.Project](t, get(), http.StatusOK)
	if got.ID != f.project || got.Name != "Latest peer edit" || len(got.DependencyIDs) != 0 {
		t.Fatal("detail did not use the committed project and dependency visibility")
	}
	if w := get(); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), got.Name) || dispatches != 2 {
		t.Fatalf("changed team access returned %d after %d dispatches", w.Code, dispatches)
	}
	const route = "/api/projects/{id}"
	log := newSlowRequestLog(t, time.Nanosecond, route)
	denied := scaleSmallReadRequest(f.scalePlatformFixture, "/api/projects/"+f.project)
	log.request(denied.Context(), route, http.MethodGet, func(ctx context.Context) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, denied.WithContext(ctx))
		if w.Code != http.StatusForbidden || dispatches != 2 {
			t.Fatalf("expected denial during authorization, got %d after %d dispatches", w.Code, dispatches)
		}
	})
	if !log.has(t, "flow.stage.project.policy_us") || log.has(t, "flow.stage.resource.credential_check_us") {
		t.Error("denied credential time should appear only in project policy")
	}
	// The first snapshot still sees the private team. Restore access before
	// the selection completes, so a live denial check must retry.
	granted := false
	req := scaleSmallReadRequest(f.scalePlatformFixture, "/api/projects/"+f.project)
	req = req.WithContext(store.WithSQLStatementObserver(req.Context(), func(query string) {
		if !granted && strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'") {
			granted = true
			edit(false)
		}
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if !granted || w.Code != http.StatusOK || dispatches != 3 {
		t.Errorf("grant during denial returned %d after %d dispatches (grant=%t)", w.Code, dispatches, granted)
	}
	t.Run("preparation retry", func(t *testing.T) {
		for _, persistent := range []bool{false, true} {
			calls := 0
			attempt := peer.retryAuthorizationRead(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if persistent || calls == 1 {
					writeAuthorizationReadFailure(w, r, store.ErrResourceAccessChanged)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			w := httptest.NewRecorder()
			attempt.ServeHTTP(w, scaleSmallReadRequest(f.scalePlatformFixture, "/api/projects/"+f.project))
			if calls != 2 || !persistent && w.Code != http.StatusOK || persistent && (w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "") {
				t.Errorf("persistent=%t returned %d after %d attempts", persistent, w.Code, calls)
			}
		}
	})
}
