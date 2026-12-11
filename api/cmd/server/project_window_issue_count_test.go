package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A projects window page carries stored summaries; its issue counts must follow issues
// created in a project after the summary was stored.
func TestProjectWindowIssueCountFollowsIssues(t *testing.T) {
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "project_window_count.seeded", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = []domain.Project{{ID: "count-project", Name: "Count project", TeamIDs: []string{data.Teams[0].ID}}}
				now := time.Now().UTC()
				for i, id := range []string{"count-issue-1", "count-issue-2"} {
					data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: "CNT-" + string(rune('1'+i)), Number: 900 + i, Title: "Counted issue", Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, Project: &domain.ProjectSummary{ID: "count-project", Name: "Count project"}, CreatedAt: now, UpdatedAt: now})
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, scalePath("projects", scaleProjectQuery(), "", 100), workspace)
			if w.Code != 200 {
				t.Fatalf("status %d %.300s", w.Code, w.Body.String())
			}
			var rows struct {
				Items []domain.Project `json:"items"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows.Items) != 1 || rows.Items[0].IssueCount != 2 {
				t.Fatalf("window project issue count: %+v", rows.Items)
			}
		})
	}
}
