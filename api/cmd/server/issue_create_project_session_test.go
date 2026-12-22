package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIssueCreateProjectSessionHTTP(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			var team, state string
			for _, candidate := range f.data.Teams {
				if !candidate.Private && candidate.ArchivedAt == nil && candidate.RetiredAt == nil {
					team = candidate.ID
					break
				}
			}
			if team == "" {
				t.Fatal("missing public team")
			}
			member, actor := resourceAccessScaleJoin(t, f, "Issue writer", idgen.New("issue-writer-")+"@example.test", "member", team)
			api := f.host.URL + "/api"
			states := authRequest[connection[domain.WorkflowState]](t, member, http.MethodGet,
				api+"/workflow-states?teamId="+url.QueryEscape(team)+"&first=100", nil, ws, http.StatusOK)
			for _, s := range states.Nodes {
				if s.Type == "unstarted" && !s.Reserved {
					state = s.ID
					break
				}
			}
			if state == "" {
				t.Fatal("missing unstarted workflow state")
			}
			project := func(name, teamID string) string {
				t.Helper()
				p := authRequest[domain.Project](t, f.admin, http.MethodPost, api+"/projects",
					map[string]any{"name": name, "teamIds": []string{teamID}}, ws, http.StatusCreated)
				if p.ID == "" {
					t.Fatal("missing project ID")
				}
				return p.ID
			}
			visible := project("Issue target", team)
			private := authRequest[domain.Team](t, f.admin, http.MethodPost, api+"/workspaces/"+ws+"/teams",
				map[string]any{"name": "Private destination", "key": "PRVD", "private": true}, ws, http.StatusCreated)
			if !private.Private || private.ID == "" {
				t.Fatal("missing private team")
			}
			hidden := project("Private issue target", private.ID)
			compactFrameProjects(t, repo, ws, f.data.Workspace.ID)
			if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}

			const title = "Project issue"
			for _, tc := range []struct {
				name, project, state string
				status               int
			}{
				{"private", hidden, state, http.StatusForbidden},
				{"private-invalid-state", hidden, "missing-state", http.StatusForbidden},
				{"invalid-state", visible, "missing-state", http.StatusBadRequest},
				{"allowed", visible, state, http.StatusCreated},
			} {
				t.Run(tc.name, func(t *testing.T) {
					raw, err := json.Marshal(map[string]string{
						"title": title, "teamId": team, "projectId": tc.project, "stateId": tc.state,
					})
					if err != nil {
						t.Fatal(err)
					}
					r := httptest.NewRequest(http.MethodPost, "/api/issue-records", bytes.NewReader(raw))
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("X-Workspace-Key", ws)
					for _, cookie := range member.Jar.Cookies(origin) {
						r.AddCookie(cookie)
					}
					// The session writer samples both workflow counters and
					// locks the session once, then rechecks the deadline at commit.
					var sampled atomic.Bool
					var checks atomic.Int32
					r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
						if strings.Contains(q, "FROM metadata_field_versions") && strings.Contains(q, "field IN ('states','teamSettings')") {
							sampled.Store(true)
						}
						if sampled.Load() && strings.Contains(q, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
							checks.Add(1)
						}
					}))
					w := httptest.NewRecorder()
					f.host.Config.Handler.ServeHTTP(w, r)
					if w.Code != tc.status {
						t.Fatalf("status %d, want %d", w.Code, tc.status)
					}
					if tc.status != http.StatusCreated {
						if strings.Contains(w.Body.String(), "unknown state") != (tc.status == http.StatusBadRequest) ||
							tc.status == http.StatusForbidden && !strings.Contains(w.Body.String(), "Project is outside your teams") {
							t.Fatal("unexpected project or state error")
						}
						if sampled.Load() || checks.Load() != 0 {
							t.Fatal("invalid target entered the writer")
						}
						return
					}
					if !sampled.Load() || checks.Load() != 1 {
						t.Fatalf("workflow sampled=%t session checks=%d", sampled.Load(), checks.Load())
					}
					var receipt domain.Issue
					if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || receipt.ID == "" || receipt.Number <= 0 {
						t.Fatal("missing issue receipt")
					}
					stored := authRequest[domain.Issue](t, member, http.MethodGet, api+"/issue-records/"+url.PathEscape(receipt.ID), nil, ws, http.StatusOK)
					for _, issue := range []domain.Issue{receipt, stored} {
						if issue.ID != receipt.ID || issue.Number != receipt.Number || issue.Title != title || issue.Creator.ID != actor.ID ||
							issue.Team.ID != team || issue.State.ID != state || issue.Project == nil || issue.Project.ID != visible {
							t.Fatal("unexpected issue receipt or persisted target")
						}
					}
				})
			}
		})
	}
}
