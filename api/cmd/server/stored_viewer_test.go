package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The workspace root keeps one person as its stored viewer: the author of
// what the server writes on nobody's behalf. These tests pin that it is not
// "whoever edited last" and cover succession when that person leaves.

// rootWrites counts the committed changes of the workspace root since head.
func rootWrites(t *testing.T, repo *store.SQLiteStore, workspaceID, head string) int {
	t.Helper()
	count := 0
	for {
		page, err := repo.ReadCommittedChanges(t.Context(), workspaceID, head, 100, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, change := range page.Transactions {
			// A membership change announces "authz" next to its records.
			if slices.ContainsFunc(change.Invalidations, func(kind string) bool { return kind != "authz" }) {
				t.Fatalf("the journal lost its records: %v", change.Invalidations)
			}
			for _, record := range change.Records {
				if record.Key.Kind == "@core" {
					count++
				}
			}
		}
		if len(page.Transactions) == 0 || page.Next == head {
			return count
		}
		head = page.Next
	}
}

func journalHead(t *testing.T, repo *store.SQLiteStore, workspaceID string) string {
	t.Helper()
	head, err := repo.RecordJournalHead(t.Context(), workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// storedViewer reads the stored viewer as this server holds it, then as the
// database does.
func storedViewer(t *testing.T, repo *store.SQLiteStore, workspace string) string {
	t.Helper()
	held, ok := repo.WorkspaceMetadata(workspace)
	if !ok {
		t.Fatal("workspace is missing")
	}
	if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	stored, _ := repo.WorkspaceMetadata(workspace)
	if held.Viewer.ID != stored.Viewer.ID {
		t.Fatalf("this server holds viewer %s, the database %s", held.Viewer.ID, stored.Viewer.ID)
	}
	return stored.Viewer.ID
}

func setStoredViewer(t *testing.T, repo *store.SQLiteStore, workspace string, user domain.User) {
	t.Helper()
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.viewer", "", nil, func(data *domain.Bootstrap) error {
		data.Viewer = user
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := storedViewer(t, repo, workspace); got != user.ID {
		t.Fatalf("the fixture stored viewer %s, want %s", got, user.ID)
	}
}

func TestStoredViewerStaysWhenEditorsTakeTurns(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			host, admin, database := newOwnedAuthServerForStore(t, repo)
			const workspace = "test-workspace"
			team := authRequest[domain.Team](t, admin, http.MethodPost, host.URL+"/api/workspaces/test-workspace/teams", map[string]any{"name": "Turns", "key": "TRN"}, "", http.StatusCreated)
			first, firstUser := database.join(t, host.URL, admin, "First Editor", "member", team.ID)
			second, secondUser := database.join(t, host.URL, admin, "Second Editor", "member", team.ID)
			teams := []string{team.ID}
			project := authRequest[domain.Project](t, admin, http.MethodPost, host.URL+"/api/projects", map[string]any{"name": "Shared", "teamIds": teams}, workspace, http.StatusCreated)
			document := authRequest[domain.Document](t, admin, http.MethodPost, host.URL+"/api/documents", map[string]any{"title": "Shared", "content": "Body", "teamIds": teams}, workspace, http.StatusCreated)
			before := storedViewer(t, repo, database.key)

			for _, edit := range []struct {
				name, method, path string
				status             int
				body               func(turn string) map[string]any
			}{
				{"project summary", http.MethodPatch, "/api/projects/" + project.ID, http.StatusOK, func(turn string) map[string]any { return map[string]any{"summary": "Summary " + turn} }},
				{"saved view", http.MethodPost, "/api/views", http.StatusCreated, func(turn string) map[string]any { return map[string]any{"name": "View " + turn, "scope": "workspace"} }},
				{"document favorite", http.MethodPatch, "/api/documents/" + document.ID, http.StatusOK, func(string) map[string]any { return map[string]any{"favorite": true} }},
				{"document comment", http.MethodPost, "/api/documents/" + document.ID + "/comments", http.StatusCreated, func(turn string) map[string]any { return map[string]any{"body": "Note " + turn} }},
				{"label", http.MethodPost, "/api/labels", http.StatusCreated, func(turn string) map[string]any {
					return map[string]any{"name": "Label " + turn, "color": "#445566", "teamId": team.ID}
				}},
			} {
				head := journalHead(t, repo, database.workspaceID)
				for turn, client := range []*http.Client{first, second, first, second} {
					authRequest[any](t, client, edit.method, host.URL+edit.path, edit.body(strconv.Itoa(turn)), workspace, edit.status)
				}
				if writes := rootWrites(t, repo, database.workspaceID, head); writes > 1 {
					t.Errorf("%s: two people in turn wrote the workspace root %d times", edit.name, writes)
				}
			}
			head := journalHead(t, repo, database.workspaceID)
			for turn, user := range []domain.User{firstUser, secondUser, firstUser, secondUser} {
				id := "stored-viewer-chat-" + strconv.Itoa(turn)
				if err := repo.MutateAgentConversation(store.ContextWithActor(t.Context(), user), database.key, user.ID, id, "agent.session_created", nil, true, func(session *domain.AgentSession) (*domain.AgentActivity, error) {
					session.Title, session.CreatedAt, session.UpdatedAt = "Chat", time.Now().UTC(), time.Now().UTC()
					return nil, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if writes := rootWrites(t, repo, database.workspaceID, head); writes > 1 {
				t.Errorf("agent conversation: two people in turn wrote the workspace root %d times", writes)
			}
			if after := storedViewer(t, repo, database.key); after != before {
				t.Errorf("the stored viewer moved from %s to %s", before, after)
			}

			// A key acts for its creator, who is not the stored viewer.
			key := authRequest[struct {
				Secret string `json:"secret"`
			}](t, first, http.MethodPost, host.URL+"/api/api-keys", map[string]any{"name": "Title key", "scopes": []string{"read", "write"}}, workspace, http.StatusCreated)
			authRequest[any](t, admin, http.MethodPatch, host.URL+"/api/documents/"+document.ID, map[string]any{"title": "By the owner"}, workspace, http.StatusOK)
			head = journalHead(t, repo, database.workspaceID)
			for _, title := range []string{"By key", "By key again"} {
				raw, _ := json.Marshal(map[string]any{"title": title})
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, host.URL+"/api/documents/"+document.ID, bytes.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-Workspace-Key", workspace)
				request.Header.Set("Authorization", "Bearer "+key.Secret)
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != http.StatusOK {
					t.Fatalf("key edit status %d", response.StatusCode)
				}
			}
			if writes := rootWrites(t, repo, database.workspaceID, head); writes != 0 {
				t.Errorf("title edits by key wrote the workspace root %d times", writes)
			}
			applicationBearerRequest(t, host, key.Secret, http.MethodPost, "/api/views", `{"name":"By key","scope":"workspace"}`, http.StatusCreated)
			if got := storedViewer(t, repo, database.key); got != before {
				t.Errorf("a saved view by key changed the viewer to %s", got)
			}
		})
	}
}

// A write admitted against an older workspace policy cannot change the viewer.
func TestStoredViewerAfterPolicyChange(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			host, admin, database := newOwnedAuthServerForStore(t, repo)
			_, editor := database.join(t, host.URL, admin, "Editor", "admin")
			before := storedViewer(t, repo, database.key)
			for _, change := range []func() error{
				func() error { return repo.UpdateMemberRole(t.Context(), database.workspaceID, editor.ID, "member") },
				func() error { return repo.SuspendMember(t.Context(), database.workspaceID, editor.ID) },
			} {
				epoch, err := repo.AuthzEpoch(t.Context(), database.workspaceID)
				if err != nil {
					t.Fatal(err)
				}
				ctx := store.WithExpectedAuthzEpoch(store.ContextWithActor(t.Context(), editor), epoch)
				changed := false
				err = repo.MutateWorkspace(workspaceFixtureContext(ctx), database.key, "test.viewer", "", nil, func(data *domain.Bootstrap) error {
					// The full writer has read its role and has yet to open
					// the transaction that checks the admitted epoch.
					if !changed {
						if data.Viewer.ID != editor.ID {
							t.Fatal("wrong callback actor")
						}
						changed = true
						if err := change(); err != nil {
							t.Fatal(err)
						}
					}
					data.Workspace.Name = "Pending edit"
					return nil
				})
				if !changed {
					t.Fatal("did not reach the pending edit")
				}
				if !errors.Is(err, store.ErrResourceAccessChanged) && !errors.Is(err, store.ErrAuthForbidden) {
					t.Fatalf("pending edit returned %v", err)
				}
				if got := storedViewer(t, repo, database.key); got != before {
					t.Fatalf("stored viewer changed to %s", got)
				}
			}
		})
	}
}

