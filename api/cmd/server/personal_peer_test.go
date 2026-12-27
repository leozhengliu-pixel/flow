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
	for _, route := range []struct{ path, body string }{
		{"/api/notifications", ""},
		{"/api/notifications?id=" + notice, ""},
		{"/api/pulse/unread", ""},
		{"/api/pulse/capabilities", ""},
		{"/api/drafts", ""},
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
			group.Go(func() {
				w := httptest.NewRecorder()
				peers.second.Config.Handler.ServeHTTP(w, req)
				removed := client == member
				want := http.StatusOK
				if removed && route.path != "/api/account/bootstrap" {
					want = http.StatusForbidden
				} else if route.path == "/api/recent" {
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
	// Change another member's role after workspace admission. The document
	// stays visible, but both writes must check the admitted policy again.
	for _, tc := range []struct {
		path, role, body string
		handle           http.HandlerFunc
	}{
		{"/api/recent", "admin", `{"type":"document","id":"current-document"}`, peer.recordRecentResource},
		{"/api/realtime/presence", "member", `{"clientId":"later","documentId":"current-document"}`, peer.updatePresence},
	} {
		mux := http.NewServeMux()
		dispatched := false
		mux.HandleFunc("POST "+tc.path, func(w http.ResponseWriter, r *http.Request) {
			dispatched = true
			if err := writer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, other.ID, tc.role); err != nil {
				t.Fatal(err)
			}
			tc.handle(w, r)
		})
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, request(f.admin, "POST", tc.path, tc.body))
		if !dispatched || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s after policy change: dispatched=%t, status %d", tc.path, dispatched, w.Code)
		}
	}
	for _, viewer := range []domain.User{owner, user} {
		recent, err := writer.RecentResources(t.Context(), f.data.Workspace.ID, viewer.ID, 10)
		if slices.ContainsFunc(recent, func(r domain.RecentResource) bool { return r.ResourceID == "current-document" }) {
			t.Error("recent document committed across a policy change")
		}
		if err != nil || slices.ContainsFunc(recent, func(r domain.RecentResource) bool { return r.ResourceID == project }) != (viewer.ID == owner.ID) {
			t.Errorf("unexpected recently viewed projects for %s: %v", viewer.ID, err)
		}
	}
}
