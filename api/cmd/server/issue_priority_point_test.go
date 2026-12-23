package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"flow/api/internal/domain"
)

func TestIssuePriorityPointHTTP(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			w := f.data.Workspace.URLKey
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Priority write", "teamId": f.data.Teams[0].ID}, w, http.StatusCreated)
			before := issue.Version
			unlock := repo.HoldWriteLockForTesting()
			defer unlock()
			body, _ := json.Marshal(map[string]any{"priority": issue.Priority%4 + 1, "expectedVersion": before})
			result, waits := issueWriteWithoutWaiting(t, f, http.MethodPatch, "/api/issue-records/"+issue.ID, string(body))
			var got domain.Issue
			if result.Code != http.StatusOK || waits != 0 || json.Unmarshal(result.Body.Bytes(), &got) != nil || got.Priority != issue.Priority%4+1 || got.Version != before+1 || got.ID != issue.ID {
				t.Fatalf("point status=%d waits=%d version=%d priority=%d", result.Code, waits, got.Version, got.Priority)
			}
		})
	}
}

func TestIssueTitlePriorityPointHTTP(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Before", "teamId": f.data.Teams[0].ID}, ws, http.StatusCreated)
			priority := issue.Priority%4 + 1
			body, _ := json.Marshal(map[string]any{"title": "  Search marker  ", "priority": priority})
			path := "/api/issue-records/" + issue.ID
			func() {
				unlock := repo.HoldWriteLockForTesting()
				defer unlock()
				for i := 0; i < 2; i++ {
					result, waits := issueWriteWithoutWaiting(t, f, http.MethodPatch, path, string(body))
					var got domain.Issue
					if result.Code != http.StatusOK || waits != 0 || json.Unmarshal(result.Body.Bytes(), &got) != nil || got.ID != issue.ID || got.Version != issue.Version+1 || got.Priority != priority || got.Title != "Search marker" {
						t.Fatalf("patch %d status=%d waits=%d version=%d priority=%d", i, result.Code, waits, got.Version, got.Priority)
					}
				}
			}()
			stored := authRequest[domain.Issue](t, f.admin, http.MethodGet, f.host.URL+path, nil, ws, http.StatusOK)
			if stored.Title != "Search marker" || stored.Version != issue.Version+1 || stored.Priority != priority {
				t.Fatal("stored title, priority or version differs from receipt")
			}
		})
	}
}