func TestStoredViewerWithApplicationActor(t *testing.T) {
	database := newScaleDatabase(t)
	repo, workspace := database.repo, database.key
	app, err := repo.InstallApplication(t.Context(), workspace, domain.ApplicationInstallation{
		ClientID: "viewer-" + workspace, Name: "Editor", InstalledBy: database.users[0].ID,
		Scopes: []string{"read", "write"}, AllPublicTeams: true, Active: true,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	actor := app.User()
	if !actor.App || !actor.Active {
		t.Fatal("expected an active application")
	}
	// An application can author its own edits even before a person has taken over.
	initial := domain.User{ID: "usr_local", Active: true}
	setStoredViewer(t, repo, workspace, initial)
	err = repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), actor)), workspace, "test.viewer", "", nil, func(next *domain.Bootstrap) error {
		if next.Viewer.ID != actor.ID || !next.Viewer.App {
			t.Error("callback lost application attribution")
		}
		next.Workspace.Name = "Application edit"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := storedViewer(t, repo, workspace); got != initial.ID {
		t.Fatalf("application edit stored viewer %s", got)
	}
}

// Someone who leaves is replaced as the stored viewer in the same
// transaction: by the owner, else by the admin who joined first.
func TestDepartedMemberIsReplacedAsStoredViewer(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			host, admin, database := newOwnedAuthServerForStore(t, repo)
			owner := database.users[0]
			_, earlier := database.join(t, host.URL, admin, "Earlier Admin", "admin")
			time.Sleep(2 * time.Millisecond) // joined_at orders the admins
			_, later := database.join(t, host.URL, admin, "Later Admin", "admin")
			members := host.URL + "/api/workspaces/test-workspace/members/"
			for _, leave := range []struct{ name, method, path string }{
				{"suspend", http.MethodPost, "/suspend"},
				{"remove", http.MethodDelete, ""},
				{"erase", http.MethodPost, "/erase"},
			} {
				_, person := database.join(t, host.URL, admin, "Leaving By "+leave.name, "member")
				setStoredViewer(t, repo, database.key, person)
				if status := authRequestStatus(t, admin, leave.method, members+person.ID+leave.path, map[string]any{"confirmation": person.Email}, "test-workspace"); status/100 != 2 {
					t.Fatalf("%s: status %d", leave.name, status)
				}
				if got := storedViewer(t, repo, database.key); got != owner.ID {
					t.Errorf("%s: the stored viewer is %s, want the owner %s", leave.name, got, owner.ID)
				}
			}
			// Somebody else leaving does not touch the root.
			_, other := database.join(t, host.URL, admin, "Bystander", "member")
			head := journalHead(t, repo, database.workspaceID)
			if err := repo.SuspendMember(t.Context(), database.workspaceID, other.ID); err != nil {
				t.Fatal(err)
			}
			if writes := rootWrites(t, repo, database.workspaceID, head); writes != 0 {
				t.Errorf("suspending somebody else wrote the workspace root %d times", writes)
			}
			provisioned, err := repo.CreateSCIMUser(t.Context(), database.workspaceID, store.SCIMUserInput{ExternalID: "ext-" + database.key, UserName: "scim-" + database.key + "@example.test", Email: "scim-" + database.key + "@example.test", DisplayName: "Provisioned", Active: true})
			if err != nil {
				t.Fatal(err)
			}
			database.users = append(database.users, provisioned.User)
			setStoredViewer(t, repo, database.key, provisioned.User)
			if _, err := repo.UpdateSCIMUser(t.Context(), database.workspaceID, provisioned.User.ID, store.SCIMUserInput{ExternalID: "ext-" + database.key, UserName: "scim-" + database.key + "@example.test", Email: "scim-" + database.key + "@example.test", DisplayName: "Provisioned"}); err != nil {
				t.Fatal(err)
			}
			if got := storedViewer(t, repo, database.key); got != owner.ID {
				t.Errorf("deprovisioning: the stored viewer is %s, want the owner %s", got, owner.ID)
			}
			setStoredViewer(t, repo, database.key, provisioned.User)
			if _, err := repo.DeprovisionSCIMUser(t.Context(), database.workspaceID, provisioned.User.ID); err != nil {
				t.Fatal(err)
			}
			if got := storedViewer(t, repo, database.key); got != owner.ID {
				t.Errorf("deleting a provisioned member retained viewer %s", got)
			}
			if err := repo.SuspendMember(t.Context(), database.workspaceID, owner.ID); err != nil {
				t.Fatal(err)
			}
			if got := storedViewer(t, repo, database.key); got != earlier.ID {
				t.Errorf("without an owner the stored viewer is %s, want the earlier admin %s (later: %s)", got, earlier.ID, later.ID)
			}
		})
	}
}

