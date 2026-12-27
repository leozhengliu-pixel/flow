package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestWorkflowIssueKeyedReads(t *testing.T) {
	f := scaleNewServerFixture(t, scaleServerStore(t))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0]
	now := time.Now().UTC()
	err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workflow.seeded", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "review", Name: "Review", ResourceType: "issue", CreatedAt: now})
		for id, action := range map[string]domain.WorkflowAction{
			"create": workflowCloseAction("createIssue", "teamId", team.ID, "title", "Follow up"),
			"label":  workflowCloseAction("addIssueLabel", "labelId", "review"),
		} {
			data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{ID: id, Name: id, Trigger: "manual", Enabled: true, CreatorID: data.Viewer.ID, MaxAttempts: 3, Actions: []domain.WorkflowAction{action}, CreatedAt: now, UpdatedAt: now})
		}
		data.WorkflowRuns = []domain.WorkflowRun{{ID: "prior", WorkflowID: "label", Trigger: "issueCreated", ResourceType: "issue", ResourceID: "target", Status: "failed", Attempt: 1, Output: map[string]string{"occurrenceId": "prior"}, StartedAt: now, ScheduledAt: now, CompletedAt: &now}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	issues := make([]domain.Issue, 301)
	for i := range issues {
		issues[i] = domain.Issue{ID: fmt.Sprintf("unrelated-%d", i), Number: i + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Version: 1, Title: "Review", Team: team, Creator: f.data.Viewer, State: f.data.States[0], CreatedAt: now, UpdatedAt: now}
	}
	issues[0].ID = "target"
	if err := f.repo.ImportIssues(t.Context(), ws, issues); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	sign, _ := (documentSaves{host: f.host, path: "/api/issues"}).session(f.admin)
	// Only an ID predicate or the first entry of the collection index
	// bounds the read. A workspace predicate alone also matches aggregates.
	key := regexp.MustCompile(`\bid\s*(=\s*\?|in\s*\(\?)`)
	for _, path := range []string{"/api/workflows/create/run", "/api/workflow-runs/prior/retry"} {
		t.Run(path, func(t *testing.T) {
			var mu sync.Mutex
			var reads int
			var scans []string
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				q = strings.ToLower(strings.Join(strings.Fields(q), " "))
				if !strings.Contains(q, "select ") || !strings.Contains(q, "issue_records ") {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				reads++
				if !key.MatchString(q) && !strings.Contains(q, "(select collection_order from issue_records where workspace_key=? order by collection_order limit 1)") {
					scans = append(scans, q)
				}
				for _, arg := range args {
					if id, ok := arg.(string); ok && strings.HasPrefix(id, "unrelated-") {
						scans = append(scans, id)
					}
				}
			})
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+path, strings.NewReader("{}"))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", f.host.URL)
			r.Header.Set("X-Workspace-Key", ws)
			sign(r)
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			var run domain.WorkflowRun
			if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &run) != nil || run.Status != "succeeded" {
				t.Fatalf("HTTP %d, status %q, error %q", w.Code, run.Status, run.Error)
			}
			mu.Lock()
			defer mu.Unlock()
			if reads == 0 || len(scans) != 0 {
				t.Fatalf("issue reads=%d, unexpected reads=%q", reads, scans)
			}
		})
	}
}
