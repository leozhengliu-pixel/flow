package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func peerReaders(t *testing.T, p syncChangesPair) ([]*http.Client, domain.User) {
	t.Helper()
	join := func(name, role, team string) (*http.Client, domain.User) {
		return resourceAccessScaleJoin(t, p.scalePlatformFixture, name, idgen.New("reader-")+"@example.test", role, team)
	}
	member, user := join("Reader", "member", p.data.Teams[0].ID)
	guest, _ := join("Guest", "guest", p.data.Teams[0].ID)
	private, _ := join("Private", "member", p.private)
	return []*http.Client{member, p.admin, guest, private}, user
}

func comparePeerDetails(t *testing.T, p syncChangesPair, handler http.Handler, clients []*http.Client, paths ...string) {
	t.Helper()
	for _, path := range paths {
		for i, client := range clients {
			base := browserPeerGET(t, p, p.host.Config.Handler, client, path)
			got := browserPeerGET(t, p, handler, client, path)
			if base.Code >= 500 || got.Code != base.Code || !sameBrowserPeerBody(t, got, base) {
				t.Fatalf("%s viewer %d differs from installed response (%d, %d)", path, i, got.Code, base.Code)
			}
		}
	}
	if used := p.peer.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("retained %d work bytes", used)
	}
}

func archivePeerTeam(t *testing.T, p syncChangesPair) {
	t.Helper()
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.teams", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range data.Teams {
			if data.Teams[i].ID == p.private {
				data.Teams[i].ArchivedAt = &now
				return nil
			}
		}
		return fmt.Errorf("missing private team")
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIssueTaskDetailDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	key := p.data.Workspace.URLKey
	create := func(team string) (string, string) {
		issue := authRequest[domain.Issue](t, p.admin, "POST", p.host.URL+"/api/issue-records", map[string]string{"title": "Task detail", "teamId": team}, key, 201)
		task, err := p.repository.CreateAgentInitiatedTask(t.Context(), domain.AgentTask{ID: idgen.New("task-"), WorkspaceKey: key, ResourceType: "issue", ResourceID: issue.ID, IssueID: issue.ID, CreatorID: user.ID, AppUserID: "app_agent", Prompt: "Investigate"})
		if err != nil {
			t.Fatal(err)
		}
		var cursor string
		for _, activity := range []domain.AgentActivity{{ActorID: task.AppUserID, Type: "thought", Body: "Reading the issue"}, {ActorID: task.AppUserID, Type: "response", Body: "The saved reply"}} {
			task, err = p.repository.AppendAgentActivity(t.Context(), key, task.ID, task.Version, activity)
			if err != nil {
				t.Fatal(err)
			}
			if cursor == "" {
				cursor = fmt.Sprintf("%020d", task.Version)
			}
		}
		return "/api/agent-tasks/" + task.ID + "?after=", cursor
	}
	path, cursor := create(p.data.Teams[0].ID)
	private, _ := create(p.private)
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, "Reading the issue")
	checkBrowserPeerPage(t, p, handler, clients[0], path+cursor, "The saved reply", "Reading the issue")
	comparePeerDetails(t, p, handler, clients, path, path+cursor, private)
	archivePeerTeam(t, p)
	comparePeerDetails(t, p, handler, clients, private)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/agent-tasks/{id}", path, p.peer.getApplicationAgentTask, "The saved reply")
}

func seedPeerConversation(t *testing.T, repo *store.SQLiteStore, key, owner string) string {
	t.Helper()
	now := time.Now().UTC()
	id := idgen.New("agent_session_")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.chat", id, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: id, SlugID: "prior-reply", UserID: owner, Title: "Previous turn", Location: "page", CreatedAt: now, UpdatedAt: now, Messages: []domain.AgentMessage{
			{ID: "first", Role: "user", Content: "Begin", CreatedAt: now},
			{ID: "previous", Role: "assistant", Content: strings.Repeat("Earlier answer. ", 1024), CreatedAt: now},
		}}, domain.AgentSession{ID: id + "-deleted", UserID: owner, Title: "Removed turn", CreatedAt: now, UpdatedAt: now, DeletedAt: &now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAgentConversationDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	key := p.data.Workspace.URLKey
	id := seedPeerConversation(t, p.repository, key, user.ID)
	read, err := p.repository.ReadAgentConversation(t.Context(), key, user.ID, id, false)
	if err != nil {
		t.Fatal(err)
	}
	offloaded := store.AgentSessionHasOffloaded(read.Session)
	read.Close()
	if !offloaded {
		t.Fatal("expected offloaded reply")
	}
	handler := holdBrowserPeer(t, p)
	const prefix = "/api/agent/sessions/"
	path := prefix + id
	checkBrowserPeerPage(t, p, handler, clients[0], path, "Earlier answer.", "Removed turn")
	comparePeerDetails(t, p, handler, clients, path, prefix+"prior-reply", path+"-deleted", prefix+"missing")
	revokeBrowserPeerRead(t, p, clients[0], user, prefix+"{id}", path, p.peer.getAgentSession, "Earlier answer.")
	if used := p.peer.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("retained %d work bytes", used)
	}
}