// Taking somebody off a team holds the team's rows and, where triggers write
// the journal, then waits for the workspace row; leaving the workspace takes
// them in the same order.
func TestRemovalDuringTeamMembershipChange(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		if name == "sqlite" {
			continue // one writer at a time
		}
		t.Run(name, func(t *testing.T) {
			host, admin, database := newOwnedAuthServerForStore(t, repo)
			team := authRequest[domain.Team](t, admin, http.MethodPost, host.URL+"/api/workspaces/test-workspace/teams", map[string]any{"name": "Order", "key": "ORD"}, "", http.StatusCreated)
			for _, who := range []string{"the same person", "somebody else"} {
				t.Run(who, func(t *testing.T) {
					_, leaving := database.join(t, host.URL, admin, "Leaving", "member", team.ID)
					taken := leaving
					if who == "somebody else" {
						_, taken = database.join(t, host.URL, admin, "Other", "member", team.ID)
					}
					removed := make(chan error, 1)
					ctx := store.WithTeamMembershipWriteHookForTesting(t.Context(), func() {
						go func() { removed <- repo.RemoveMember(t.Context(), database.workspaceID, leaving.ID) }()
						time.Sleep(time.Second) // until the removal waits for the team's rows
					})
					if err := repo.SetTeamMembership(ctx, database.workspaceID, team.ID, taken.ID, "", false); err != nil {
						t.Errorf("team membership change: %v", err)
					}
					if err := <-removed; err != nil {
						t.Errorf("removal: %v", err)
					}
				})
			}
		})
	}
}

