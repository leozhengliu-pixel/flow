package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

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
	source := domain.CodingSourceComment
	if task.ResourceType == codingEnvironmentAnchorResource {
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

func peerEnvironmentTask(p syncChangesPair, creator string) domain.AgentTask {
	return domain.AgentTask{ID: idgen.New("task-"), WorkspaceKey: p.data.Workspace.URLKey,
		ResourceType: codingEnvironmentAnchorResource, ResourceID: idgen.New("env-"), Status: "pending",
		CreatorID: creator, AppUserID: "app_agent", CreatedAt: time.Now().UTC()}
}

func TestProjectCodingListDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	p.peer.initCoding(appconfig.CodingConfig{})
	p.service.initCoding(appconfig.CodingConfig{})
	clients, user := peerReaders(t, p)
	public := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.data.Teams[0].ID, user.ID))
	private := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.private, user.ID))
	env := peerTaskSession(t, p.repository, peerEnvironmentTask(p, user.ID))
	handler := holdBrowserPeer(t, p)
	const path = "/api/coding/sessions"
	checkBrowserPeerPage(t, p, handler, clients[0], path, public.ID, private.ID, env.ID)
	checkBrowserPeerPage(t, p, handler, p.admin, path, env.ID)
	comparePeerDetails(t, p, handler, clients, path, path+"?creatorId="+user.ID)
	archivePeerTeam(t, p)
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, path, path, p.peer.listCodingSessions, public.ID)
}
