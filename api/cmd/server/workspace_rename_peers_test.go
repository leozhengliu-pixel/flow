package main

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestWorkspaceRenameBack(t *testing.T)      { checkWorkspaceRename(t, "back") }
func TestWorkspaceRenameOnce(t *testing.T)      { checkWorkspaceRename(t, "once") }
func TestWorkspaceRenameReusedKey(t *testing.T) { checkWorkspaceRename(t, "reuse") }

func checkWorkspaceRename(t *testing.T, move string) {
	for _, mode := range []string{"peer", "missed", "single"} {
		t.Run(mode, func(t *testing.T) {
			var f scalePlatformFixture
			var reader *server
			var base string
			var peers peerServers
			if mode == "single" {
				f = resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
				reader, base = f.service, f.host.URL
			} else {
				peers = newScalePeerServers(t)
				f = scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
				reader, base = peers.servers[1], peers.second.URL
			}
			// Use URL keys that round-trip through the HTTP handler.
			create := func(key, name string) domain.Bootstrap {
				data := authRequest[domain.Bootstrap](t, f.admin, "POST", f.host.URL+"/api/workspaces", map[string]any{"urlKey": key, "name": name, "tutorial": false}, "", 201)
				f.resources.workspaces = append(f.resources.workspaces, data.Workspace.URLKey)
				return data
			}
			originalIndex := len(f.resources.workspaces)
			f.data = create(normalizeWorkspaceKey(idgen.New("first-")), "Original")
			a, b := f.data.Workspace.URLKey, normalizeWorkspaceKey(idgen.New("next-"))
			member, user := resourceAccessScaleJoin(t, f, "Second admin", idgen.New("rename-")+"@example.test", "admin", f.data.Teams[0].ID)
			newProject := func(base, key, team, name string) domain.Project {
				return authRequest[domain.Project](t, f.admin, "POST", base+"/api/projects", map[string]any{"name": name, "teamIds": []string{team}}, key, 201)
			}
			stream := openScopeStream(t, f.admin, base, a, "", "")
			project := newProject(f.host.URL, a, f.data.Teams[0].ID, "Before")
			stream.waitFor(t, project.ID)
			const settings = "/api/workspace/preferences"
			const audit = "/api/workspace/audit-log/types"
			preferences := authRequest[domain.WorkspaceSettings](t, f.admin, "GET", base+settings, nil, a, 200)
			authRequest[any](t, member, "GET", base+audit, nil, a, 200)
			checkProject := func(base, key string, want domain.Project) {
				t.Helper()
				page := authRequest[store.ProjectRecordPage](t, f.admin, "GET", base+"/api/projects", nil, key, 200)
				if !slices.ContainsFunc(page.Items, func(p domain.Project) bool { return p.ID == want.ID && p.Name == want.Name }) {
					t.Errorf("project %q missing from directory", want.Name)
				}
			}
			checkProject(base, a, project)
			if mode == "missed" {
				peers.stopListening(1)
			}
			state := func(key string) store.PeerWorkspaceState {
				t.Helper()
				got, err := reader.store.WorkspacePeerState(t.Context(), key)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("key=%s SQL=%d installed=%d current=%t epoch=%s event=%d", key, got.MetadataRevision, got.InstalledRevision, got.Current, got.AuthzEpoch, got.EventHead)
				return got
			}
			before := state(a)
			if !before.Current || before.WorkspaceID != f.data.Workspace.ID || before.MetadataRevision < 2 {
				t.Fatal("reader did not install the original workspace")
			}
			rename := func(from, to string) {
				t.Helper()
				got := authRequest[domain.Bootstrap](t, f.admin, "PATCH", f.host.URL+"/api/workspaces/"+from, map[string]string{"urlKey": to, "name": "Moved"}, from, 200)
				f.resources.workspaces[originalIndex] = got.Workspace.URLKey
				if got.Workspace.ID != before.WorkspaceID || got.Workspace.URLKey != to {
					t.Fatal("unexpected workspace after rename")
				}
			}
			var client string
			var saved <-chan struct{}
			if move == "reuse" && mode != "single" {
				// Leave the grant pending until the rename, even if a member refresh is running.
				func() {
					applicationWebhookReconcile.Lock()
					defer applicationWebhookReconcile.Unlock()
					client = seedRenameWebhook(t, f.repository, f.data)
					saved = watchRenameWebhook(t, f.repository, b, f.service.publishRealtime)
					rename(a, b)
				}()
			} else {
				rename(a, b)
			}
			if _, ok := f.service.webhookReconciles.Load(applicationReconcileKey{b, false}); !ok {
				t.Error("rename did not schedule a webhook refresh at the new key")
			}
			movedAt := time.Now()
			if _, err := reader.store.WorkspacePeerState(t.Context(), a); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("previous key in SQL: %v", err)
			}
			moved := state(b)
			if moved.WorkspaceID != before.WorkspaceID || moved.MetadataRevision <= before.MetadataRevision {
				t.Error("metadata revision did not advance on rename")
			}
			if saved != nil {
				// Check the rename itself before the role change schedules another refresh.
				checkRenameWebhook(t, saved, reader.store, f.data, b, client)
			}
			wantFlag := !preferences.FeatureFlags["coding-sessions"]
			authRequest[domain.WorkspaceSettings](t, f.admin, "PATCH", f.host.URL+settings, map[string]any{"featureFlags": map[string]bool{"coding-sessions": wantFlag}}, b, 200)
			project = authRequest[domain.Project](t, f.admin, "PATCH", f.host.URL+"/api/projects/"+project.ID, map[string]string{"name": "After"}, b, 200)
			authRequest[domain.WorkspaceMember](t, f.admin, "PATCH", f.host.URL+"/api/workspaces/"+b+"/members/"+user.ID, map[string]string{"role": "member"}, b, 200)
			edited := state(b)
			key := b
			if move == "back" {
				rename(b, a)
				key = a
				back := state(a)
				if back.WorkspaceID != before.WorkspaceID || back.MetadataRevision <= edited.MetadataRevision {
					t.Error("metadata revision did not advance on return")
				}
			}
			var other domain.Bootstrap
			if move == "reuse" {
				other = create(a, "Replacement")
				if got := state(a); got.WorkspaceID == before.WorkspaceID || got.WorkspaceID != other.Workspace.ID {
					t.Fatal("expected a new workspace at the previous key")
				}
			}
			checkOld := func() {
				t.Helper()
				for _, path := range []string{settings, "/api/projects", audit} {
					code, _, err := activationRequest[any](t.Context(), member, "GET", base+path, a, nil)
					t.Logf("GET previous key %s status=%d after %v", path, code, time.Since(movedAt))
					if err != nil || code != http.StatusNotFound && code != http.StatusForbidden {
						t.Errorf("previous key %s status=%d err=%v", path, code, err)
					}
				}
			}
			if move != "back" {
				t.Logf("previous key resident before requests=%t", reader.store.HasWorkspace(a))
				checkOld()
				code, _, err := activationRequest[any](t.Context(), member, "PATCH", base+"/api/projects/"+project.ID, a, map[string]string{"name": "Previous key"})
				t.Logf("PATCH previous key status=%d", code)
				if err != nil || code != 404 && code != 403 {
					t.Errorf("previous key write status=%d err=%v", code, err)
				}
			}
			got := authRequest[domain.WorkspaceSettings](t, f.admin, "GET", base+settings, nil, key, 200)
			if got.FeatureFlags["coding-sessions"] != wantFlag {
				t.Error("settings did not follow workspace")
			}
			checkProject(base, key, project)
			previous, want := a, before.WorkspaceID
			if move == "back" {
				previous = b
			} else if move == "reuse" {
				want = ""
			}
			link := authRequest[struct {
				RenamedWorkspaceID string `json:"renamedWorkspaceId"`
			}](t, member, "GET", base+"/api/account/bootstrap?previousKey="+previous, nil, "", 200)
			if link.RenamedWorkspaceID != want {
				t.Errorf("previous workspace link resolved to %q, want %q", link.RenamedWorkspaceID, want)
			}
			authRequest[any](t, member, "GET", base+audit, nil, key, 403)
			if current := state(key); !current.Current || current.WorkspaceID != before.WorkspaceID {
				t.Error("reader did not install current workspace")
			}
			live := openScopeStream(t, f.admin, base, key, "", "")
			written := newProject(base, key, f.data.Teams[0].ID, "From reader")
			checkProject(f.host.URL, key, written)
			live.waitFor(t, written.ID)
			changed := func() bool {
				return stream.ended() || stream.names("workspace.resync_required") || stream.names("workspace.updated")
			}
			switch move {
			case "back":
				scopeWait(t, "original stream update", func() bool {
					return stream.ended() || stream.names("workspace.resync_required") || stream.names(written.ID)
				})
			case "once":
				for !changed() && time.Since(movedAt) < streamCredentialSweep+streamCredentialReadTimeout {
					time.Sleep(50 * time.Millisecond)
				}
				checkOld()
				t.Logf("previous key resident after sweep=%t", reader.store.HasWorkspace(a))
				if !changed() {
					t.Error("original stream has no rename or resync after credential sweep")
				}
				if mode == "missed" {
					if err := reader.store.ReloadAllWorkspaces(t.Context()); err != nil {
						t.Fatal(err)
					}
					if reader.store.HasWorkspace(a) {
						t.Error("catalog reload retained the previous key")
					}
					authRequest[any](t, f.admin, "GET", base+settings, nil, a, 404)
				}
			case "reuse":
				data := authRequest[domain.Bootstrap](t, f.admin, "GET", base+"/api/bootstrap", nil, a, 200)
				if data.Workspace.ID != other.Workspace.ID || data.Workspace.Name != "Replacement" || len(data.Projects) != 0 {
					t.Error("expected independent replacement workspace")
				}
				if saved != nil {
					checkReplacementWebhooks(t, reader.store, a, b, client)
					for _, workspace := range []domain.Workspace{{ID: before.WorkspaceID, URLKey: b}, other.Workspace} {
						read, found, err := reader.store.BeginApplicationWebhookReconcileRead(t.Context(), workspace.URLKey, false)
						if err != nil || !found {
							t.Fatalf("peer hook read at %s: found=%t err=%v", workspace.URLKey, found, err)
						}
						hasHook := slices.ContainsFunc(read.Data.Webhooks, func(h domain.Webhook) bool { return h.ApplicationClientID == client })
						id := read.Data.Workspace.ID
						read.Close()
						if id != workspace.ID || hasHook != (id == before.WorkspaceID) {
							t.Errorf("unexpected peer webhook ownership at %s", workspace.URLKey)
						}
					}
				}
				checkReplacementStream(t, reader, f, base, stream, other, newProject, checkProject)
			}
			t.Logf("stream ended=%t resync=%t updated=%t project=%t elapsed=%v", stream.ended(), stream.names("workspace.resync_required"), stream.names("workspace.updated"), stream.names(written.ID), time.Since(movedAt))
		})
	}
}