// The stored viewer may have left without being replaced: before leaving did
// that, through a server that does not, or with nobody to follow. The next
// member who edits takes over, once.
func TestDepartedStoredViewerIsReplacedByTheNextEditor(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			host, admin, database := newOwnedAuthServerForStore(t, repo)
			const workspace = "test-workspace"
			team := authRequest[domain.Team](t, admin, http.MethodPost, host.URL+"/api/workspaces/test-workspace/teams", map[string]any{"name": "Departed", "key": "DEP"}, "", http.StatusCreated)
			first, firstUser := database.join(t, host.URL, admin, "First Editor", "member", team.ID)
			second, _ := database.join(t, host.URL, admin, "Second Editor", "member", team.ID)
			_, suspended := database.join(t, host.URL, admin, "Suspended", "member")
			_, removed := database.join(t, host.URL, admin, "Removed", "member")
			members := host.URL + "/api/workspaces/test-workspace/members/"
			if status := authRequestStatus(t, admin, http.MethodPost, members+suspended.ID+"/suspend", nil, workspace); status/100 != 2 {
				t.Fatalf("suspend: status %d", status)
			}
			if status := authRequestStatus(t, admin, http.MethodDelete, members+removed.ID, nil, workspace); status/100 != 2 {
				t.Fatalf("remove: status %d", status)
			}
			teams := []string{team.ID}
			project := authRequest[domain.Project](t, admin, http.MethodPost, host.URL+"/api/projects", map[string]any{"name": "Shared", "teamIds": teams}, workspace, http.StatusCreated)
			document := authRequest[domain.Document](t, admin, http.MethodPost, host.URL+"/api/documents", map[string]any{"title": "Shared", "content": "Body", "teamIds": teams}, workspace, http.StatusCreated)
			for _, edit := range []struct {
				name, method, path string
				status             int
				body               func(turn string) map[string]any
			}{
				{"project summary", http.MethodPatch, "/api/projects/" + project.ID, http.StatusOK, func(turn string) map[string]any { return map[string]any{"summary": "Summary " + turn} }},
				{"saved view", http.MethodPost, "/api/views", http.StatusCreated, func(turn string) map[string]any { return map[string]any{"name": "View " + turn, "scope": "workspace"} }},
				// A save of only title or body never writes the stored viewer.
				{"document icon", http.MethodPatch, "/api/documents/" + document.ID, http.StatusOK, func(turn string) map[string]any { return map[string]any{"title": "Title " + turn, "icon": "Book"} }},
				{"document comment", http.MethodPost, "/api/documents/" + document.ID + "/comments", http.StatusCreated, func(turn string) map[string]any { return map[string]any{"body": "Note " + turn} }},
				{"label", http.MethodPost, "/api/labels", http.StatusCreated, func(turn string) map[string]any {
					return map[string]any{"name": "Label " + turn, "color": "#445566", "teamId": team.ID}
				}},
			} {
				for _, departed := range []domain.User{suspended, removed} {
					setStoredViewer(t, repo, database.key, departed)
					head := journalHead(t, repo, database.workspaceID)
					for turn, client := range []*http.Client{first, second, first} {
						authRequest[any](t, client, edit.method, host.URL+edit.path, edit.body(departed.Name+strconv.Itoa(turn)), workspace, edit.status)
					}
					writes, viewer := rootWrites(t, repo, database.workspaceID, head), storedViewer(t, repo, database.key)
					if writes != 1 || viewer != firstUser.ID {
						t.Errorf("%s after %s left: %d root writes and viewer %s, want one and the first editor %s", edit.name, departed.Name, writes, viewer, firstUser.ID)
					}
				}
			}
		})
	}
}

