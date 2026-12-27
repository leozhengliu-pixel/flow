package main

import (
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/codehost"
	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func peerProjectTask(t *testing.T, p syncChangesPair, team, creator string) domain.AgentTask {
	t.Helper()
	key := p.data.Workspace.URLKey
	project := authRequest[domain.Project](t, p.admin, "POST", p.host.URL+"/api/projects", map[string]any{"name": idgen.New("Task project "), "teamIds": []string{team}}, key, 201)
	task, err := p.repository.CreateAgentInitiatedTask(t.Context(), domain.AgentTask{
		ID: idgen.New("task-"), WorkspaceKey: key, ResourceType: "project", ResourceID: project.ID,
		TeamID: team, CreatorID: creator, AppUserID: "app_agent", Prompt: "Read project",
	})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestProjectTaskListDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	task := peerProjectTask(t, p, p.data.Teams[0].ID, user.ID)
	private := peerProjectTask(t, p, p.private, user.ID)
	const prefix = "/api/agent-tasks?resourceType=project&resourceId="
	path := prefix + task.ResourceID
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, task.ID, private.ID)
	comparePeerDetails(t, p, handler, clients, path, prefix+private.ResourceID, prefix+"missing")
	if w := browserPeerGET(t, p, handler, clients[0], prefix+private.ResourceID); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), private.ID) {
		t.Fatalf("private project task list status %d", w.Code)
	}
	archivePeerTeam(t, p)
	comparePeerDetails(t, p, handler, clients, prefix+private.ResourceID)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/agent-tasks", path, p.peer.listApplicationAgentTasks, task.ID)
}

func TestProjectTaskDetailDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	task := peerProjectTask(t, p, p.data.Teams[0].ID, user.ID)
	private := peerProjectTask(t, p, p.private, user.ID)
	var after string
	for _, activity := range []domain.AgentActivity{{ActorID: task.AppUserID, Type: "thought", Body: "Checking progress"}, {ActorID: task.AppUserID, Type: "response", Body: "Project reply"}} {
		var err error
		task, err = p.repository.AppendAgentActivity(t.Context(), task.WorkspaceKey, task.ID, task.Version, activity)
		if err != nil {
			t.Fatal(err)
		}
		if after == "" {
			after = fmt.Sprintf("%020d", task.Version)
		}
	}
	handler := holdBrowserPeer(t, p)
	path := "/api/agent-tasks/" + task.ID + "?after="
	checkBrowserPeerPage(t, p, handler, clients[0], path, "Checking progress")
	checkBrowserPeerPage(t, p, handler, clients[0], path+after, "Project reply", "Checking progress")
	comparePeerDetails(t, p, handler, clients, path, path+after, "/api/agent-tasks/"+private.ID+"?after=")
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/agent-tasks/{id}", path+after, p.peer.getApplicationAgentTask, "Project reply")
}

func peerTaskSession(t *testing.T, repo *store.SQLiteStore, task domain.AgentTask) domain.CodingSession {
	t.Helper()
	source := task.ResourceType
	switch task.ResourceType {
	case "project":
		source = domain.CodingSourceComment
	case codingEnvironmentAnchorResource:
		source = domain.CodingSourceEnvironmentSetup
	}
	task.CodingSessionID = idgen.New("session-")
	session := domain.CodingSession{ID: task.CodingSessionID, WorkspaceKey: task.WorkspaceKey, AgentSessionID: task.ID,
		Source: source, CreatorID: task.CreatorID, CreatedAt: time.Now().UTC()}
	if _, _, err := repo.CreateCodingSession(t.Context(), session, task, ""); err != nil {
		t.Fatal(err)
	}
	return session
}

func peerCodingTask(workspace, kind, creator string) domain.AgentTask {
	return domain.AgentTask{ID: idgen.New("task-"), WorkspaceKey: workspace,
		ResourceType: kind, ResourceID: idgen.New("resource-"), Status: "pending",
		CreatorID: creator, AppUserID: "app_agent", CreatedAt: time.Now().UTC()}
}

func TestProjectCodingListDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	p.peer.initCoding(appconfig.CodingConfig{})
	p.service.initCoding(appconfig.CodingConfig{})
	clients, user := peerReaders(t, p)
	public := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.data.Teams[0].ID, user.ID))
	private := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.private, user.ID))
	env := peerTaskSession(t, p.repository, peerCodingTask(p.data.Workspace.URLKey, codingEnvironmentAnchorResource, user.ID))
	handler := holdBrowserPeer(t, p)
	const path = "/api/coding/sessions"
	checkBrowserPeerPage(t, p, handler, clients[0], path, public.ID, private.ID, env.ID)
	checkBrowserPeerPage(t, p, handler, p.admin, path, env.ID)
	comparePeerDetails(t, p, handler, clients, path, path+"?creatorId="+user.ID)
	archivePeerTeam(t, p)
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, path, path, p.peer.listCodingSessions, public.ID)
}

func TestProjectCodingDetailDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	p.peer.initCoding(appconfig.CodingConfig{})
	p.service.initCoding(appconfig.CodingConfig{})
	clients, user := peerReaders(t, p)
	team := p.data.Teams[0].ID
	admin, operator := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Operator", idgen.New("operator-")+"@example.test", "admin", team)
	task := peerProjectTask(t, p, team, user.ID)
	public := peerTaskSession(t, p.repository, task)
	private := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.private, user.ID))
	env := peerTaskSession(t, p.repository, peerCodingTask(p.data.Workspace.URLKey, codingEnvironmentAnchorResource, operator.ID))
	handler := holdBrowserPeer(t, p)
	const prefix = "/api/coding/sessions/"
	checkBrowserPeerPage(t, p, handler, clients[0], prefix+public.ID, public.AgentSessionID)
	checkBrowserPeerPage(t, p, handler, admin, prefix+env.ID, env.AgentSessionID)
	comparePeerDetails(t, p, handler, clients, prefix+public.ID, prefix+private.ID, prefix+env.ID)

	// The workspace remains readable. The second admission must now
	// return the installed route's missing-session answer for this anchor.
	withdraw := func(client *http.Client, session domain.CodingSession, change func() error) {
		t.Helper()
		mux := http.NewServeMux()
		calls := 0
		mux.HandleFunc("GET "+prefix+"{id}", func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.Context().Value(issueReadSnapshotKey{}) == nil {
				t.Fatal("missing session snapshot")
			}
			if calls == 1 {
				if err := change(); err != nil {
					t.Fatal(err)
				}
			}
			p.peer.getCodingSession(w, r)
		})
		handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
		w := browserPeerGET(t, p, apiErrorEnvelope(handler), client, prefix+session.ID)
		base := browserPeerGET(t, p, p.host.Config.Handler, client, prefix+session.ID)
		if calls != 2 || w.Code != http.StatusNotFound || base.Code != w.Code || !sameBrowserPeerBody(t, base, w) || strings.Contains(w.Body.String(), session.AgentSessionID) {
			t.Fatalf("session withdrawal: %d attempts, status %d, installed %d", calls, w.Code, base.Code)
		}
		p.assertBehind(t)
	}
	withdraw(admin, env, func() error {
		return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, operator.ID, "member")
	})
	withdraw(clients[0], public, func() error {
		return p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), task.WorkspaceKey, "test.project_team", task.ResourceID, nil, func(data *domain.Bootstrap) error {
			for i := range data.Projects {
				if data.Projects[i].ID == task.ResourceID {
					data.Projects[i].TeamIDs = []string{p.private}
					return nil
				}
			}
			return fmt.Errorf("missing task project")
		})
	})
}

func TestCodingTaskDetailDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	create := func(kind, creator string) string {
		t.Helper()
		task := peerCodingTask(p.data.Workspace.URLKey, kind, creator)
		peerTaskSession(t, p.repository, task)
		return "/api/agent-tasks/" + task.ID + "?after="
	}
	env := create(codingEnvironmentAnchorResource, user.ID)
	chat := create(codingAnchorAgentChat, user.ID)
	review := create(codingAnchorPullRequest, p.data.Viewer.ID)
	external := create(domain.CodingSourceExternal, p.data.Viewer.ID)
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, p.admin, env, codingEnvironmentAnchorResource)
	checkBrowserPeerPage(t, p, handler, clients[0], chat, codingAnchorAgentChat)
	checkBrowserPeerPage(t, p, handler, clients[0], review, codingAnchorPullRequest)
	comparePeerDetails(t, p, handler, clients, env, chat, review, external)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/agent-tasks/{id}", chat, p.peer.getApplicationAgentTask, codingAnchorAgentChat)
}

