package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestWorkspaceReadsDuringPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	peers.stopListening(1)
	writer, peer := peers.stores[0], peers.servers[1]
	peer.initCoding(appconfig.CodingConfig{})
	f := scaleCreateFixture(t, writer, peers.servers[0], peers.first)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	const name = "Committed read workspace"
	if err := writer.MutateWorkspace(ctx, ws, "test.read_seed", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.FeatureFlags = map[string]bool{"ai-agent": false}
		for i := range 2499 {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("read-%d", i), Name: "Read project", TeamIDs: []string{team}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := peer.store.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	keyID := idgen.New("read-key-")
	if err := writer.MutateWorkspace(ctx, ws, "test.read_policy", "", nil, func(data *domain.Bootstrap) error {
		data.Workspace.Name = name
		data.Projects = append(data.Projects, domain.Project{ID: "current-project", Name: "Current project", TeamIDs: []string{team}})
		data.Favorites = append(data.Favorites, domain.Favorite{ID: "current-favorite", UserID: f.data.Viewer.ID, ResourceType: "project", ResourceID: "current-project", CreatedAt: time.Now().UTC()})
		data.WorkspaceSettings.FeatureFlags["ai-agent"] = true
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: keyID, CreatorID: f.data.Viewer.ID, Name: "Read key", CreatedAt: time.Now().UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, peers.first.URL+"/api/issue-records",
		map[string]string{"teamId": team, "title": "Read witness", "projectId": "current-project"}, ws, http.StatusCreated)
	now := time.Now().UTC()
	task := domain.AgentTask{ID: idgen.New("read-task-"), WorkspaceKey: ws, IssueID: issue.ID, TeamID: team,
		CreatorID: f.data.Viewer.ID, CodingSessionID: idgen.New("read-session-"), Status: "pending", CreatedAt: now, UpdatedAt: now}
	session := domain.CodingSession{ID: task.CodingSessionID, WorkspaceKey: ws, AgentSessionID: task.ID,
		IssueID: issue.ID, Source: domain.CodingSourceIssue, CreatorID: task.CreatorID, CreatedAt: now}
	if _, _, err := writer.CreateCodingSession(t.Context(), session, task, ""); err != nil {
		t.Fatal(err)
	}
	export, _, err := writer.CreatePersonalDataExport(t.Context(), f.data.Viewer.ID, now, personalDataExportWindow, personalDataExportLimit)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := panelSnapshot(t, f, f.data.Viewer.ID)
	if err := writer.AppendCodingSnapshotLog(t.Context(), ws, snapshot.ID, []byte("Building environment")); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
		t.Fatal(err)
	}
	if state, err := peer.store.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
		t.Fatalf("expected an uninstalled change, current=%t err=%v", state.Current, err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	load := peer.startPeerRefresh(ws, func(ctx context.Context, workspace string) error {
		close(started)
		<-release
		return peer.store.ReloadWorkspace(ctx, workspace)
	})
	defer func() {
		close(release)
		if err := load.wait(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-started:
	case <-load.done:
		t.Fatal("could not hold the peer refresh")
	}
	hold := time.After(4 * time.Second)
	requestCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var requests sync.WaitGroup
	for _, tc := range []struct{ path, body, want string }{
		{"/api/agent-tasks?issueId=" + issue.ID, "", task.ID},
		{"/api/issue-records/visibility", `{"ids":["` + issue.ID + `","absent"]}`, `"ids":["` + issue.ID + `"]`},
		{"/api/issue-records/project-summary?projectId=current-project", "", `"total":1`},
		{"/api/coding/sessions", "", session.ID},
		{"/api/coding/sessions/" + session.ID, "", session.ID},
		{"/api/account/data-exports", "", export.ID},
		{"/api/coding/environments/" + snapshot.EnvironmentID + "/snapshots", "", snapshot.ID},
		{"/api/coding/snapshots/" + snapshot.ID + "/logs", "", "Building environment"},
		{"/api/coding/environments/" + snapshot.EnvironmentID, "", snapshot.EnvironmentID},
		{"/api/resource-preferences", "", "current-favorite"},
		{"/api/agent/status", "", `"protocol"`},
		{"/api/viewer", "", name},
		{"/api/api-keys", "", keyID},
		{"/api/workspaces/" + ws + "/access-status", "", name},
	} {
		requests.Add(1)
		go func() {
			defer requests.Done()
			method := http.MethodGet
			if tc.body != "" {
				method = http.MethodPost
			}
			r := httptest.NewRequestWithContext(requestCtx, method, peers.second.URL+tc.path, strings.NewReader(tc.body))
			r.Header.Set("X-Workspace-Key", ws)
			r.Header.Set("Content-Type", "application/json")
			for _, cookie := range f.admin.Jar.Cookies(r.URL) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			peers.second.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.want) {
				t.Errorf("%s: expected committed result, status %d", tc.path, w.Code)
			}
		}()
	}
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, peers.first.URL+"/api/issue-records/"+issue.ID,
		map[string]string{"title": "Concurrent change"}, ws, http.StatusOK)
	requests.Wait()
	<-hold
	if state, err := peer.store.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
		t.Fatalf("expected reads before installation, current=%t err=%v", state.Current, err)
	}
}

func TestWorkspacePeerWaitStage(t *testing.T) {
	if stage, ok := telemetry.StageNamed("authorization.workspace_peer_wait"); !ok || stage == telemetry.WorkspaceFreshness {
		t.Fatal("expected a separate stage for waiting on the shared reload")
	}
	const route = "/api/agent-tasks"
	log := newSlowRequestLog(t, time.Nanosecond, route)
	log.request(t.Context(), route, http.MethodGet, func(ctx context.Context) {
		defer telemetry.Begin(ctx, telemetry.WorkspaceFreshness).End()
		load := &workspaceReload{done: make(chan struct{})}
		close(load.done)
		if err := load.wait(ctx); err != nil {
			t.Fatal(err)
		}
	})
	for _, stage := range []string{"workspace_freshness", "workspace_peer_wait"} {
		if !log.has(t, "flow.stage.authorization."+stage+"_us") {
			t.Errorf("missing %s in the slow request", stage)
		}
	}
}
