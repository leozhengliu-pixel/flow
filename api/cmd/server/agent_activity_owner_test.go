package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// An activity follows its chat: the chat's owner reads, adds and changes it.
func TestAgentActivitiesFollowTheirSession(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		owner, admin, member := f.principals[2].user, f.principals[0].user, f.principals[4].user
		now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
		prefix := idgen.New("activity-owner-")
		session := domain.AgentSession{ID: prefix + "session", SlugID: prefix + "slug", UserID: owner.ID, Title: "Own chat", CreatedAt: now, UpdatedAt: now}
		removed := domain.AgentSession{ID: prefix + "removed", SlugID: prefix + "removed-slug", UserID: owner.ID, Title: "Removed chat", CreatedAt: now, UpdatedAt: now, DeletedAt: &now}
		byID, bySlug := prefix+"by-id", prefix+"by-slug"
		activities := []domain.AgentActivity{
			{ID: byID, SessionID: session.ID, ActorID: owner.ID, Type: "response", Status: "running", Body: "Reply by session id", CreatedAt: now, UpdatedAt: now},
			{ID: bySlug, SessionID: session.SlugID, ActorID: owner.ID, Type: "response", Status: "running", Body: "Reply by session slug", CreatedAt: now, UpdatedAt: now},
			{ID: prefix + "of-removed", SessionID: removed.ID, ActorID: owner.ID, Type: "response", Status: "running", Body: "Reply of a removed chat", CreatedAt: now, UpdatedAt: now},
		}
		reset := func() {
			t.Helper()
			if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "agent.activity_fixture", session.ID, nil, func(data *domain.Bootstrap) error {
				data.AgentSessions = []domain.AgentSession{session, removed}
				data.AgentActivities = slices.Clone(activities)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		call := func(source *store.SQLiteStore, user domain.User, method, path, id string, body any, handle func(*server, http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
			t.Helper()
			r := f.request(user, nil, body)
			r.Method, r.URL.Path = method, path
			r.SetPathValue("id", id)
			r = r.WithContext(store.WithColdWork(r.Context(), "request"))
			w := httptest.NewRecorder()
			handle(&server{store: source}, w, r)
			return w
		}
		check := func(t *testing.T, name string, response *httptest.ResponseRecorder, sees bool) {
			t.Helper()
			if response.Code != http.StatusOK {
				t.Fatalf("%s status=%d body=%.200s", name, response.Code, response.Body.String())
			}
			for text, want := range map[string]bool{"Reply by session id": sees, "Reply by session slug": sees, "Reply of a removed chat": false} {
				if got := strings.Contains(response.Body.String(), text); got != want {
					t.Errorf("%s contains %q=%t, want %t", name, text, got, want)
				}
			}
		}
		// The registered routes, with real sign-ins.
		signedIn, signedInUser := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Chat owner", prefix+"@example.test", "member", f.public)
		chatOwner := session.UserID
		session.UserID, removed.UserID = signedInUser.ID, signedInUser.ID
		reset()
		for _, path := range []string{"/api/agent/activities", "/api/bootstrap"} {
			check(t, "owner GET "+path, resourceAccessScaleRead(t, f.scalePlatformFixture, signedIn, "", http.MethodGet, path, workspace), true)
			check(t, "other person GET "+path, resourceAccessScaleRead(t, f.scalePlatformFixture, f.admin, "", http.MethodGet, path, workspace), false)
		}
		authRequest[any](t, f.admin, http.MethodPatch, f.host.URL+"/api/agent/activities/"+byID, map[string]any{"body": "Changed"}, workspace, http.StatusNotFound)
		authRequest[any](t, f.admin, http.MethodPost, f.host.URL+"/api/agent/activities", map[string]any{"sessionId": session.ID, "type": "tool"}, workspace, http.StatusNotFound)
		authRequest[domain.AgentActivity](t, signedIn, http.MethodPatch, f.host.URL+"/api/agent/activities/"+byID, map[string]any{"body": "Changed"}, workspace, http.StatusOK)
		authRequest[domain.AgentActivity](t, signedIn, http.MethodPost, f.host.URL+"/api/agent/activities", map[string]any{"sessionId": session.ID, "type": "tool"}, workspace, http.StatusCreated)
		session.UserID, removed.UserID = chatOwner, chatOwner
		for mode, source := range map[string]*store.SQLiteStore{"complete": repo, "bounded": f.probe} {
			t.Run(mode, func(t *testing.T) {
				for _, reader := range []struct {
					name string
					user domain.User
					sees bool
				}{{"owner", owner, true}, {"other member", member, false}, {"workspace admin", admin, false}} {
					reset()
					list := call(source, reader.user, http.MethodGet, "/api/agent/activities", "", nil, (*server).listAgentActivities)
					bootstrap := call(source, reader.user, http.MethodGet, "/api/bootstrap", "", nil, (*server).bootstrap)
					check(t, reader.name+" list", list, reader.sees)
					check(t, reader.name+" bootstrap", bootstrap, reader.sees)
					want := http.StatusNotFound
					if reader.sees {
						want = http.StatusOK
					}
					for _, id := range []string{byID, bySlug} {
						reset()
						before := recordHash(t, repo, workspace, "agentActivities", id)
						changed := call(source, reader.user, http.MethodPatch, "/api/agent/activities/"+id, id, map[string]any{"body": "Changed"}, (*server).updateAgentActivity)
						if changed.Code != want {
							t.Errorf("%s changes %s: status=%d, want %d", reader.name, id, changed.Code, want)
						}
						if stored := recordHash(t, repo, workspace, "agentActivities", id) != before; stored != reader.sees {
							t.Errorf("%s changes %s: stored=%t, want %t", reader.name, id, stored, reader.sees)
						}
					}
				}
			})
		}
		// Adding needs the complete workspace image.
		for _, writer := range []struct {
			name   string
			user   domain.User
			status int
		}{{"owner", owner, http.StatusCreated}, {"other member", member, http.StatusNotFound}, {"workspace admin", admin, http.StatusNotFound}} {
			for _, ref := range []string{session.ID, session.SlugID} {
				reset()
				created := call(repo, writer.user, http.MethodPost, "/api/agent/activities", "", map[string]any{"sessionId": ref, "type": "tool", "body": "Added"}, (*server).createAgentActivity)
				if created.Code != writer.status {
					t.Errorf("%s adds to %s: status=%d, want %d", writer.name, ref, created.Code, writer.status)
				}
			}
		}
	}
}
