package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Keep the original retry projection as an oracle for the HTTP answer.
func workflowRetryFromBootstrap(s *server, w http.ResponseWriter, r *http.Request) {
	for _, prior := range s.workspaceData(r).WorkflowRuns {
		if prior.ID != r.PathValue("runId") {
			continue
		}
		if prior.Status == "succeeded" {
			writeError(w, http.StatusConflict, workflowAlreadySucceededError{}.Error())
			return
		}
		run, err := s.runWorkflow(r.Context(), workspaceKey(r), prior.WorkflowID, "retry", prior.ResourceType, prior.ResourceID, false, firstNonEmpty(prior.Output["occurrenceId"], prior.ID))
		respondMutation(w, err, http.StatusAccepted, run)
		return
	}
	writeError(w, http.StatusNotFound, "workflow run not found")
}

func TestWorkflowIssueDifferential(t *testing.T) {
	env := workflowCloseSetup(t)
	s := &server{store: env.repo}
	team, ws := env.issue.Team, env.workspace
	project := domain.ProjectSummary{ID: env.prefix + "project", Name: "Release", Color: "#123456"}
	create := workflowCloseAction("createIssue", "teamId", team.ID, "title", "Follow up")
	priority := workflowCloseAction("setIssuePriority", "priority", "1")
	label := workflowCloseAction("addIssueLabel", "labelId", env.plain)
	for _, tc := range []struct {
		name     string
		action   domain.WorkflowAction
		resource string
		want     int
	}{
		{"create", create, "", 202},
		{"status", workflowCloseAction("setIssuePriority", "priority", "invalid"), "issue", 202},
		{"label", label, "issue", 202},
		{"project", priority, "issue", 202},
		{"retry", create, "project", 202},
		{"deleted-highest", create, "", 202},
		{"missing-counter", create, "", 202},
		{"missing-sequence", create, "", 202},
		{"trailing-sequence", create, "", 202},
		{"same-team", create, "", 202},
		{"succeeded", priority, "issue", 409},
		{"missing-issue", priority, "issue", 404},
		{"missing-project", create, "project", 404},
		{"key-issue", priority, "issue", 404},
		{"key-project", create, "project", 404},
		{"key-workflow", priority, "issue", 404},
		{"key-allowed", priority, "issue", 202},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wantAnswers []any
			var wantRows map[string][]string
			for _, full := range []bool{true, false} {
				last := nextIssueNumber(env.baseline.Issues) - 1
				prior := env.priorRun("prior", env.workflowID, "failed", 1, &env.futureTime)
				prior.Output["occurrenceId"] = prior.ID
				prior.ResourceType = tc.resource
				if tc.resource == "project" {
					prior.ResourceID = project.ID
				}
				switch tc.name {
				case "missing-issue", "missing-project":
					prior.ResourceID = env.prefix + "absent"
				case "succeeded":
					prior.Status = "succeeded"
				}
				env.reset(t, workflowCloseCase{actions: workflowCloseActions(tc.action), seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
					if full {
						// The existing event identity rule selects the full-image writer.
						data.Notifications = append(data.Notifications, domain.Notification{ID: env.workflowID, RecipientID: env.viewer.ID, Type: "comment", IssueID: env.issue.ID, Actor: env.viewer, CreatedAt: env.fixtureClock})
					}
					if tc.resource != "" {
						data.WorkflowRuns = []domain.WorkflowRun{prior}
					}
					if tc.resource == "project" || tc.name == "project" {
						data.Projects = append(data.Projects, domain.Project{ID: project.ID, Name: project.Name, SlugID: project.ID, Color: project.Color, TeamIDs: []string{team.ID}, CreatedAt: env.fixtureClock, UpdatedAt: env.fixtureClock})
						summary := project
						env.target(data).Project = &summary
					}
					if tc.name == "key-workflow" {
						env.definition(data).TeamID = team.ID
						data.WorkflowRuns[0].ResourceID = ""
					}
					if tc.name == "deleted-highest" {
						last++
						high := domain.Issue{ID: fmt.Sprintf("issue_%d", last), Number: last, Identifier: fmt.Sprintf("%s-%d", team.Key, last), Version: 1, Team: team, State: env.issue.State, Title: "Previous", Creator: env.viewer, CreatedAt: env.fixtureClock, UpdatedAt: env.fixtureClock}
						data.Issues = append(data.Issues, high)
					}
				}}, nil)
				exec := func(q string, args ...any) { metadataReloadSourceExec(t, env.database, q, args...) }
				exec("UPDATE issue_number_sequences SET last_number=? WHERE workspace_key=?", last, ws)
				switch tc.name {
				case "deleted-highest":
					if err := env.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workflow.fixture", "", nil, func(data *domain.Bootstrap) error {
						data.Issues = slices.DeleteFunc(data.Issues, func(issue domain.Issue) bool { return issue.Number == last })
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				case "missing-counter":
					exec("DELETE FROM issue_collection_counts WHERE workspace_key=?", ws)
				case "missing-sequence":
					exec("DELETE FROM issue_number_sequences WHERE workspace_key=?", ws)
				case "trailing-sequence":
					exec("UPDATE issue_number_sequences SET last_number=1 WHERE workspace_key=?", ws)
				}
				ctx := context.WithValue(t.Context(), authUserContextKey{}, env.viewer)
				switch tc.name {
				case "key-issue", "key-project", "key-workflow":
					ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{TeamRestriction: "selected"})
				case "key-allowed":
					ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{team.ID}})
				}
				n := 1
				if tc.name == "same-team" {
					n = 2
				}
				start, done := make(chan struct{}), make(chan *httptest.ResponseRecorder, n)
				before := store.WorkflowRunFullImageAttemptsForTesting()
				for range n {
					go func() {
						<-start
						w := httptest.NewRecorder()
						r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/workflows/"+env.workflowID+"/run", nil)
						r.Header.Set("X-Workspace-Key", ws)
						if tc.resource == "" {
							r.SetPathValue("id", env.workflowID)
							s.runWorkflowDefinition(w, r)
						} else {
							r.URL.Path = "/api/workflow-runs/" + prior.ID + "/retry"
							r.SetPathValue("runId", prior.ID)
							if full {
								workflowRetryFromBootstrap(s, w, r)
							} else {
								s.retryWorkflowRun(w, r)
							}
						}
						done <- w
					}()
				}
				begin := time.Now().UTC()
				close(start)
				responses := make([]*httptest.ResponseRecorder, n)
				for i := range responses {
					responses[i] = <-done
				}
				end := time.Now().UTC()
				var answers []map[string]any
				for _, w := range responses {
					var answer map[string]any
					if w.Code != tc.want || json.Unmarshal(w.Body.Bytes(), &answer) != nil {
						t.Fatalf("full=%t HTTP %d, want %d", full, w.Code, tc.want)
					}
					delete(answer, "requestId")
					answers = append(answers, answer)
				}
				used := store.WorkflowRunFullImageAttemptsForTesting() - before
				if (used > 0) != (full && tc.want == 202) {
					t.Fatalf("full=%t full-image attempts=%d", full, used)
				}
				slices.SortFunc(answers, func(a, b map[string]any) int { return int(a["attempt"].(float64) - b["attempt"].(float64)) })
				var got []any
				for i, answer := range answers {
					id, _ := answer["id"].(string)
					if tc.want == 202 {
						status := "succeeded"
						if tc.name == "status" {
							status = "failed"
						}
						if id == "" || answer["status"] != status {
							t.Fatalf("full=%t response=%v", full, answer)
						}
						if tc.action.Type == "createIssue" && answer["output"].(map[string]any)["issueId"] != fmt.Sprintf("issue_%d", last+i+1) {
							t.Fatalf("unexpected number: %v", answer)
						}
					}
					got = append(got, workflowWriteNormalize(t, answer, id, begin, end))
				}
				rows := workflowPointRows(t, env.database, begin, end)
				workflowCheckIssueResult(t, env, tc.name, project.ID, answers, tc.want, rows)
				if full {
					wantAnswers, wantRows = got, rows
				} else {
					if !reflect.DeepEqual(got, wantAnswers) {
						t.Fatalf("answers=%v want=%v", got, wantAnswers)
					}
					if diff := workflowPointEqual(wantRows, rows); diff != "" {
						t.Fatal(diff)
					}
				}
			}
		})
	}
}

