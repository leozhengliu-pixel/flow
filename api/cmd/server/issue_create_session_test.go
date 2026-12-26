package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

func TestIssueCreateSessionPolicyRetry(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := apiKeyScopeFixture(t, repo)
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			api := f.host.URL + "/api"
			project := authRequest[domain.Project](t, f.admin, http.MethodPost, api+"/projects",
				map[string]any{"name": "Destination", "teamIds": []string{team}}, ws, http.StatusCreated)
			states := authRequest[connection[domain.WorkflowState]](t, f.admin, http.MethodGet,
				api+"/workflow-states?teamId="+url.QueryEscape(team)+"&first=100", nil, ws, http.StatusOK)
			var state string
			for _, candidate := range states.Nodes {
				if candidate.Type == "unstarted" && !candidate.Reserved {
					state = candidate.ID
					break
				}
			}
			if state == "" {
				t.Fatal("missing workflow state")
			}
			input := domain.IssueCreateInput{Title: "Recheck policy", TeamID: team, StateID: &state, ProjectID: &project.ID}
			body, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			joined := true
			for _, tc := range []struct{ changes, status int }{{1, http.StatusCreated}, {3, http.StatusServiceUnavailable}} {
				r := httptest.NewRequest(http.MethodPost, "/api/issue-records", strings.NewReader(string(body)))
				r.Header.Set("X-Workspace-Key", ws)
				r.Header.Set("Content-Type", "application/json")
				for _, cookie := range f.admin.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				// The unlocked workflow sample follows the session binding and
				// precedes the creation transaction on every database.
				armed, changes := false, 0
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
					if strings.Contains(q, "FROM workspace_authz_epochs a") && strings.Contains(q, "FROM workspace_states CROSS JOIN") {
						armed = true
					}
					if armed && changes < tc.changes && strings.Contains(q, "field IN ('states','teamSettings')") {
						armed = false
						changes++
						joined = !joined
						if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", f.data.Viewer.ID, "member", joined); err != nil {
							t.Fatal(err)
						}
					}
				}))
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				if changes != tc.changes || w.Code != tc.status {
					t.Fatalf("changes=%d status=%d, want %d and %d", changes, w.Code, tc.changes, tc.status)
				}
				if w.Code == http.StatusCreated {
					var got domain.Issue
					if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Project == nil || got.Project.ID != project.ID || got.Title != input.Title {
						t.Fatal("unexpected creation receipt")
					}
				} else if w.Header().Get("Retry-After") == "" {
					t.Fatal("missing retry delay")
				}
			}
		})
	}
}

func TestIssueCreateRetryRate(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	synctest.Test(t, func(t *testing.T) {
		limits := defaultAPIRateLimitConfig()
		limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
		s := &server{store: repo, apiRateLimiter: newAPIRateLimiter(limits, nil)}
		var attempts int
		start := time.Now()
		handler := s.retryInstalledAuthorization(s.limitAuthenticatedAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts < 3 && deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
				return
			}
			w.WriteHeader(http.StatusCreated)
		})))
		ctx := context.WithValue(t.Context(), authUserContextKey{}, domain.User{ID: "creator"})
		for _, want := range []int{http.StatusCreated, http.StatusTooManyRequests} {
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records", strings.NewReader("{}"))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != want || attempts != 3 || time.Since(start) != 75*time.Millisecond {
				t.Fatalf("status=%d want=%d attempts=%d elapsed=%s", w.Code, want, attempts, time.Since(start))
			}
		}
	})
}
