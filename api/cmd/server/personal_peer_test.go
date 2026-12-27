package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestPersonalRoutesDuringPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	peers.stopListening(1)
	writer, peer := peers.stores[0], peers.servers[1]
	f := scaleCreateFixture(t, writer, peers.servers[0], peers.first)
	key, owner := f.data.Workspace.URLKey, f.data.Viewer
	issue := authRequest[domain.Issue](t, f.admin, "POST", f.host.URL+"/api/issue-records", map[string]string{"title": "Heartbeat", "teamId": f.data.Teams[0].ID}, key, 201)
	member, user := resourceAccessScaleJoin(t, f, "Member", idgen.New("peer-")+"@example.test", "member", f.data.Teams[0].ID)
	_, other := resourceAccessScaleJoin(t, f, "Other", idgen.New("other-")+"@example.test", "member", f.data.Teams[0].ID)
	edit := func(change func(*domain.Bootstrap)) {
		t.Helper()
		if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.personal", "", nil, func(data *domain.Bootstrap) error {
			change(data)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	edit(func(data *domain.Bootstrap) {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["pulse"] = false
		for i := range 2500 {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("background-%d", i), Name: "Other", TeamIDs: []string{f.data.Teams[0].ID}, Description: strings.Repeat("x", 2048)})
		}
	})
	if err := peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if err := writer.RemoveMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	const project, notice, name = "current-project", "current-notice", "New workspace name"
	now := time.Now().UTC()
	edit(func(data *domain.Bootstrap) {
		data.Workspace.Name = name
		data.WorkspaceSettings.FeatureFlags["pulse"] = true
		data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Current", TeamIDs: []string{f.data.Teams[0].ID}, MemberIDs: []string{owner.ID}})
		data.Documents = append(data.Documents, domain.Document{ID: "current-document", Title: "Current", Creator: owner, TeamIDs: []string{f.data.Teams[0].ID}, CreatedAt: now, UpdatedAt: now})
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		data.ProjectUpdates[project] = []domain.ProjectUpdate{{ID: "current-update", ProjectID: project, User: user, Body: "Posted", CreatedAt: now}}
		data.Notifications = append(data.Notifications, domain.Notification{ID: notice, RecipientID: owner.ID, ProjectID: project, SourceType: "project", SourceID: project, CreatedAt: now, UpdatedAt: now})
	})
	if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(key)); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	load := peer.startPeerRefresh(key, func(ctx context.Context, workspace string) error {
		close(started)
		<-release
		return peer.store.ReloadPeerWorkspace(ctx, workspace)
	})
	defer func() {
		close(release)
		<-load.done
		if load.err != nil {
			t.Error(load.err)
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("shared reload did not start")
	}
	// Write on the current server while the other is still installing.
	drafts := f.host.URL + "/api/drafts"
	draft := authRequest[domain.Draft](t, f.admin, "POST", drafts, map[string]string{"type": "issue", "title": "First"}, key, 201)
	authRequest[domain.Draft](t, f.admin, "PATCH", drafts+"/"+draft.ID, map[string]string{"title": "Saved"}, key, 200)
	request := func(client *http.Client, method, path, body string) *http.Request {
		req := httptest.NewRequestWithContext(t.Context(), method, peers.second.URL+path, strings.NewReader(body))
		req.Header.Set("X-Workspace-Key", key)
		req.Header.Set("Content-Type", "application/json")
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		return req
	}
	badge := authRequest[store.NotificationState](t, f.admin, "GET", f.host.URL+"/api/notifications/state", nil, key, http.StatusOK)
	if badge.UnreadCount < 1 || badge.Revision == "" {
		t.Fatal("expected a current unread notification and revision")
	}
	hold := time.After(4 * time.Second)
	var group sync.WaitGroup
	// Draft mutations still need the installed references and preimages.
	for _, write := range []struct{ method, path, body string }{
		{"POST", "/api/drafts", `{"type":"issue","title":"Another"}`},
		{"PATCH", "/api/drafts/" + draft.ID, `{"title":"Edited"}`},
		{"DELETE", "/api/drafts/" + draft.ID, ""},
		{"DELETE", "/api/drafts", ""},
	} {
		req := request(f.admin, write.method, write.path, write.body)
		group.Go(func() {
			w := httptest.NewRecorder()
			peers.second.Config.Handler.ServeHTTP(w, req)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Errorf("%s %s: status %d, expected retryable refusal", write.method, write.path, w.Code)
			}
		})
	}
	heartbeat := "/api/realtime/presence?issues=paged"
	beacon := "/api/realtime/presence?workspace=" + key + "&issues=paged"
	for _, route := range []struct{ path, body string }{
		{"/api/notifications", ""},
		{"/api/notifications/state", ""},
		{"/api/notifications?id=" + notice, ""},
		{"/api/pulse/unread", ""},
		{"/api/pulse/capabilities", ""},
		{"/api/drafts", ""},
		{heartbeat, fmt.Sprintf(`{"clientId":"browser","issueId":%q,"route":"/issues","active":true}`, issue.ID)},
		{beacon, fmt.Sprintf(`{"clientId":"leaving","issueId":%q,"route":"/issues","active":false}`, issue.ID)},
		{"/api/realtime/presence", `{"clientId":"active","documentId":"current-document"}`},
		{"/api/recent", `{"type":"project","id":"current-project"}`},
		{"/api/account/bootstrap", ""},
	} {
		for _, client := range []*http.Client{f.admin, member} {
			method := "GET"
			if route.body != "" {
				method = "POST"
			}
			req := request(client, method, route.path, route.body)
			if route.path == "/api/notifications/state" {
				req.Header.Del("Content-Type")
				req.Header.Set("X-Client-ID", "browser")
			}
			if route.path == heartbeat {
				req.Header.Set("X-Flow-Presence", "minimal")
			} else if route.path == beacon {
				req.Header.Del("X-Workspace-Key")
			}
			group.Go(func() {
				w := httptest.NewRecorder()
				peers.second.Config.Handler.ServeHTTP(w, req)
				removed := client == member
				want := http.StatusOK
				if removed && route.path != "/api/account/bootstrap" {
					want = http.StatusForbidden
				} else if route.path == "/api/recent" || route.path == heartbeat {
					want = http.StatusNoContent
				}
				if w.Code != want {
					t.Errorf("%s removed=%t: status %d, want %d", route.path, removed, w.Code, want)
					return
				}
				if want == http.StatusForbidden {
					if strings.Contains(w.Body.String(), project) || strings.Contains(w.Body.String(), notice) || strings.Contains(w.Body.String(), draft.ID) {
						t.Errorf("%s returned workspace records", route.path)
					}
					return
				}
				decode := func(v any) {
					if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
						t.Errorf("%s: %v", route.path, err)
					}
				}
				switch route.path {
				case "/api/notifications/state":
					var got store.NotificationState
					decode(&got)
					if got.UnreadCount != badge.UnreadCount || got.Revision != badge.Revision || w.Header().Get("Cache-Control") != "no-store" {
						t.Errorf("badge count/revision %d/%s, want %d/%s without caching", got.UnreadCount, got.Revision, badge.UnreadCount, badge.Revision)
					}
				case "/api/account/bootstrap":
					var account domain.AccountBootstrap
					decode(&account)
					if removed {
						if len(account.Workspaces) != 0 || account.LastWorkspaceKey != "" {
							t.Error("bootstrap kept a removed membership")
						}
					} else if len(account.Workspaces) != 1 || account.Workspaces[0].Workspace.Name != name {
						t.Error("bootstrap missed the new name")
					}
				case "/api/notifications", "/api/notifications?id=" + notice:
					var page store.NotificationPage
					decode(&page)
					if !slices.ContainsFunc(page.Notifications, func(n domain.Notification) bool { return n.ID == notice }) || route.path != "/api/notifications" && len(page.Notifications) != 1 {
						t.Error("missing notification for the new project")
					}
				case "/api/pulse/unread":
					var unread struct{ Count int }
					decode(&unread)
					if unread.Count < 1 {
						t.Error("missing project update")
					}
				case "/api/pulse/capabilities":
					var flags map[string]bool
					decode(&flags)
					if _, ok := flags["aiSummaries"]; !ok {
						t.Error("missing Pulse capabilities")
					}
				case "/api/drafts":
					var list []domain.Draft
					decode(&list)
					if !slices.ContainsFunc(list, func(d domain.Draft) bool { return d.ID == draft.ID && d.Title == "Saved" }) {
						t.Error("missing saved draft")
					}
				case "/api/realtime/presence":
					var roster []domain.Presence
					decode(&roster)
					if !slices.ContainsFunc(roster, func(p domain.Presence) bool { return p.ClientID == "active" && p.DocumentID == "current-document" }) {
						t.Error("missing presence on new document")
					}
				}
			})
		}
	}
	group.Wait()
	<-hold
	if state, err := peer.store.WorkspacePeerState(t.Context(), key); err != nil || state.Current {
		t.Fatalf("peer should still be behind: current=%t err=%v", state.Current, err)
	}
	// Only the upsert should remain after the recent target was admitted.
	mux := http.NewServeMux()
	var statements []string
	mux.HandleFunc("POST /api/recent", func(w http.ResponseWriter, r *http.Request) {
		if err := writer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, other.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		ctx := store.WithSQLStatementObserver(r.Context(), func(q string) { statements = append(statements, q) })
		peer.recordRecentResource(w, r.WithContext(ctx))
	})
	w := httptest.NewRecorder()
	peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, request(f.admin, "POST", "/api/recent", `{"type":"document","id":"current-document"}`))
	if w.Code != http.StatusNoContent || len(statements) != 1 || !strings.Contains(statements[0], "INSERT INTO recently_viewed") {
		t.Errorf("recent status %d, handler statements %d", w.Code, len(statements))
	}
	for _, moves := range []int{1, 2} {
		attempts := 0
		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/realtime/presence", func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts <= moves {
				role := "admin"
				if moves == 1 || attempts == 2 {
					role = "member"
				}
				if err := writer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, other.ID, role); err != nil {
					t.Fatal(err)
				}
			}
			peer.updatePresence(w, r)
		})
		w := httptest.NewRecorder()
		req := request(f.admin, "POST", "/api/realtime/presence", fmt.Sprintf(`{"clientId":"later-%d","documentId":"current-document"}`, moves))
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		if attempts != 2 || moves == 1 && (w.Code != 200 || !strings.Contains(w.Body.String(), "later-1")) ||
			moves == 2 && (w.Code != 503 || w.Header().Get("Retry-After") == "") {
			t.Errorf("presence after %d changes: attempts %d status %d", moves, attempts, w.Code)
		}
	}
	roster, err := peer.snapshotPresence(t.Context(), key)
	if err != nil || slices.ContainsFunc(roster, func(p domain.Presence) bool { return p.ClientID == "later-2" }) {
		t.Errorf("unexpected publication after second change: %v", err)
	}
	for _, viewer := range []domain.User{owner, user} {
		recent, err := writer.RecentResources(t.Context(), f.data.Workspace.ID, viewer.ID, 10)
		if slices.ContainsFunc(recent, func(r domain.RecentResource) bool { return r.ResourceID == "current-document" }) != (viewer.ID == owner.ID) {
			t.Error("unexpected recent document")
		}
		if err != nil || slices.ContainsFunc(recent, func(r domain.RecentResource) bool { return r.ResourceID == project }) != (viewer.ID == owner.ID) {
			t.Errorf("unexpected recently viewed projects for %s: %v", viewer.ID, err)
		}
	}
	// A bulk change needs an installation. No project payload should be
	// fetched while waiting for the worker already holding this workspace.
	edit(func(data *domain.Bootstrap) {
		for i := range data.Projects {
			data.Projects[i].Description = "bulk update"
		}
	})
	bodies, snapshots := 0, 0
	before := store.SnapshotRecoveryStatsForTesting()["fullReads"]
	req := request(f.admin, "GET", "/api/pulse/unread", "")
	ctx := store.WithSQLStatementArgsObserverForTesting(req.Context(), func(q string, args []any) {
		if strings.Contains(q, "workspace_authz_epochs") {
			snapshots++
		}
		if !strings.Contains(q, "FROM workspace_metadata_records WHERE") || !slices.Contains(args, any("projects")) {
			return
		}
		switch {
		case strings.Contains(q, "THEN data END") && strings.Contains(q, "record_key IN ("):
			_, keys, _ := strings.Cut(q, "record_key IN (")
			bodies += strings.Count(keys, "?")
		case strings.Contains(q, "THEN data ELSE"), strings.Contains(q, "THEN CAST(data AS BLOB) ELSE"),
			strings.HasPrefix(q, "SELECT SUBSTR("), strings.HasPrefix(q, "SELECT record_key,data "),
			strings.HasPrefix(q, "SELECT record_key,CAST(data AS BLOB) "):
			bodies++
		}
	})
	w = httptest.NewRecorder()
	peers.second.Config.Handler.ServeHTTP(w, req.WithContext(ctx))
	full := store.SnapshotRecoveryStatsForTesting()["fullReads"] - before
	if w.Code != 503 || w.Header().Get("Retry-After") == "" || snapshots == 0 || bodies != 0 || full != 0 {
		t.Errorf("bulk project update: status=%d policy queries=%d project body reads=%d full recoveries=%d", w.Code, snapshots, bodies, full)
	}
}