func workflowCheckIssueResult(t *testing.T, env *workflowCloseEnv, name, project string, answers []map[string]any, code int, rows map[string][]string) {
	t.Helper()
	count := env.database.query(t, "SELECT total FROM issue_collection_counts WHERE workspace_key=?", env.workspace)
	var total int
	if !count.Next() || count.Scan(&total) != nil || total != len(rows["issue_records"]) {
		count.Close()
		t.Fatalf("collection total=%d, issues=%d", total, len(rows["issue_records"]))
	}
	count.Close()
	runs := env.workflowRuns(t)
	if code != http.StatusAccepted {
		if len(runs) != 1 || runs[0].ID != env.prefix+"prior" {
			t.Fatalf("unexpected history after HTTP %d: %+v", code, runs)
		}
		return
	}
	for _, answer := range answers {
		if !slices.ContainsFunc(runs, func(run domain.WorkflowRun) bool {
			return run.ID == answer["id"] && run.Status == answer["status"]
		}) {
			t.Fatalf("missing stored run %v", answer)
		}
	}
	if name == "label" || name == "project" {
		issue, err := env.repo.IssueRecord(t.Context(), env.workspace, env.issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if name == "label" && !slices.Contains(issueLabelIDs(issue.Labels), env.plain) {
			t.Fatal("missing workflow label")
		}
		if name == "project" && (issue.Project == nil || issue.Project.ID != project || issue.Priority != 1) {
			t.Fatal("expected a priority edit on the project issue")
		}
	}
}
