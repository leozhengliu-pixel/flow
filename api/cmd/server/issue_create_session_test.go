package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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
						if strings.Contains(q, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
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

// A membership removed while an issue is being created refuses the creation,
// both before the transaction reads the access and after it.
func TestIssueCreateMemberRemovedAtWrite(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	const principalRead = "FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id"
	for _, tc := range []struct {
		name   string
		remove bool
		after  bool
		status int
	}{
		{"member", false, false, http.StatusCreated},
		{"removed before the access read", true, false, http.StatusForbidden},
		{"removed after the access read", true, true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.after && config.Driver == "sqlite" {
				t.Skip("the creation holds the only writer")
			}
			client, member := resourceAccessScaleJoin(t, f, "Removed member", idgen.New("create-removed-")+"@example.test", "member", f.data.Teams[0].ID)
			body, err := json.Marshal(domain.IssueCreateInput{Title: "Removed at the write", TeamID: f.data.Teams[0].ID})
			if err != nil {
				t.Fatal(err)
			}
			count := func() (issues int) {
				if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM issue_records`).Scan(&issues); err != nil {
					t.Fatal(err)
				}
				return issues
			}
			before := count()
			writing, read, reached := false, false, false
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if reached || !outageInWriter("createBoundedIssueRecords") {
					return
				}
				writing = writing || strings.Contains(query, "issue_number_sequences")
				if writing && tc.after == read {
					reached = true
					if tc.remove {
						if err := repo.RemoveMember(context.WithoutCancel(t.Context()), f.data.Workspace.ID, member.ID); err != nil {
							t.Error(err)
						}
					}
				}
				read = read || writing && strings.Contains(query, principalRead)
			})
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records", strings.NewReader(string(body)))
			r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
			r.Header.Set("Content-Type", "application/json")
			for _, cookie := range client.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if !reached {
				t.Fatalf("request returned %d before the point of removal: %s", w.Code, w.Body)
			}
			if w.Code != tc.status || w.Header().Get("Retry-After") != "" {
				t.Fatalf("got %d, want %d without Retry-After: %s", w.Code, tc.status, w.Body)
			}
			if stored := count() - before; stored != map[int]int{http.StatusCreated: 1}[tc.status] {
				t.Fatalf("stored %d issues with status %d", stored, w.Code)
			}
		})
	}
}