func TestPersonalInboxFirstInstall(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	peers.stopListening(1)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	key := f.data.Workspace.URLKey
	if peers.stores[1].HasWorkspace(key) {
		t.Fatal("expected a workspace awaiting first installation")
	}
	holdRouteRefresh(t, peers.servers[1], key)
	authRequest[store.NotificationPage](t, f.admin, "GET", peers.second.URL+"/api/notifications", nil, key, http.StatusOK)
	if peers.stores[1].HasWorkspace(key) {
		t.Fatal("Inbox installed the workspace")
	}
}

func TestPersonalReadRetry(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	peers := newScalePeerServers(t)
	peers.stopListening(1)
	writer, peer := peers.stores[0], peers.servers[1]
	f := scaleCreateFixture(t, writer, peers.servers[0], peers.first)
	key := f.data.Workspace.URLKey
	_, other := resourceAccessScaleJoin(t, f, "Other", idgen.New("other-")+"@example.test", "member", f.data.Teams[0].ID)
	if err := peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	get := func(path string, handler http.HandlerFunc, observe func(string)) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		defer holdRouteRefresh(t, peer, key)()
		mux.HandleFunc("GET "+path, handler)
		ctx := store.WithSQLStatementObserver(t.Context(), observe)
		req := httptest.NewRequestWithContext(ctx, "GET", peers.second.URL+path, nil)
		req.Header.Set("X-Workspace-Key", key)
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		return w
	}
	role := "member"
	move := func(t *testing.T) {
		role = map[string]string{"member": "admin", "admin": "member"}[role]
		if err := writer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, other.ID, role); err != nil {
			t.Fatal(err)
		}
	}
	for _, changes := range []int{1, 2} {
		t.Run(fmt.Sprintf("badge-%d", changes), func(t *testing.T) {
			attempts := 0
			w := get("/api/notifications/state", func(w http.ResponseWriter, r *http.Request) {
				attempts++
				if attempts <= changes {
					move(t)
				}
				peer.notificationState(w, r)
			}, nil)
			if attempts != 2 || changes == 1 && w.Code != 200 || changes == 2 && (w.Code != 503 || w.Header().Get("Retry-After") == "") {
				t.Errorf("badge attempts=%d changes=%d status=%d", attempts, changes, w.Code)
			}
		})
		t.Run(fmt.Sprintf("drafts-%d", changes), func(t *testing.T) {
			pages, moved := 0, 0
			w := get("/api/drafts", peer.listDrafts, func(q string) {
				if strings.Contains(q, "field='drafts'") && strings.Contains(q, "ORDER BY collection_order,record_key LIMIT") {
					pages++
				}
				if pages > moved && moved < changes && strings.Contains(q, "workspace_authz_epochs") {
					moved++
					move(t)
				}
			})
			if pages != 2 || moved != changes || changes == 1 && w.Code != 200 || changes == 2 && (w.Code != 503 || w.Header().Get("Retry-After") == "") {
				t.Errorf("draft pages=%d changes=%d status=%d", pages, moved, w.Code)
			}
		})
	}
	t.Run("pulse-release", func(t *testing.T) {
		if err := peer.store.ReloadWorkspace(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		var used []int
		moved := false
		w := get("/api/pulse/unread", func(w http.ResponseWriter, r *http.Request) {
			used = append(used, peer.store.MetadataWorkUsedForTesting())
			peer.getPulseUnread(w, r)
		}, func(q string) {
			if len(used) == 1 && !moved && strings.Contains(q, "FROM auth_sessions s JOIN auth_users") {
				moved = true
				move(t)
			}
		})
		if !moved || w.Code != 200 || len(used) != 2 || used[1] > used[0] {
			t.Errorf("Pulse work at dispatch %v, changed=%t status=%d", used, moved, w.Code)
		}
	})
	t.Run("reused-key", func(t *testing.T) {
		original := len(f.resources.workspaces)
		create := func(urlKey string) domain.Workspace {
			data := authRequest[domain.Bootstrap](t, f.admin, "POST", f.host.URL+"/api/workspaces", map[string]any{"name": "Personal", "urlKey": urlKey, "tutorial": false}, "", 201)
			f.resources.workspaces = append(f.resources.workspaces, data.Workspace.URLKey)
			return data.Workspace
		}
		first := create(normalizeWorkspaceKey(idgen.New("original-")))
		key = first.URLKey
		attempts := 0
		w := get("/api/drafts", func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts != 1 {
				t.Error("dispatched a retry to the replacement workspace")
				return
			}
			moved := authRequest[domain.Bootstrap](t, f.admin, "PATCH", f.host.URL+"/api/workspaces/"+key, map[string]string{"urlKey": normalizeWorkspaceKey(idgen.New("moved-")), "name": "Moved"}, key, 200)
			f.resources.workspaces[original] = moved.Workspace.URLKey
			second := create(key)
			if second.URLKey != key || second.ID == first.ID {
				t.Fatal("key was not reused")
			}
			read := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
			if !peer.retryIssueRead(w, read.request.Context(), read) {
				t.Fatal("retry did not run")
			}
		}, nil)
		if attempts != 1 || w.Code != http.StatusForbidden {
			t.Errorf("reused key: attempts=%d status=%d", attempts, w.Code)
		}
	})
}