// Another server learns of the successor from the journal.
func TestPeerFollowsTheReplacedStoredViewer(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	f := scaleNewFixture(t, 0)
	data, _ := f.writer.WorkspaceMetadata(f.workspace)
	email := "peer-" + f.workspace + "@example.test"
	person, err := f.writer.CreateSCIMUser(t.Context(), data.Workspace.ID, store.SCIMUserInput{ExternalID: email, UserName: email, Email: email, DisplayName: "Leaving", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	peerViewer := func() string {
		if err := f.service.syncPeerWorkspace(t.Context(), f.workspace); err != nil {
			t.Fatal(err)
		}
		held, _ := f.peer.WorkspaceMetadata(f.workspace)
		return held.Viewer.ID
	}
	setStoredViewer(t, f.writer, f.workspace, person.User)
	if got := peerViewer(); got != person.User.ID {
		t.Fatalf("the peer holds viewer %s, want %s", got, person.User.ID)
	}
	if err := f.writer.SuspendMember(t.Context(), data.Workspace.ID, person.User.ID); err != nil {
		t.Fatal(err)
	}
	if got := peerViewer(); got != f.owner.ID {
		t.Errorf("after the suspension the peer holds viewer %s, want the owner %s", got, f.owner.ID)
	}
}

// Without sign-in every edit is the server's own viewer's: it takes the root
// over once and stays.
func TestStoredViewerWithoutSignIn(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			database := newScaleDatabaseForStore(t, repo, store.DatabaseConfig{}, false)
			workspace := database.key
			viewer, other := database.users[0], database.users[1]
			if _, status, err := repo.WorkspaceRole(t.Context(), database.workspaceID, viewer.ID); err != nil || status != "active" {
				t.Fatalf("server viewer membership: %q, %v", status, err)
			}
			repo.SetDefaultViewerForTesting(t, viewer)
			setStoredViewer(t, repo, workspace, other)
			ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), viewer))
			if err := repo.MutateWorkspace(ctx, workspace, "test.viewer", "", nil, func(next *domain.Bootstrap) error {
				if next.Viewer.ID != viewer.ID {
					t.Error("callback lost its actor")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := storedViewer(t, repo, workspace); got != other.ID {
				t.Errorf("a signed-in edit by the default user changed the viewer to %s", got)
			}

			handler := newTestHandler(t, &server{store: repo, authDisabled: true, uploadPath: t.TempDir()})
			head := journalHead(t, repo, database.workspaceID)
			for _, name := range []string{"One", "Two"} {
				requestJSON[domain.SavedView](t, handler, http.MethodPost, "/api/views?workspace="+workspace, map[string]any{"name": name, "scope": "workspace"}, http.StatusCreated)
			}
			if writes := rootWrites(t, repo, database.workspaceID, head); writes != 1 {
				t.Errorf("the server's viewer wrote the workspace root %d times, want once", writes)
			}
			if got := storedViewer(t, repo, workspace); got != viewer.ID {
				t.Errorf("the stored viewer is %s, want the server's viewer %s", got, viewer.ID)
			}
		})
	}
}

func integrationNoticeFixture(t *testing.T, authDisabled bool) (*server, http.Handler, *scaleDatabase, []domain.User) {
	t.Helper()
	database := newScaleDatabase(t)
	instance := &server{store: database.repo, authDisabled: authDisabled, uploadPath: t.TempDir()}
	people := []domain.User{}
	for _, name := range []string{"reviewer", "author"} {
		user := database.register(t, "Notice "+name)
		if err := database.repo.EnsureWorkspaceMembership(t.Context(), database.workspaceID, user.ID); err != nil {
			t.Fatal(err)
		}
		people = append(people, user)
	}
	return instance, newHandler(instance), database, people
}

func noticesOf(t *testing.T, database *scaleDatabase, sourceID string) map[string]string {
	t.Helper()
	data, ok := database.repo.BootstrapFor(database.key)
	if !ok {
		t.Fatal("workspace is missing")
	}
	result := map[string]string{}
	for _, item := range data.Notifications {
		if item.SourceID == sourceID {
			result[item.RecipientID] = item.Actor.ID
		}
	}
	return result
}