func TestAgentTaskDetailInstalledRetry(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status, attempts int
	}{
		{"other role during wait", 200, 2},
		{"viewer suspended during wait", 403, 1},
		{"other role after admission", 503, 2},
		{"sign out during snapshot", 401, 1},
		{"sign out after admission", 401, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBrowserPeer(t)
			key, id, team := p.data.Workspace.URLKey, p.data.Workspace.ID, p.data.Teams[0].ID
			join := func(name string) (*http.Client, domain.User) {
				return resourceAccessScaleJoin(t, p.scalePlatformFixture, name, idgen.New("task-reader-")+"@example.test", "member", team)
			}
			client, viewer := join("Viewer")
			_, other := join("Other")
			projectTask := peerProjectTask(t, p, team, viewer.ID)
			document := authRequest[domain.Document](t, p.admin, "POST", p.host.URL+"/api/documents", map[string]any{"title": "Task document", "teamIds": []string{team}}, key, 201)
			task, err := p.repository.CreateAgentInitiatedTask(t.Context(), domain.AgentTask{ID: idgen.New("task-"), WorkspaceKey: key, ResourceType: "document", ResourceID: document.ID, CreatorID: viewer.ID, AppUserID: "app_agent", Prompt: "Saved task"})
			if err != nil {
				t.Fatal(err)
			}
			p.assertBehind(t)
			if _, err := p.peer.coordinator.CacheIncr(t.Context(), p.peer.workspaceVersionKey(key)); err != nil {
				t.Fatal(err)
			}
			release := holdRouteRefresh(t, p.peer, key)
			checkSnapshotTask(t, p.peer, p.scalePlatformFixture, client, "/api/agent-tasks/"+projectTask.ID+"?after=")
			joined := make(chan struct{})
			v := &p.peer.workspaceVersions
			v.mu.Lock()
			v.loading[key].reader = joined
			v.mu.Unlock()

			// Only the installed retry joins the in-flight refresh.
			stop, done := make(chan struct{}), make(chan error, 1)
			stopped := make(chan struct{})
			defer func() { close(stop); <-stopped }()
			go func() {
				defer close(stopped)
				select {
				case <-stop:
					return
				case <-joined:
				}
				var err error
				switch tc.name {
				case "other role during wait":
					err = p.repository.UpdateMemberRole(t.Context(), id, other.ID, "admin")
				case "viewer suspended during wait":
					err = p.repository.SuspendMember(t.Context(), id, viewer.ID)
				}
				if err == nil {
					err = p.peer.store.ReloadPeerWorkspace(t.Context(), key)
				}
				done <- err
				release()
			}()

			calls := 0
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/agent-tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
				calls++
				pinned := r.Context().Value(issueReadSnapshotKey{}) != nil
				if pinned != (calls == 1) {
					t.Fatalf("attempt %d pinned=%t", calls, pinned)
				}
				if pinned && tc.name == "sign out during snapshot" || !pinned && tc.name == "sign out after admission" {
					authRequest[any](t, client, "POST", p.host.URL+"/api/auth/logout", nil, "", http.StatusNoContent)
				}
				if !pinned && tc.name == "other role after admission" {
					if err := p.repository.UpdateMemberRole(t.Context(), id, other.ID, "admin"); err != nil {
						t.Fatal(err)
					}
				}
				p.peer.getApplicationAgentTask(w, r)
			})
			handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
			w := browserPeerGET(t, p, handler, client, "/api/agent-tasks/"+task.ID+"?after=")
			if tc.name != "sign out during snapshot" {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("installed retry did not wait for refresh")
				}
			}
			if calls != tc.attempts || w.Code != tc.status || strings.Contains(w.Body.String(), task.ID) != (tc.status == 200) {
				t.Fatalf("got %d attempts and status %d, want %d and %d with matching task visibility", calls, w.Code, tc.attempts, tc.status)
			}
		})
	}
}