// Both subscriptions belong to the same owner. The workspace IDs differ.
// Check delivery on both sides of the original stream's sequence number.
func checkReplacementStream(t *testing.T, reader *server, f scalePlatformFixture, base string, original *scopeStream, other domain.Bootstrap,
	newProject func(string, string, string, string) domain.Project, checkProject func(string, string, domain.Project)) {
	a := other.Workspace.URLKey
	replacement := openScopeStream(t, f.admin, base, a, "", "")
	hub := reader.realtime
	hub.mu.Lock()
	var last int64
	if order := hub.order[a]; order != nil {
		last = order.last
	}
	hub.mu.Unlock()
	first := newProject(base, a, other.Teams[0].ID, "Replacement project")
	checkProject(f.host.URL, a, first)
	scopeWait(t, "first replacement event", func() bool { return replacement.names(first.ID) || replacement.names("workspace.resync_required") })
	if !replacement.names(first.ID) {
		t.Error("new subscription did not receive its first project")
	}
	t.Logf("previous sequence=%d first replacement event delivered=%t resync=%t", last, replacement.names(first.ID), replacement.names("workspace.resync_required"))
	// Each new project advances the replacement's own event sequence.
	// The test fixture has only the invitation, join and initial project.
	created := first
	for i := int64(0); i < last; i++ {
		created = newProject(base, a, other.Teams[0].ID, "Next project "+strconv.FormatInt(i, 10))
	}
	replacement.waitFor(t, created.ID)
	scopeWait(t, "original subscription closure or delivery", func() bool { return original.ended() || original.names(created.ID) })
	if original.names(first.ID) || original.names(created.ID) {
		t.Error("original subscription received a project from a different workspace")
	}
}