func TestCodingSessionDiffDuringPeerLag(t *testing.T) {
	const pattern = "/api/coding/sessions/{id}/diff"
	checkBrowserPanelDelivery(t, pattern, func(t *testing.T, p syncChangesPair) (string, http.HandlerFunc) {
		p.peer.initCoding(appconfig.CodingConfig{})
		session := peerTaskSession(t, p.repository, peerCodingTask(p.data.Workspace.URLKey, codingAnchorAgentChat, p.data.Viewer.ID))
		return "/api/coding/sessions/" + session.ID + "/diff", p.peer.getCodingSessionDiff
	})
	p := newBrowserPeer(t)
	p.peer.initCoding(appconfig.CodingConfig{})
	p.service.initCoding(appconfig.CodingConfig{})
	clients, user := peerReaders(t, p)
	session := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.data.Teams[0].ID, user.ID))
	private := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.private, user.ID))
	if _, err := p.repository.UpdateCodingSession(t.Context(), session.WorkspaceKey, session.ID, func(current *domain.CodingSession) error {
		current.Diffs = []domain.CodingDiffSummary{{Path: "change.go", Additions: 3, Status: "modified"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := holdBrowserPeer(t, p)
	path := "/api/coding/sessions/" + session.ID + "/diff"
	checkBrowserPeerPage(t, p, handler, clients[0], path, "change.go")
	comparePeerDetails(t, p, handler, clients, path, "/api/coding/sessions/"+private.ID+"/diff")
	host := &compareHost{result: codehost.Comparison{Files: []codehost.ComparedFile{{Path: "pushed.go", Status: "added"}}}}
	p.peer.coding.hosts["test"] = host
	if _, err := p.repository.UpdateCodingSession(t.Context(), session.WorkspaceKey, session.ID, func(current *domain.CodingSession) error {
		current.CodeHost, current.Repository, current.BranchName, current.BaseRef = "test", "acme/app", "flow/fix", "main"
		current.Pushed = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	revokeBrowserPeerRead(t, p, clients[0], user, pattern, path, p.peer.getCodingSessionDiff, "pushed.go")
	w := browserPeerGET(t, p, handler, p.admin, path)
	if host.calls.Load() != 2 || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "pushed.go") {
		t.Fatalf("expected a fresh comparison after the access change, calls=%d status=%d", host.calls.Load(), w.Code)
	}
}

func TestCodingSessionArtifactsDuringPeerLag(t *testing.T) {
	const pattern = "/api/coding/sessions/{id}/artifacts"
	checkBrowserPanelDelivery(t, pattern, func(t *testing.T, p syncChangesPair) (string, http.HandlerFunc) {
		p.peer.initCoding(appconfig.CodingConfig{})
		p.peer.coding.config.Enabled = true
		session := peerTaskSession(t, p.repository, peerCodingTask(p.data.Workspace.URLKey, codingAnchorAgentChat, p.data.Viewer.ID))
		return "/api/coding/sessions/" + session.ID + "/artifacts", p.peer.listCodingSessionArtifacts
	})
	p := newBrowserPeer(t)
	for _, s := range []*server{p.peer, p.service} {
		s.initCoding(appconfig.CodingConfig{})
		s.coding.config.Enabled = true
	}
	clients, user := peerReaders(t, p)
	session := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.data.Teams[0].ID, user.ID))
	private := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.private, user.ID))
	path := "/api/coding/sessions/" + session.ID + "/artifacts"
	handler := holdBrowserPeer(t, p)
	comparePeerDetails(t, p, handler, clients, path, "/api/coding/sessions/"+private.ID+"/artifacts")
	item := domain.CodingArtifact{ID: idgen.New("capture-"), SessionID: session.ID, Kind: "screenshot", Label: "Current capture"}
	if err := p.repository.AddCodingArtifact(t.Context(), session.WorkspaceKey, item, item.ID+".png"); err != nil {
		t.Fatal(err)
	}
	got := decodeRecorder[[]domain.CodingArtifact](t, checkBrowserPeerPage(t, p, handler, clients[0], path, item.Label), http.StatusOK)
	want := decodeRecorder[[]domain.CodingArtifact](t, browserPeerGET(t, p, p.host.Config.Handler, clients[0], path), http.StatusOK)
	for _, items := range [][]domain.CodingArtifact{got, want} {
		if len(items) != 1 || items[0].ID != item.ID || items[0].ContentURL != codingArtifactContentPath(session.ID, item.ID) || items[0].ExpiresAt == nil || !items[0].ExpiresAt.After(time.Now()) {
			t.Fatal("expected one current capture with a stable content link and expiry")
		}
		// The two responses can be signed in different seconds.
		link, err := url.Parse(items[0].URL)
		if err != nil || link.Query().Get("signature") == "" || link.Query().Get("expires") != fmt.Sprint(items[0].ExpiresAt.Unix()) {
			t.Fatal("missing signed capture link")
		}
		q := link.Query()
		q.Del("signature")
		q.Del("expires")
		link.RawQuery = q.Encode()
		items[0].URL, items[0].ExpiresAt = link.String(), nil
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("capture differs from installed response")
	}
	revokeBrowserPeerRead(t, p, clients[0], user, pattern, path, p.peer.listCodingSessionArtifacts, item.Label)
}
