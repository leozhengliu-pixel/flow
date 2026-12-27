package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestIssueReadFreshnessDuringPeerLag(t *testing.T) {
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
	public, private := f.data.Teams[0].ID, idgen.New("freshness-team-")
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), f.data.Viewer)
	if err := seed.MutateWorkspace(ctx, workspace, "test.freshness_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: private, Key: "FRESH", Name: "Freshness Team", Private: true})
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := seed.SetTeamMembership(ctx, workspaceID, private, f.data.Viewer.ID, "owner", true); err != nil {
		t.Fatal(err)
	}
	member, user := resourceAccessScaleJoin(t, f, "Freshness member", idgen.New("freshness-")+"@example.test", "member", public, private)
	key := scaleKey(t, f, []string{"read"}, []string{public})
	post := func(team string) domain.Issue {
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			map[string]string{"title": "Freshness witness", "teamId": team}, workspace, http.StatusCreated)
	}
	visible, restricted := post(public), post(private)
	f.host.Close()
	pinCreatedIssueAges(t, seed, workspace, false, visible.ID)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("freshness"), ConnectTimeout: time.Second,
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
	detail := "/api/issue-records/" + visible.Identifier
	const title = "Committed issue edit"
	result := authRequest[domain.Issue](t, f.admin, http.MethodPatch, first.URL+detail,
		map[string]string{"title": title}, workspace, http.StatusOK)
	read := func(url string) {
		t.Helper()
		got := authRequest[domain.Issue](t, f.admin, http.MethodGet, url+detail, nil, workspace, http.StatusOK)
		if got.ID != visible.ID || got.Title != title || got.Version != result.Version || got.Version <= visible.Version {
			t.Fatal("read did not include the committed issue edit")
		}
	}
	read(first.URL)
	// Force metadata lag unrelated to the issue edit.
	if err := seed.MutateWorkspace(ctx, workspace, "test.freshness_metadata", "", nil, func(data *domain.Bootstrap) error {
		data.Workspace.Name = "Freshness workspace behind"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	assertBehind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("peer must remain behind during the read: current=%t, err=%v", state.Current, err)
		}
	}
	assertBehind()
	blocked := make(chan struct{})
	defer close(blocked)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: blocked}}
	peer.workspaceVersions.mu.Unlock()
	read(second.URL)
	assertBehind()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, second.URL+"/api/issue-records/"+restricted.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Workspace-Key", workspace)
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := second.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("selected API key read returned %d", response.StatusCode)
	}
	page := authRequest[store.IssueRecordPage](t, member, http.MethodGet, second.URL+"/api/issue-records", nil, workspace, http.StatusOK)
	if !slices.ContainsFunc(page.Items, func(issue domain.Issue) bool { return issue.ID == restricted.ID }) {
		t.Fatal("member did not see their private-team issue")
	}
	t.Run("workspace rename", func(t *testing.T) {
		testIssueReadDuringChange(t, peer, second.URL, workspace, restricted.ID, member, http.StatusOK, 1, func() error {
			return seed.MutateWorkspace(ctx, workspace, "test.freshness_metadata", "", nil, func(data *domain.Bootstrap) error {
				data.Workspace.Name = "Freshness workspace edited"
				return nil
			})
		})
	})
	t.Run("visibility replays IDs after a team change", func(t *testing.T) {
		mux := http.NewServeMux()
		attempts := 0
		mux.HandleFunc("POST /api/issue-records/visibility", func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts == 1 {
				if err := writer.store.SetTeamMembership(t.Context(), workspaceID, private, user.ID, "member", false); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := writer.store.SetTeamMembership(t.Context(), workspaceID, private, user.ID, "member", true); err != nil {
						t.Fatal(err)
					}
				}()
			}
			peer.issueRecordVisibility(w, r)
		})
		body := strings.NewReader(`{"ids":["` + restricted.ID + `","` + visible.ID + `"]}`)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, second.URL+"/api/issue-records/visibility", body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", workspace)
		for _, cookie := range member.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		if attempts != 2 || w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"ids":["`+visible.ID+`"]}` {
			t.Fatalf("expected only the public issue after retry, status %d attempts %d", w.Code, attempts)
		}
	})
	t.Run("private team membership revoked", func(t *testing.T) {
		testIssueReadDuringChange(t, peer, second.URL, workspace, restricted.ID, member, http.StatusNotFound, 2, func() error {
			return writer.store.SetTeamMembership(t.Context(), workspaceID, private, user.ID, "member", false)
		})
	})
	_, restarted := newPeer()
	read(restarted.URL)
	authRequest[any](t, member, http.MethodGet, restarted.URL+"/api/issue-records/"+restricted.ID, nil, workspace, http.StatusNotFound)
}

func testIssueReadDuringChange(t *testing.T, peer *server, peerURL, workspace, issueID string, member *http.Client, status, wantAttempts int, change func() error) {
	t.Helper()
	mux := http.NewServeMux()
	attempts := 0
	mux.HandleFunc("GET /api/issue-records/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !ok {
			t.Error("expected the read snapshot after authorization")
			return
		}
		attempts++
		if attempts == 1 {
			if err := change(); err != nil {
				t.Error(err)
				return
			}
		}
		peer.getIssueRecord(w, r)
	})
	handler := peer.withColdMetadataRouteMux(mux, peer.authenticate(mux))
	req := httptest.NewRequest(http.MethodGet, peerURL+"/api/issue-records/"+issueID, nil)
	req.Header.Set("X-Workspace-Key", workspace)
	for _, cookie := range member.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != status || attempts != wantAttempts {
		t.Fatalf("read during change returned %d after %d attempts, want %d after %d", response.Code, attempts, status, wantAttempts)
	}
}

func TestPeerWorkspaceKeyCase(t *testing.T) {
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	key := f.data.Workspace.URLKey
	other := strings.ToUpper(key)
	base := peers.second.URL
	authRequest[any](t, f.admin, http.MethodGet, base+"/api/labels", nil, key, http.StatusOK)
	t.Run("snapshot", func(t *testing.T) {
		statements := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { statements++ })
		read, err := peers.stores[1].BeginIssueReadSnapshot(ctx, other)
		if read != nil {
			read.Close()
		}
		if !errors.Is(err, sql.ErrNoRows) || statements != 1 {
			t.Fatalf("snapshot statements=%d err=%v", statements, err)
		}
	})
	t.Run("member journal", func(t *testing.T) {
		if _, _, _, err := peers.stores[1].ReadMemberJournalStamp(t.Context(), other, f.data.Viewer.ID); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("member stamp: %v", err)
		}
	})
	for _, path := range []string{"/api/labels", "/api/issue-labels", "/api/initiatives", "/api/teams", "/api/users", "/api/workflow-states", "/api/issue-records", "/api/projects", "/api/account/bootstrap"} {
		t.Run(path, func(t *testing.T) {
			authRequest[any](t, f.admin, http.MethodGet, base+path, nil, other, http.StatusNotFound)
		})
	}
	for _, mode := range []string{"on", "off"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
			t.Run("bootstrap", func(t *testing.T) {
				authRequest[any](t, f.admin, http.MethodGet, base+"/api/bootstrap", nil, other, http.StatusNotFound)
			})
			t.Run("document", func(t *testing.T) {
				authRequest[any](t, f.admin, http.MethodPost, base+"/api/documents", map[string]string{"title": "Workspace check"}, other, http.StatusNotFound)
			})
		})
	}
	authRequest[any](t, f.admin, http.MethodGet, base+"/api/initiatives", nil, key, http.StatusOK)
}