func seedRenameWebhook(t *testing.T, repo *store.SQLiteStore, data domain.Bootstrap) string {
	t.Helper()
	client := idgen.New("rename-client-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), data.Workspace.URLKey, "application_grants.seed", "", nil, func(next *domain.Bootstrap) error {
		next.OAuthApplications = append(next.OAuthApplications, domain.OAuthApplication{
			ID: "app-" + client, ClientID: client, Name: client, CreatorID: data.Viewer.ID,
			WebhookEnabled: true, WebhookURL: "https://hooks.example.test/" + client, WebhookResourceTypes: []string{"Issue"},
		})
		next.OAuthAuthorizations = append(next.OAuthAuthorizations, domain.OAuthAuthorization{
			ID: "grant-" + client, ClientID: client, UserID: data.Viewer.ID, Scopes: []string{"read"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return client
}

func watchRenameWebhook(t *testing.T, writer *store.SQLiteStore, key string, publish func(string, domain.RealtimeEvent)) <-chan struct{} {
	t.Helper()
	saved := make(chan struct{}, 1)
	writer.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		if publish != nil {
			publish(workspace, event)
		}
		if workspace == key && event.Type == "webhook.updated" && event.AggregateID == "application_webhooks" {
			select {
			case saved <- struct{}{}:
			default:
			}
		}
	})
	t.Cleanup(func() { writer.SetRealtimeSink(publish) })
	return saved
}

func checkRenameWebhook(t *testing.T, saved <-chan struct{}, reader *store.SQLiteStore, original domain.Bootstrap, key, client string) {
	t.Helper()
	select {
	case <-saved:
	case <-time.After(10 * time.Second):
		t.Fatal("no managed webhook saved after rename")
	}
	ctx := store.WithDeliveryWorkspace(t.Context(), original.Workspace.ID)
	hook, err := reader.WebhookForDelivery(ctx, key, managedWebhookID(key, client))
	if err != nil || hook.ApplicationClientID != client || hook.URL != "https://hooks.example.test/"+client || !hook.Enabled || !slices.Contains(hook.TeamIDs, original.Teams[0].ID) {
		t.Fatalf("expected the original workspace's application and team at the new key, err=%v", err)
	}
}

func checkReplacementWebhooks(t *testing.T, reader *store.SQLiteStore, old, moved, client string) {
	t.Helper()
	for _, key := range []string{old, moved} {
		if _, err := reader.WebhookForDelivery(t.Context(), old, managedWebhookID(key, client)); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("expected no original webhook on the replacement, err=%v", err)
		}
	}
}

func TestApplicationWebhookReusedWorkspaceKey(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	owner, original := realtimeScaleOwnedWorkspace(t, repo)
	resources := platformDatabaseFixtureScaleTrackResources(t, repo)
	s := &server{store: repo}
	defer func() { <-s.backgroundWork().stop() }()
	old, moved := original.Workspace.URLKey, original.Workspace
	moved.URLKey = idgen.New("moved-")
	client := seedRenameWebhook(t, repo, original)
	saved := watchRenameWebhook(t, repo, moved.URLKey, nil)
	// The first lock is the managed hook write, after the grant and team reads.
	repo.SetWorkspaceCoordinator(&deliveryOutcomesCoordinator{before: func(lock int) {
		if lock != 1 {
			return
		}
		if _, err := repo.UpdateWorkspace(workspaceFixtureContext(t.Context()), old, moved); err != nil {
			t.Fatal(err)
		}
		resources.workspaces = append(resources.workspaces, moved.URLKey)
		if _, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), owner), "Replacement", old, "us"); err != nil {
			t.Fatal(err)
		}
	}})
	s.reconcileApplicationWebhooks(t.Context(), old)
	if len(resources.workspaces) != 1 {
		t.Fatal("did not reach the managed hook write")
	}
	checkReplacementWebhooks(t, repo, old, moved.URLKey, client)
	if _, ok := s.webhookReconciles.Load(applicationReconcileKey{moved.URLKey, false}); !ok {
		t.Fatal("no refresh scheduled for the original workspace")
	}
	checkRenameWebhook(t, saved, repo, original, moved.URLKey, client)
}
