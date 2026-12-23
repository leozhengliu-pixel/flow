package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"flow/api/internal/domain"
)

// Use the same project, state transitions and ordering lookups as the
// progress probe. Neither transition should wait for metadata installation.
func TestIssueStatePointHTTP(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			w, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			api := f.host.URL + "/api"
			list := authRequest[connection[domain.WorkflowState]](t, f.admin, http.MethodGet, api+"/workflow-states?teamId="+url.QueryEscape(team)+"&first=100", nil, w, http.StatusOK)
			var open, done string
			for _, state := range list.Nodes {
				switch state.Type {
				case "unstarted":
					open = state.ID
				case "completed":
					done = state.ID
				}
			}
			if open == "" || done == "" {
				t.Fatal("missing workflow states")
			}
			project := authRequest[domain.Project](t, f.admin, http.MethodPost, api+"/projects", map[string]any{"name": "Progress probe", "teamIds": []string{team}}, w, http.StatusCreated)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, api+"/issue-records", map[string]any{"title": "Progress issue", "teamId": team, "stateId": open, "projectId": project.ID}, w, http.StatusCreated)
			if issue.State.ID != open || issue.Project == nil || issue.Project.ID != project.ID {
				t.Fatal("wrong issue preimage")
			}
			unlock := repo.HoldWriteLockForTesting()
			defer unlock()
			for i, id := range []string{done, open} {
				body, _ := json.Marshal(map[string]any{"stateId": id})
				result, waits := issueWriteWithoutWaiting(t, f, http.MethodPatch, "/api/issue-records/"+issue.ID, string(body))
				var got domain.Issue
				if result.Code != http.StatusOK || waits != 0 || json.Unmarshal(result.Body.Bytes(), &got) != nil || got.State.ID != id || got.ID != issue.ID || got.Version != issue.Version+1 || got.Project == nil || got.Project.ID != project.ID {
					t.Fatalf("transition %d status=%d waits=%d version=%d", i, result.Code, waits, got.Version)
				}
				issue = got
			}
		})
	}
}
