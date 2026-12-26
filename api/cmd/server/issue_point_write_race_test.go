package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestMySQLIssuePatchConcurrentWorkspaceWrite(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("requires a disposable MySQL test database")
	}
	documentReadAuthorityEnv(t)
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	database := metadataPrepareDatabase(t)
	repo, err := store.OpenDatabase(database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	team := f.data.Teams[0].ID
	member, user := resourceAccessScaleJoin(t, f, "Issue writer", idgen.New("issue-patch-race-")+"@example.test", "member", team)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Concurrent issue edit", "teamId": team}, workspace, http.StatusCreated)
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
		map[string]any{"title": "Concurrent document edit", "teamIds": []string{team}}, workspace, http.StatusCreated)
	other := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Other issue", "teamId": team}, workspace, http.StatusCreated)
	comment := authRequest[domain.Comment](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records/"+other.ID+"/comments",
		map[string]string{"body": "Other issue comment"}, workspace, http.StatusCreated)
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "epoch-race"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	handler := newTestHandler(t, &server{store: view, uploadPath: t.TempDir(), coordinator: coordinator})
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	request := func(ctx context.Context, client *http.Client, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", workspace)
		if path == "/api/bootstrap" {
			r.Header.Set("X-Flow-Projection", "issue-detail")
		}
		for _, cookie := range client.Jar.Cookies(origin) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	storedIssue := func(t *testing.T) domain.Issue {
		t.Helper()
		stored, err := repo.IssueRecord(t.Context(), workspace, issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	const stampQuery = "m.generation,m.enabled FROM workspace_states"
	epoch := func(t *testing.T) string {
		t.Helper()
		current, err := view.AuthzEpoch(t.Context(), workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	edit := 0
	editOtherRecords := func(t *testing.T) {
		t.Helper()
		before := epoch(t)
		edit++
		for _, change := range []struct{ path, body string }{
			{"/api/documents/" + doc.ID, fmt.Sprintf(`{"title":"Unrelated document title %d"}`, edit)},
			{"/api/issue-records/" + other.ID, fmt.Sprintf(`{"title":"Unrelated issue title %d"}`, edit)},
			{"/api/issue-records/" + other.ID + "/comments/" + comment.ID, fmt.Sprintf(`{"body":"Unrelated comment %d"}`, edit)},
		} {
			w := request(t.Context(), f.admin, http.MethodPatch, change.path, change.body)
			if w.Code != http.StatusOK {
				t.Fatalf("concurrent PATCH %s = %d: %s", change.path, w.Code, w.Body)
			}
			if after := epoch(t); after != before {
				t.Fatalf("concurrent PATCH %s advanced the epoch: %q -> %q", change.path, before, after)
			}
		}
	}
	path := "/api/issue-records/" + issue.Identifier
	for _, route := range []string{path, "/api/teams", "/api/users", "/api/workflow-states", "/api/issue-labels", "/api/resource-windows/members", "/api/bootstrap", "/api/bootstrap?general=true"} {
		t.Run("GET "+route, func(t *testing.T) {
			checks, writes := 0, 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.Contains(query, stampQuery) {
					checks++
					if checks == 2 {
						editOtherRecords(t)
						writes++
					}
				}
			})
			w := request(ctx, member, http.MethodGet, route, "")
			if writes != 1 || w.Code != http.StatusOK {
				t.Fatalf("after %d concurrent writes (%d checks), GET %s = %d: %.256s", writes, checks, route, w.Code, w.Body.String())
			}
		})
	}
	for _, test := range []struct {
		name                string
		check, wantStatus   int
		revoke, insideWrite bool
		continuous, atLock  bool
	}{
		{name: "source replaced", check: 1, wantStatus: http.StatusOK},
		{name: "live preflight", check: 2, wantStatus: http.StatusOK},
		{name: "handler validation", check: 1, wantStatus: http.StatusOK, atLock: true},
		{name: "continuous unrelated writes", check: 1, wantStatus: http.StatusOK, continuous: true},
		{name: "team membership revoked", check: 1, wantStatus: http.StatusForbidden, revoke: true},
		{name: "team membership revoked inside write", check: 1, wantStatus: http.StatusForbidden, revoke: true, insideWrite: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.revoke {
				if err := view.SetTeamMembership(t.Context(), workspaceID, team, user.ID, "member", true); err != nil {
					t.Fatal(err)
				}
			}
			beforeIssue := storedIssue(t)
			checks, writes, stamps := 0, 0, 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.Contains(query, stampQuery) {
					stamps++
				}
				match := stampQuery
				if test.revoke || test.atLock {
					// The PATCH has passed its preflight and is about to take its
					// first row lock. Once it holds the epoch, the revocation
					// would wait for the request that is waiting for it.
					match = " FOR "
				}
				if test.insideWrite {
					// A priority-only PATCH holds the epoch shared. Revoke just
					// before that read, while the membership change can still commit.
					match = "FROM workspace_authz_epochs WHERE workspace_id=? FOR SHARE"
				}
				if !strings.Contains(query, match) {
					return
				}
				checks++
				if checks != test.check && !(test.continuous && checks == test.check+1) {
					return
				}
				writes++
				if test.revoke {
					before := epoch(t)
					if err := repo.SetTeamMembership(t.Context(), workspaceID, team, user.ID, "member", false); err != nil {
						t.Fatal(err)
					}
					after := epoch(t)
					if after == before {
						t.Fatal("team membership revocation left the epoch unchanged")
					}
					t.Logf("revoked after %d policy reads, epoch %s -> %s, before %.200s", stamps, before, after, strings.Join(strings.Fields(query), " "))
					return
				}
				editOtherRecords(t)
			})
			priority := beforeIssue.Priority%4 + 1
			body := fmt.Sprintf(`{"priority":%d,"expectedVersion":%d}`, priority, beforeIssue.Version)
			w := request(ctx, member, http.MethodPatch, path, body)
			after := storedIssue(t)
			t.Logf("%s: after %d concurrent writes, issue PATCH = %d", test.name, writes, w.Code)
			if writes == 0 || test.continuous && writes != 2 || w.Code != test.wantStatus {
				t.Fatalf("after %d concurrent writes, issue PATCH = %d (Retry-After %q): %s; stored priority=%d version=%d", writes, w.Code, w.Header().Get("Retry-After"), w.Body, after.Priority, after.Version)
			}
			if w.Code == http.StatusOK {
				if after.Priority != priority || after.Version != beforeIssue.Version+1 {
					t.Fatalf("issue PATCH did not save exactly once: priority=%d version=%d", after.Priority, after.Version)
				}
				return
			}
			if after.Priority != beforeIssue.Priority || after.Version != beforeIssue.Version {
				t.Fatal("the refused PATCH changed the issue")
			}
		})
	}
	// The PATCH holds the epoch: a revocation waits for it and applies to the
	// next request. It runs beside the PATCH, which goes on once the database
	// shows the wait.
	t.Run("team membership revoked after the policy check", func(t *testing.T) {
		if err := view.SetTeamMembership(t.Context(), workspaceID, team, user.ID, "member", true); err != nil {
			t.Fatal(err)
		}
		before, beforeEpoch := storedIssue(t), epoch(t)
		revoked := make(chan error, 1)
		locked, started := false, false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if locked && !started {
				started = true
				go func() {
					revoked <- repo.SetTeamMembership(t.Context(), workspaceID, team, user.ID, "member", false)
				}()
				awaitMySQLEpochWait(t, database.URL)
			}
			locked = locked || strings.Contains(query, "FROM workspace_authz_epochs WHERE workspace_id=? FOR SHARE")
		})
		patch := func(ctx context.Context, issue domain.Issue) *httptest.ResponseRecorder {
			return request(ctx, member, http.MethodPatch, path, fmt.Sprintf(`{"priority":%d,"expectedVersion":%d}`, issue.Priority%4+1, issue.Version))
		}
		w := patch(ctx, before)
		if !started {
			t.Fatalf("the PATCH never held the epoch: %d: %.256s", w.Code, w.Body.String())
		}
		if err := <-revoked; err != nil {
			t.Fatal(err)
		}
		after := storedIssue(t)
		if w.Code != http.StatusOK || after.Version != before.Version+1 || after.Priority != before.Priority%4+1 {
			t.Fatalf("PATCH before the revocation = %d: %.256s; stored priority=%d version=%d", w.Code, w.Body.String(), after.Priority, after.Version)
		}
		if epoch(t) == beforeEpoch {
			t.Fatal("team membership revocation left the epoch unchanged")
		}
		if w := patch(t.Context(), after); w.Code != http.StatusForbidden {
			t.Fatalf("PATCH after the revocation = %d: %.256s", w.Code, w.Body.String())
		}
		if stored := storedIssue(t); stored.Version != after.Version {
			t.Fatal("the refused PATCH changed the issue")
		}
	})
	t.Run("peer updated directory and member window", func(t *testing.T) {
		before := epoch(t)
		// This writer does not publish its installed copy to view.
		authRequest[domain.Document](t, f.admin, http.MethodPatch, f.host.URL+"/api/documents/"+doc.ID,
			map[string]string{"title": "Written on peer"}, workspace, http.StatusOK)
		if epoch(t) != before {
			t.Fatal("peer document title advanced the epoch")
		}
		for _, route := range []string{"/api/resource-windows/members?collection=members&limit=50", "/api/teams"} {
			w := request(t.Context(), member, http.MethodGet, route, "")
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s on stale replica = %d: %.256s", route, w.Code, w.Body.String())
			}
		}
	})
	t.Run("general bootstrap session revoked before delivery", func(t *testing.T) {
		var session string
		for _, cookie := range member.Jar.Cookies(origin) {
			if cookie.Name == sessionCookieName {
				session = cookie.Value
			}
		}
		if session == "" {
			t.Fatal("missing member session")
		}
		revoked := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if !revoked && strings.Contains(query, "SELECT s.user_id,s.expires_at,u.active FROM auth_sessions") {
				revoked = true
				if err := repo.Logout(t.Context(), session); err != nil {
					t.Fatal(err)
				}
			}
		})
		w := request(ctx, member, http.MethodGet, "/api/bootstrap?general=true", "")
		if !revoked || w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), doc.ID) {
			t.Fatalf("general bootstrap after revocation = %d, interleaved=%t: %.256s", w.Code, revoked, w.Body.String())
		}
	})
}