func TestReviewNoticeGoesToTheNamedReviewers(t *testing.T) {
	event := func(number int, reviewers ...string) externalCodeReviewEvent {
		var event externalCodeReviewEvent
		event.Action, event.Number, event.Title = "open", number, "Add feature"
		event.User.Username = "author-login"
		event.ObjectAttributes.ID, event.ObjectAttributes.IID, event.ObjectAttributes.Title = int64(900+number), number, "Add feature"
		event.ObjectAttributes.URL = "https://gitlab.example.test/acme/app/-/merge_requests/" + strconv.Itoa(number)
		for _, login := range reviewers {
			event.ReviewersGitlab = append(event.ReviewersGitlab, struct {
				Username string `json:"username"`
			}{login})
		}
		return event
	}
	login := func(user domain.User) string { return strings.SplitN(user.Email, "@", 2)[0] }
	deliver := func(t *testing.T, instance *server, database *scaleDatabase, id string, event externalCodeReviewEvent) map[string]string {
		t.Helper()
		if _, err := instance.applyCodeReviewEvent(t.Context(), database.key, "gitlab", id, event); err != nil {
			t.Fatal(err)
		}
		return noticesOf(t, database, id)
	}

	instance, _, database, people := integrationNoticeFixture(t, false)
	viewer := database.users[0]
	reviewer, author := people[0], people[1]
	if got := deliver(t, instance, database, "unknown-author", event(1, login(reviewer))); len(got) != 1 || got[reviewer.ID] != viewer.ID {
		t.Errorf("notices %v, want one to %s shown as %s", got, reviewer.ID, viewer.ID)
	}
	if got := deliver(t, instance, database, "no-reviewer", event(2)); len(got) != 0 {
		t.Errorf("an event without reviewers notified %v", got)
	}
	if _, err := instance.store.UpsertCodeHostAccount(t.Context(), domain.CodeHostAccount{ID: "cha_author_" + database.key, UserID: author.ID, CodeHost: domain.CodeHostGitLab, HostName: "gitlab.example.test", BaseURL: "https://gitlab.example.test", ExternalUserID: author.ID, Login: "author-login", AuthType: domain.CodeHostAuthPAT}); err != nil {
		t.Fatal(err)
	}
	if got := deliver(t, instance, database, "author-only", event(7)); len(got) != 1 || got[author.ID] != author.ID {
		t.Errorf("review without a matched reviewer: notices %v, want the linked author", got)
	}
	if got := deliver(t, instance, database, "known-author", event(3, login(reviewer))); len(got) != 1 || got[reviewer.ID] != author.ID {
		t.Errorf("notices %v, want one to %s shown as the author %s", got, reviewer.ID, author.ID)
	}
	if _, err := instance.store.UpsertCodeHostAccount(t.Context(), domain.CodeHostAccount{ID: "cha_reviewer_" + database.key, UserID: reviewer.ID, CodeHost: domain.CodeHostGitLab, HostName: "gitlab.example.test", BaseURL: "https://gitlab.example.test", ExternalUserID: reviewer.ID, Login: login(author), AuthType: domain.CodeHostAuthPAT}); err != nil {
		t.Fatal(err)
	}
	if got := deliver(t, instance, database, "linked-reviewer", event(6, login(author))); len(got) != 1 || got[reviewer.ID] != author.ID {
		t.Errorf("linked reviewer notices %v, want only %s", got, reviewer.ID)
	}
	if err := instance.store.SuspendMember(t.Context(), database.workspaceID, reviewer.ID); err != nil {
		t.Fatal(err)
	}
	if got := deliver(t, instance, database, "former-only", event(8, login(reviewer))); len(got) != 1 || got[author.ID] != author.ID {
		t.Errorf("only reviewer suspended: notices %v, want the linked author", got)
	}
	if err := instance.store.SuspendMember(t.Context(), database.workspaceID, author.ID); err != nil {
		t.Fatal(err)
	}
	if got := deliver(t, instance, database, "left", event(4, login(reviewer))); len(got) != 0 {
		t.Errorf("a reviewer who left was notified: %v", got)
	}

	open, _, other, people := integrationNoticeFixture(t, true)
	viewer = other.users[0]
	if got := deliver(t, open, other, "open", event(5, login(people[0]))); len(got) != 2 || got[viewer.ID] != viewer.ID || got[people[0].ID] != viewer.ID {
		t.Errorf("without sign-in the notices are %v, want the reviewer and the server's viewer", got)
	}
}

func TestSlackNoticeGoesToTheConnector(t *testing.T) {
	instance, handler, database, people := integrationNoticeFixture(t, false)
	viewer := database.users[0]
	connector := people[0]
	if err := instance.store.MutateWorkspace(workspaceFixtureContext(t.Context()), database.key, "test.slack", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: "integration_slack_notice", Provider: "slack", Name: "Slack", Status: "connected", Config: map[string]string{"signingSecret": "signing-secret"}, ConnectedBy: connector.ID, CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deliver := func(id string) map[string]string {
		t.Helper()
		payload := []byte(`{"type":"event_callback","event_id":"` + id + `","team_id":"T1","event":{"type":"message","user":"U1","text":"hello"}}`)
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, []byte("signing-secret"))
		_, _ = mac.Write([]byte("v0:" + timestamp + ":" + string(payload)))
		request := httptest.NewRequest(http.MethodPost, "/api/integrations/slack/webhook?workspace="+database.key, bytes.NewReader(payload))
		request.Header.Set("X-Slack-Request-Timestamp", timestamp)
		request.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusAccepted {
			t.Fatalf("slack webhook status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		return noticesOf(t, database, id)
	}
	if got := deliver("Ev-connected"); len(got) != 1 || got[connector.ID] != viewer.ID {
		t.Errorf("notices %v, want one to the connector %s", got, connector.ID)
	}
	if err := instance.store.UpdateMemberRole(t.Context(), database.workspaceID, connector.ID, "guest"); err != nil {
		t.Fatal(err)
	}
	if got := deliver("Ev-guest"); len(got) != 1 || got[viewer.ID] != viewer.ID {
		t.Errorf("guest connector: notices %v, want only the stored viewer", got)
	}
	if err := instance.store.UpdateMemberRole(t.Context(), database.workspaceID, connector.ID, "member"); err != nil {
		t.Fatal(err)
	}
	if err := instance.store.SuspendMember(t.Context(), database.workspaceID, connector.ID); err != nil {
		t.Fatal(err)
	}
	if got := deliver("Ev-left"); len(got) != 1 || got[viewer.ID] != viewer.ID {
		t.Errorf("notices %v after the connector left, want one to the stored viewer %s", got, viewer.ID)
	}
}

func TestStoredViewerErasureOrder(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			db := newScaleDatabaseForStore(t, repo, store.DatabaseConfig{}, false)
			person := db.users[1]
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.viewer", "", nil, func(data *domain.Bootstrap) error {
				data.Notifications = append(data.Notifications, domain.Notification{ID: "erase-order", RecipientID: person.ID, CreatedAt: time.Now().UTC()})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			setStoredViewer(t, repo, db.key, person)
			var steps []string
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				q = strings.Replace(q, " FORCE INDEX (PRIMARY)", "", 1)
				switch {
				case strings.Contains(q, "FROM workspace_states WHERE workspace_id=?") && strings.Contains(q, "workspace_key,"):
					steps = append(steps, "root")
				case strings.Contains(q, "FROM workspace_content_records WHERE workspace_key=?") && strings.Contains(q, "owner_id=?") && (strings.Contains(q, "FOR UPDATE") || strings.HasPrefix(q, "DELETE")):
					steps = append(steps, "content")
				case strings.HasPrefix(q, "DELETE FROM team_memberships"), strings.HasPrefix(q, "DELETE FROM workspace_memberships"):
					steps = append(steps, "membership")
				}
			})
			if err := repo.ErasePersonFromWorkspace(ctx, db.key, person.ID); err != nil {
				t.Fatal(err)
			}
			if len(steps) < 4 || steps[0] != "root" || steps[1] != "content" || steps[len(steps)-2] != "membership" || steps[len(steps)-1] != "membership" {
				t.Errorf("erasure order %v", steps)
			}
		})
	}
}

