package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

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
					if strings.Contains(q, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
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