// awaitMySQLEpochWait returns once a transaction of this database waits for a
// policy epoch row.
func awaitMySQLEpochWait(t *testing.T, databaseURL string) {
	t.Helper()
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", parsed.User.String()+"@tcp("+parsed.Host+")/")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for waits := 0; waits == 0; time.Sleep(10 * time.Millisecond) {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM performance_schema.data_lock_waits w
			JOIN performance_schema.data_locks l ON l.ENGINE_LOCK_ID=w.REQUESTING_ENGINE_LOCK_ID
			WHERE l.OBJECT_SCHEMA=? AND l.OBJECT_NAME='workspace_authz_epochs'`, strings.TrimPrefix(parsed.Path, "/")).Scan(&waits); err != nil {
			t.Fatalf("the revocation did not wait for the epoch: %v", err)
		}
	}
}

func TestScaleAuthorizationEpochRevocations(t *testing.T) {
	documentReadAuthorityEnv(t)
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	for dialect, repo := range scaleServerTestStores(t) {
		t.Run(dialect, func(t *testing.T) { checkAuthorizationEpochRevocations(t, repo) })
	}
}

func checkAuthorizationEpochRevocations(t *testing.T, repo *store.SQLiteStore) {
	t.Helper()
	f := resourceAccessScaleFixture(t, repo)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	team := f.data.Teams[0].ID
	member, user := resourceAccessScaleJoin(t, f, "Revoked member", idgen.New("revoked-")+"@example.test", "admin", team)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Revocation test issue", "teamId": team}, workspace, http.StatusCreated)
	document := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
		map[string]string{"title": "Revocation test document"}, workspace, http.StatusCreated)
	issuePath, documentPath := "/api/issue-records/"+issue.ID, "/api/documents/"+document.ID
	ctx := t.Context()
	mutateTeam := func(t *testing.T, private bool) {
		t.Helper()
		updated := authRequest[domain.Team](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspaces/"+workspace+"/teams/"+team,
			map[string]bool{"private": private}, workspace, http.StatusOK)
		if updated.Private != private {
			t.Fatalf("updated team privacy = %t, want %t", updated.Private, private)
		}
	}
	setTeamMembership := func(joined bool) error {
		return repo.SetTeamMembership(ctx, workspaceID, team, user.ID, "member", joined)
	}
	check := func(t *testing.T, client *http.Client, token, principal, path string, change func() error) {
		t.Helper()
		before := resourceAccessScaleRead(t, f, client, token, http.MethodGet, path, workspace)
		if before.Code != http.StatusOK {
			t.Fatalf("before revocation GET %s = %d", path, before.Code)
		}
		access, err := repo.ResolveAccess(t.Context(), workspace, principal, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := change(); err != nil {
			t.Fatal(err)
		}
		if err := repo.ValidateAccess(t.Context(), access); !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("retained policy did not expire after revocation: %v", err)
		}
		after := resourceAccessScaleRead(t, f, client, token, http.MethodGet, path, workspace)
		if after.Code != http.StatusForbidden && after.Code != http.StatusNotFound && after.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s after revocation = %d", path, after.Code)
		}
	}
	t.Run("role downgrade", func(t *testing.T) {
		check(t, member, "", user.ID, "/api/webhooks", func() error {
			return repo.UpdateMemberRole(ctx, workspaceID, user.ID, "member")
		})
	})
	if err := setTeamMembership(false); err != nil {
		t.Fatal(err)
	}
	t.Run("team privacy", func(t *testing.T) {
		check(t, member, "", user.ID, issuePath, func() error {
			mutateTeam(t, true)
			return nil
		})
	})
	t.Run("team membership", func(t *testing.T) {
		if err := setTeamMembership(true); err != nil {
			t.Fatal(err)
		}
		check(t, member, "", user.ID, issuePath, func() error { return setTeamMembership(false) })
	})
	t.Run("issue grant", func(t *testing.T) {
		path := f.host.URL + issuePath + "/permissions"
		authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, path, map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": "viewer"}}}, workspace, http.StatusOK)
		check(t, member, "", user.ID, issuePath, func() error {
			authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, path, map[string]any{"permissions": []domain.IssuePermission{}}, workspace, http.StatusOK)
			return nil
		})
	})
	mutateTeam(t, false)
	t.Run("issue moved to a private team", func(t *testing.T) {
		private := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams",
			map[string]any{"name": "Private destination", "key": "PVT", "private": true}, workspace, http.StatusCreated)
		if !private.Private {
			t.Fatal("the destination is public")
		}
		check(t, member, "", user.ID, issuePath, func() error {
			moved := authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+issuePath,
				map[string]string{"teamId": private.ID}, workspace, http.StatusOK)
			if moved.Team.ID != private.ID {
				t.Fatal("issue did not move")
			}
			return nil
		})
	})
	var grantID string
	t.Run("document restriction", func(t *testing.T) {
		check(t, member, "", user.ID, documentPath, func() error {
			authRequest[publicapi.DocumentAccess](t, f.admin, http.MethodPatch, f.host.URL+documentPath+"/access", map[string]string{"level": "restricted"}, workspace, http.StatusOK)
			return nil
		})
	})
	t.Run("document grant", func(t *testing.T) {
		grants := []publicapi.DocumentAccessGrantInput{{SubjectType: "user", SubjectID: user.ID, Role: "viewer"}}
		access := authRequest[publicapi.DocumentAccess](t, f.admin, http.MethodPatch, f.host.URL+documentPath+"/access", publicapi.DocumentAccessUpdateInput{Grants: grants}, workspace, http.StatusOK)
		for _, grant := range access.Permissions {
			if grant.SubjectID == user.ID {
				grantID = grant.ID
			}
		}
		if grantID == "" {
			t.Fatal("document grant missing")
		}
		check(t, member, "", user.ID, documentPath, func() error {
			authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+documentPath+"/permissions/"+grantID, nil, workspace, http.StatusNoContent)
			return nil
		})
	})
	t.Run("API key scope", func(t *testing.T) {
		key := authRequest[struct {
			Key    domain.APIKey
			Secret string
		}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Revocation test", "scopes": []string{"read"}}, workspace, http.StatusCreated)
		check(t, nil, key.Secret, f.data.Viewer.ID, "/api/teams", func() error {
			authRequest[domain.APIKey](t, f.admin, http.MethodPatch, f.host.URL+"/api/api-keys/"+key.Key.ID, map[string]any{"scopes": []string{"create_issues"}}, workspace, http.StatusOK)
			return nil
		})
	})
	t.Run("workspace membership", func(t *testing.T) {
		check(t, member, "", user.ID, "/api/resource-windows/members", func() error { return repo.SuspendMember(ctx, workspaceID, user.ID) })
	})
	t.Run("session revocation", func(t *testing.T) {
		origin, err := url.Parse(f.host.URL)
		if err != nil {
			t.Fatal(err)
		}
		for _, cookie := range f.admin.Jar.Cookies(origin) {
			if cookie.Name == sessionCookieName {
				check(t, f.admin, "", f.data.Viewer.ID, "/api/users", func() error { return repo.Logout(ctx, cookie.Value) })
				return
			}
		}
		t.Fatal("missing admin session")
	})
}
