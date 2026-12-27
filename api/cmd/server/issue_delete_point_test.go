package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueDeleteSessionHTTP(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			workspace := f.data.Workspace.URLKey
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, key string, apply func() error) error { return apply() }))
			defer repo.SetWorkspaceCoordinator(nil)
			if !repo.SmallRecordWritesEnabled() || !repo.RecordJournalReady() {
				t.Fatal("missing bounded journal")
			}
			for _, base := range []string{"/api/issue-records/", "/api/issues/"} {
				issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", domain.IssueCreateInput{Title: "Delete this issue", TeamID: f.data.Teams[0].ID}, workspace, http.StatusCreated)
				if issue.ID == "" {
					t.Fatal("missing created issue")
				}
				r := httptest.NewRequest(http.MethodDelete, base+issue.ID, nil)
				r.Header.Set("X-Workspace-Key", workspace)
				for _, cookie := range f.admin.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				var rechecked, point bool
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
					if strings.Contains(q, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
						rechecked = true
					}
					if strings.Contains(q, "SELECT 1 FROM issue_permission_records WHERE workspace_key=? AND issue_id=? LIMIT 1") {
						point = true
					}
				}))
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				if w.Code != http.StatusNoContent || !rechecked || !point {
					t.Fatalf("%s status=%d rechecked=%t point=%t", base, w.Code, rechecked, point)
				}
				after := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, "/api/issue-records/"+issue.ID, workspace)
				if after.Code != http.StatusNotFound {
					t.Fatalf("after delete status=%d", after.Code)
				}
			}
		})
	}
}

func TestIssueDeleteSessionEpochRetry(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			other, _ := resourceAccessScaleJoin(t, f, "Other member", "delete-"+ws+"@example.test", "member", team)
			token := sessionTokenOf(t, other, f.host.URL)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", domain.IssueCreateInput{Title: "Retry delete", TeamID: team}, ws, http.StatusCreated)
			attempts := 0
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, key string, apply func() error) error {
				attempts++
				if attempts == 1 {
					if err := repo.Logout(ctx, token); err != nil {
						return err
					}
				}
				return apply()
			}))
			defer repo.SetWorkspaceCoordinator(nil)
			w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodDelete, "/api/issues/"+issue.ID, ws)
			if w.Code != http.StatusNoContent || attempts != 2 {
				t.Fatalf("delete status=%d attempts=%d", w.Code, attempts)
			}
		})
	}
}

// A policy change after link planning needs another editor decision and
// another plan within this same request.
func TestIssueDeletePreparedSessionRetry(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			other, _ := resourceAccessScaleJoin(t, f, "Other member", "repeat-"+ws+"@example.test", "member", team)
			token := sessionTokenOf(t, other, f.host.URL)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				domain.IssueCreateInput{Title: "Delete with links", TeamID: team}, ws, http.StatusCreated)
			doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
				map[string]string{"title": "Linked", "issueId": issue.ID}, ws, http.StatusCreated)
			if doc.IssueID != issue.ID {
				t.Fatal("expected a linked document")
			}
			planned := false
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				planned = false
				return apply()
			}))
			defer repo.SetWorkspaceCoordinator(nil)
			r := httptest.NewRequest(http.MethodDelete, "/api/issues/"+issue.ID, nil)
			r.Header.Set("X-Workspace-Key", ws)
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			for _, cookie := range f.admin.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			plans, changed := 0, false
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			r = r.WithContext(store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if !planned && strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?") {
					t.Fatal("epoch locked before link planning")
				}
				if q == "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field=?" && len(args) == 2 && args[1] == "documents" {
					planned = true
					plans++
				}
				if !changed && strings.Contains(q, "THEN record_key ELSE NULL END,collection_order FROM workspace_metadata_records WHERE") {
					changed = true
					if err := repo.Logout(ctx, token); err != nil {
						t.Fatal(err)
					}
				}
			}))
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent || !changed || plans != 2 {
				t.Fatalf("delete status=%d document point checks=%d", w.Code, plans)
			}
		})
	}
}