func TestStoredViewerRoleChanges(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			host, admin, db := newOwnedAuthServerForStore(t, repo)
			owner, person := db.users[0], db.users[1]
			check := func(step string) {
				t.Helper()
				if got := storedViewer(t, repo, db.key); got != owner.ID {
					t.Errorf("%s: viewer %s, want %s", step, got, owner.ID)
				}
			}
			setStoredViewer(t, repo, db.key, person)
			authRequest[any](t, admin, http.MethodPatch, host.URL+"/api/workspaces/test-workspace/members/"+person.ID, map[string]any{"role": "guest"}, "test-workspace", http.StatusOK)
			check("role change")
			edit := func(actor domain.User) {
				t.Helper()
				if err := repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), actor)), db.key, "test.viewer", "", nil, func(data *domain.Bootstrap) error {
					if data.Viewer.ID != actor.ID {
						t.Fatal("lost edit actor")
					}
					data.Workspace.Name = actor.Name
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			setStoredViewer(t, repo, db.key, person)
			edit(owner)
			check("edit after an earlier demotion")
			initial := domain.User{ID: "usr_local", Active: true}
			setStoredViewer(t, repo, db.key, initial)
			edit(person)
			if got := storedViewer(t, repo, db.key); got == person.ID {
				t.Error("guest became the viewer")
			}
			setStoredViewer(t, repo, db.key, owner)
			if err := repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithServerViewer(t.Context(), person)), db.key, "test.viewer", "", nil, func(*domain.Bootstrap) error { return nil }); err != nil {
				t.Fatal(err)
			}
			check("guest editing without sign-in")
			input := store.SCIMUserInput{ExternalID: "role-" + db.key, UserName: db.key + "@example.test", Email: db.key + "@example.test", DisplayName: "Directory member", Active: true, RoleExplicit: true, Role: "member"}
			member, err := repo.CreateSCIMUser(t.Context(), db.workspaceID, input)
			if err != nil {
				t.Fatal(err)
			}
			db.users = append(db.users, member.User)
			setStoredViewer(t, repo, db.key, member.User)
			input.Role = "guest"
			if _, err := repo.UpdateSCIMUser(t.Context(), db.workspaceID, member.User.ID, input); err != nil {
				t.Fatal(err)
			}
			check("directory role")
			input.Role = "member"
			if _, err := repo.UpdateSCIMUser(t.Context(), db.workspaceID, member.User.ID, input); err != nil {
				t.Fatal(err)
			}
			setStoredViewer(t, repo, db.key, member.User)
			group, err := repo.CreateSCIMGroup(t.Context(), db.workspaceID, db.key, db.key, "guest")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := repo.ReplaceSCIMGroupMembers(t.Context(), db.workspaceID, group.ID, []string{member.User.ID}); err != nil {
				t.Fatal(err)
			}
			check("directory group")
		})
	}
}

func TestStoredViewerEditStatements(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			db := newScaleDatabaseForStore(t, repo, store.DatabaseConfig{}, false)
			edit := func(actor domain.User, value string) int64 {
				t.Helper()
				var count atomic.Int64
				ctx := store.WithSQLStatementObserver(store.ContextWithActor(t.Context(), actor), func(string) { count.Add(1) })
				if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.viewer", "", nil, func(data *domain.Bootstrap) error {
					if data.Viewer.ID != actor.ID {
						t.Fatal("wrong edit actor")
					}
					data.Workspace.Name = value
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return count.Load()
			}
			edit(db.users[0], "Warm up")
			edit(db.users[1], "Member A")
			same := edit(db.users[0], "Owner B")
			other := edit(db.users[1], "Member C")
			t.Logf("ordinary edit statements: same viewer %d, other editor %d", same, other)
			if same != other {
				t.Errorf("same viewer %d statements, other editor %d", same, other)
			}
			if got := storedViewer(t, repo, db.key); got != db.users[0].ID {
				t.Errorf("viewer changed to %s", got)
			}
		})
	}
}

