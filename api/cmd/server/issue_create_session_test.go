package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueCreateSessionHTTP(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := apiKeyScopeFixture(t, repo)
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, team string
				status     int
			}{
				{"allowed", f.data.Teams[0].ID, http.StatusCreated},
				{"private-member", "scope-private", http.StatusCreated},
				{"private-revoked", "scope-private", http.StatusForbidden},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if tc.status == http.StatusForbidden {
						if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, tc.team, f.data.Viewer.ID, "member", false); err != nil {
							t.Fatal(err)
						}
					}
					body, err := json.Marshal(domain.IssueCreateInput{Title: "Session create", Description: "plain", TeamID: tc.team})
					if err != nil {
						t.Fatal(err)
					}
					r := httptest.NewRequest(http.MethodPost, "/api/issue-records", strings.NewReader(string(body)))
					r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
					r.Header.Set("Content-Type", "application/json")
					for _, cookie := range f.admin.Jar.Cookies(origin) {
						r.AddCookie(cookie)
					}
					sessionRechecked := false
					r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
						if strings.Contains(q, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
							sessionRechecked = true
						}
					}))
					w := httptest.NewRecorder()
					f.host.Config.Handler.ServeHTTP(w, r)
					if w.Code != tc.status || sessionRechecked != (tc.status == http.StatusCreated) {
						t.Fatalf("status %d session rechecked %t", w.Code, sessionRechecked)
					}
					var issue domain.Issue
					if sessionRechecked && (json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.Title != "Session create" || issue.Team.ID != tc.team || issue.Number <= 0) {
						t.Fatal("unexpected creation receipt")
					}
				})
			}
		})
	}
}
