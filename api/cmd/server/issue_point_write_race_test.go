package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestMySQLIssuePatchConcurrentWorkspaceWrite(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("requires a disposable MySQL test database")
	}
	documentReadAuthorityEnv(t)
	repo, err := store.OpenDatabase(metadataPrepareDatabase(t))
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
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	handler := newTestHandler(t, &server{store: view, uploadPath: t.TempDir()})
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	request := func(ctx context.Context, client *http.Client, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPatch, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", workspace)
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
	edit := 0
	for _, test := range []struct {
		name               string
		check, wantStatus  int
		revoke, continuous bool
	}{
		{name: "source replaced", check: 1, wantStatus: http.StatusOK},
		{name: "live preflight", check: 2, wantStatus: http.StatusOK},
		{name: "handler validation", check: 3, wantStatus: http.StatusOK},
		{name: "continuous unrelated writes", check: 2, wantStatus: http.StatusServiceUnavailable, continuous: true},
		{name: "team membership revoked", check: 3, wantStatus: http.StatusForbidden, revoke: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			beforeIssue := storedIssue(t)
			checks, writes := 0, 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if !strings.Contains(query, "m.generation,m.enabled FROM workspace_states CROSS JOIN record_journal_mode") {
					return
				}
				checks++
				if checks != test.check && !(test.continuous && checks%2 == 0) {
					return
				}
				writes++
				if test.revoke {
					if err := view.SetTeamMembership(t.Context(), workspaceID, team, user.ID, "member", false); err != nil {
						t.Fatal(err)
					}
					return
				}
				// Commit another user's document edit before the issue's policy
				// read of the SQL stamp, even though no grants changed.
				before, err := view.AuthzEpoch(t.Context(), workspaceID)
				if err != nil {
					t.Fatal(err)
				}
				edit++
				w := request(t.Context(), f.admin, "/api/documents/"+doc.ID, fmt.Sprintf(`{"title":"Unrelated document title %d"}`, edit))
				if w.Code != http.StatusOK {
					t.Fatalf("concurrent document PATCH = %d: %s", w.Code, w.Body)
				}
				after, err := view.AuthzEpoch(t.Context(), workspaceID)
				if err != nil || after == before {
					t.Fatalf("expected MySQL document edit to advance the workspace epoch: %q -> %q, %v", before, after, err)
				}
			})
			path := "/api/issue-records/" + issue.Identifier
			priority := beforeIssue.Priority%4 + 1
			body := fmt.Sprintf(`{"priority":%d,"expectedVersion":%d}`, priority, beforeIssue.Version)
			w := request(ctx, member, path, body)
			after := storedIssue(t)
			if writes == 0 || w.Code != test.wantStatus {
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
			if test.continuous {
				if writes != 3 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), `"code":"authorization_busy"`) {
					t.Fatalf("expected a bounded preflight refusal: writes=%d Retry-After=%q body=%s", writes, w.Header().Get("Retry-After"), w.Body)
				}
				if retry := request(t.Context(), member, path, body); retry.Code != http.StatusOK {
					t.Fatalf("retry after concurrent writes stopped = %d: %s", retry.Code, retry.Body)
				}
				after := storedIssue(t)
				if after.Priority != priority || after.Version != beforeIssue.Version+1 {
					t.Fatalf("retried PATCH did not save exactly once: priority=%d version=%d", after.Priority, after.Version)
				}
			}
		})
	}
}