// The suspension has locked the workspace when the policy transaction takes
// the epoch. Only the committed suspension may publish an event and audit.
func TestStoredViewerSuspensionDeadlock(t *testing.T) {
	if httpAllocationDatabaseFixtureScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("the cycle needs two concurrent row writers")
	}
	db := newScaleDatabase(t)
	handler := db.handler(t, true)
	user := db.users[1].ID
	peer := scaleDB{DB: db.sqlDB(t), driver: db.config.Driver}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	policy, err := peer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Rollback()
	// Make the policy writer the larger transaction for the row-count
	// victim selection. Its changes are rolled back.
	attempts := 0
	done := make(chan error, 1)
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if !strings.HasPrefix(query, "UPDATE workspace_memberships SET status=?") {
			return
		}
		attempts++
		if attempts != 1 {
			return
		}
		updates := 1
		if db.config.Driver == "mysql" {
			updates = 32
		}
		for range updates {
			result, err := policy.ExecContext(ctx, peer.rebind("UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?"), db.workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			if rows, err := result.RowsAffected(); err != nil || rows != 1 {
				t.Fatalf("policy update: rows=%d err=%v", rows, err)
			}
		}
		go func() {
			// Let the suspension start waiting first so it runs the first
			// deadlock check on databases with a per-wait timer.
			time.Sleep(150 * time.Millisecond)
			var id string
			err := policy.QueryRowContext(ctx, peer.rebind("SELECT workspace_id FROM workspace_states WHERE workspace_id=? FOR UPDATE"), db.workspaceID).Scan(&id)
			done <- errors.Join(err, policy.Rollback())
		}()
	})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/workspaces/"+db.key+"/members/"+user+"/suspend", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if attempts == 0 {
		t.Fatalf("suspension did not run, status %d", response.Code)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusNoContent || attempts != 2 {
		t.Fatalf("status %d after %d suspension attempts", response.Code, attempts)
	}
	var events int
	if err := peer.QueryRowContext(ctx, peer.rebind("SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='workspace_member.suspended' AND aggregate_id=?"), db.workspaceID, user).Scan(&events); err != nil {
		t.Fatal(err)
	}
	audits := 0
	for _, entry := range auditLogEntries(db.repo, db.key) {
		if entry.Action == "suspended" && entry.ResourceType == "workspace_member" && entry.ResourceID == user {
			audits++
		}
	}
	if events != 1 || audits != 1 {
		t.Errorf("got %d events, %d audits, want one each", events, audits)
	}
}

func TestStoredViewerFilledByPeer(t *testing.T) {
	stores, configs := configuredTestStores(t)
	for name, repo := range stores {
		t.Run(name, func(t *testing.T) {
			db := newScaleDatabaseForStore(t, repo, configs[name], false)
			setStoredViewer(t, repo, db.key, domain.User{})
			peer := openScaleServerTestStore(t, configs[name])
			if err := peer.ReloadWorkspace(t.Context(), db.key); err != nil {
				t.Fatal(err)
			}
			editor, owner := db.users[1], db.users[0]
			ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), editor))
			filled := false
			err := repo.MutateWorkspace(ctx, db.key, "test.viewer", "", nil, func(data *domain.Bootstrap) error {
				if data.Viewer.ID != editor.ID {
					t.Fatal("missing edit actor")
				}
				data.Workspace.Name = "Edited during handover"
				if !filled {
					filled = true
					setStoredViewer(t, peer, db.key, owner)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := storedViewer(t, repo, db.key); got != owner.ID {
				t.Errorf("viewer %q, want %q", got, owner.ID)
			}
			if data, ok := repo.WorkspaceMetadata(db.key); !ok || data.Workspace.Name != "Edited during handover" {
				t.Error("missing workspace edit")
			}
		})
	}
}

func TestStoredViewerRechecksPendingEditor(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			host, admin, db := newOwnedAuthServerForStore(t, repo)
			for _, action := range []string{"guest", "suspend", "remove"} {
				_, editor := db.join(t, host.URL, admin, "Pending "+action, "member")
				setStoredViewer(t, repo, db.key, domain.User{})
				ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), editor))
				changed := false
				err := repo.MutateWorkspace(ctx, db.key, "test.viewer", "", nil, func(data *domain.Bootstrap) error {
					if data.Viewer.ID != editor.ID {
						t.Fatal("wrong callback actor")
					}
					data.Workspace.Name = "Pending " + action
					if changed {
						return nil
					}
					changed = true
					switch action {
					case "guest":
						return repo.UpdateMemberRole(t.Context(), db.workspaceID, editor.ID, "guest")
					case "suspend":
						return repo.SuspendMember(t.Context(), db.workspaceID, editor.ID)
					default:
						return repo.RemoveMember(t.Context(), db.workspaceID, editor.ID)
					}
				})
				if err != nil || !changed {
					t.Fatalf("%s during edit: %v", action, err)
				}
				if got := storedViewer(t, repo, db.key); got != "" {
					t.Errorf("%s: stored viewer %q, want vacant", action, got)
				}
			}
		})
	}
}
