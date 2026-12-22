package main

import (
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

// A replica behind a peer's commit answers the project list from one SQL
// snapshot (access and rows) checked against the live authorization epoch,
// instead of waiting for its reload: the list includes the peer's new
// project at once, and a membership revoked during the read is enforced.
func TestProjectListFreshnessDuringPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	open := func(t *testing.T) *store.SQLiteStore {
		t.Helper()
		repo, err := store.OpenDatabaseContext(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}
	seed := open(t)
	f := resourceAccessScaleFixture(t, seed)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	public, private := f.data.Teams[0].ID, idgen.New("project-lag-team-")
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), f.data.Viewer)
	if err := seed.MutateWorkspace(ctx, workspace, "test.project_lag_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: private, Key: "LAGP", Name: "Lag Team", Private: true})
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := seed.SetTeamMembership(ctx, workspaceID, private, f.data.Viewer.ID, "owner", true); err != nil {
		t.Fatal(err)
	}
	member, user := resourceAccessScaleJoin(t, f, "Project lag member", idgen.New("project-lag-")+"@example.test", "member", public, private)
	f.host.Close()
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("project-lag"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	newPeer := func() (*server, *httptest.Server) {
		service := &server{store: open(t), coordinator: coordinator, uploadPath: t.TempDir()}
		// Let Redis receive versions, while both replicas miss pubsub.
		service.coordinationStarted.Store(true)
		host := httptest.NewServer(newTestHandler(t, service))
		t.Cleanup(host.Close)
		if err := service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		return service, host
	}
	writer, first := newPeer()
	peer, second := newPeer()
	list := func(client *http.Client, url string) []domain.Project {
		t.Helper()
		return authRequest[store.ProjectRecordPage](t, client, http.MethodGet, url+"/api/projects", nil, workspace, http.StatusOK).Items
	}
	has := func(projects []domain.Project, id string) bool {
		return slices.ContainsFunc(projects, func(project domain.Project) bool { return project.ID == id })
	}
	// The peer has loaded the workspace before the other replica's commits.
	list(f.admin, second.URL)
	created := authRequest[domain.Project](t, f.admin, http.MethodPost, first.URL+"/api/projects",
		map[string]any{"name": "Project created on the other replica", "teamIds": []string{public}}, workspace, http.StatusCreated)
	hidden := authRequest[domain.Project](t, f.admin, http.MethodPost, first.URL+"/api/projects",
		map[string]any{"name": "Private team project", "teamIds": []string{private}}, workspace, http.StatusCreated)
	assertBehind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("peer must remain behind during the read: current=%t, err=%v", state.Current, err)
		}
	}
	assertBehind()
	// Its reload cannot finish: a read that waited for it would be refused.
	blocked := make(chan struct{})
	defer close(blocked)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: blocked}}
	peer.workspaceVersions.mu.Unlock()
	if got := list(f.admin, second.URL); !has(got, created.ID) || !has(got, hidden.ID) {
		t.Fatal("the behind replica's project list missed the committed projects")
	}
	if got := list(member, second.URL); !has(got, created.ID) || !has(got, hidden.ID) {
		t.Fatal("the member's project list missed the committed projects")
	}
	assertBehind()
	t.Run("private team membership revoked during the read", func(t *testing.T) {
		mux := http.NewServeMux()
		attempts := 0
		baseline := peer.store.MetadataWorkUsedForTesting()
		var initial int
		mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
			if !pinnedProjectList(r) {
				t.Error("expected the read snapshot after authorization")
				return
			}
			attempts++
			used := peer.store.MetadataWorkUsedForTesting()
			if attempts == 1 {
				initial = used
				if err := writer.store.SetTeamMembership(t.Context(), workspaceID, private, user.ID, "member", false); err != nil {
					t.Error(err)
					return
				}
			}
			if attempts > 1 {
				t.Logf("project list admitted bytes: first=%d retry=%d", initial, used)
				if used > initial {
					t.Errorf("retry retained work from the rejected page: first=%d retry=%d", initial, used)
				}
			}
			peer.listProjectRecords(w, r)
		})
		handler := peer.withColdMetadataRouteMux(mux, peer.authenticate(mux))
		req := httptest.NewRequest(http.MethodGet, second.URL+"/api/projects", nil)
		req.Header.Set("X-Workspace-Key", workspace)
		for _, cookie := range member.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if used := peer.store.MetadataWorkUsedForTesting(); used != baseline {
			t.Errorf("project list leaked work: before=%d after=%d", baseline, used)
		}
		if response.Code != http.StatusOK || attempts != 2 {
			t.Fatalf("list during a membership change returned %d after %d attempts, want 200 after 2", response.Code, attempts)
		}
		page := decodeRecorder[store.ProjectRecordPage](t, response, http.StatusOK)
		if has(page.Items, hidden.ID) || !has(page.Items, created.ID) {
			t.Fatal("the retried list served the private team's project after the membership was revoked")
		}
		assertBehind()
	})
}
