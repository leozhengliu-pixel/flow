package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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
