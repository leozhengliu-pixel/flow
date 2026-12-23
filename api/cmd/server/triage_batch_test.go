package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A 1000-issue POST /api/issue-records/batch with Triage Intelligence on: the
// batch writer commits, then generateTriageIntelligenceForIssues scores every
// triage issue of the batch over its spooled candidate summaries in one
// suggestion write. The receipt, durable job, final rows and publication
// order are checked on warm and SQL-reloaded stores.

const triageBatchTeam = "sw400-team"

// bulk adds two triage teams' worth of issues so the batch names
// size issues, keeping triage on. Titles share tokens only inside groups of
// twenty, so every issue has a bounded candidate set of its own; groups mix
// both teams, assignees (a member and a suspended former member), labels,
// projects, duplicates, non-triage states and stored suggestions. Archived,
// completed and unbatched open issues of each group are candidates only.
func triageBatchBulk(t *testing.T, f scaleIssueUpdateFixture, size int) []string {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ids := []string{f.triage.ID, f.visible.ID}
	member := f.principals[2].user
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		public := domain.Team{ID: f.public, Key: f.public}
		for _, existing := range data.Teams {
			if existing.ID == f.public {
				public = existing
			}
		}
		second := domain.Team{ID: triageBatchTeam, Name: "Triage bulk", Key: "SWT"}
		data.Teams = append(data.Teams, second)
		data.TeamSettings[second.ID] = domain.TeamSettings{TeamID: second.ID, TriageEnabled: true, DefaultStateID: "sw400-backlog"}
		data.States = append(data.States,
			domain.WorkflowState{ID: "sw400-backlog", TeamID: second.ID, Name: "Backlog", Type: "backlog", Position: 0},
			domain.WorkflowState{ID: "sw400-todo", TeamID: second.ID, Name: "Todo", Type: "unstarted", Position: 1})
		var label domain.IssueLabel
		for _, item := range data.Labels {
			if item.ID == "triage-l-public" {
				label = item
			}
		}
		backlog := func(team domain.Team) domain.WorkflowState {
			if team.ID == second.ID {
				return domain.WorkflowState{ID: "sw400-backlog", TeamID: second.ID, Name: "Backlog", Type: "backlog"}
			}
			return domain.WorkflowState{ID: "state_backlog", Name: "Backlog", Type: "backlog"}
		}
		issue := func(id string, index int, title string, team domain.Team) domain.Issue {
			return domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, 5000+index), Number: 5000 + index, Version: 1,
				Title: title, Team: team, State: backlog(team), Creator: f.data.Viewer, SubscriberIDs: []string{member.ID}, CreatedAt: at,
				UpdatedAt: at.Add(time.Duration(index%17) * time.Minute)}
		}
		title := func(index int) string {
			group := index / 20
			return fmt.Sprintf("Kestrel%02d Falcon%02d note%04d", group, group, index)
		}
		bulk := size - len(ids)
		for index := range bulk {
			id := fmt.Sprintf("sw400-bulk-%04d", index)
			ids = append(ids, id)
			team := public
			if (index/20)%2 == 1 {
				team = second
			}
			if index%5 == 0 {
				// The group's other team: inferTeam proposes the majority team.
				if team.ID == public.ID {
					team = second
				} else {
					team = public
				}
			}
			text := title(index)
			if index%37 == 1 && index > 0 {
				// A duplicate of the previous issue's title.
				text = title(index - 1)
			}
			item := issue(id, index, text, team)
			if index%11 == 0 {
				item.Description = fmt.Sprintf("Falcon%02d crash while saving note%04d", index/20, index)
			}
			switch {
			case index%7 == 0:
				former := f.former
				item.Assignee = &former
			case index%3 == 0:
				assignee := member
				item.Assignee = &assignee
			}
			if index%4 == 0 && label.ID != "" {
				item.Labels = []domain.IssueLabel{label}
			}
			if index%6 == 0 {
				item.Project = &domain.ProjectSummary{ID: "triage-p-public", Name: "Public"}
			}
			if index%9 == 0 {
				item.SubscriberIDs = append(item.SubscriberIDs, f.former.ID, member.ID)
			}
			switch {
			case index%41 == 0:
				item.State = domain.WorkflowState{ID: "state_todo", Name: "Todo", Type: "unstarted"}
			case index%43 == 0:
				triaged := at
				item.TriagedAt = &triaged
			}
			if index%50 == 0 {
				data.IssueSuggestions = append(data.IssueSuggestions,
					domain.IssueSuggestion{ID: "sw400-s-dismissed-" + id, IssueID: id, Type: "label", State: "dismissed", SuggestedLabelID: label.ID,
						StateChangedAt: at, CreatedAt: at, UpdatedAt: at},
					domain.IssueSuggestion{ID: "sw400-s-active-" + id, IssueID: id, Type: "project", State: "active", SuggestedProjectID: "triage-p-public",
						StateChangedAt: at, CreatedAt: at, UpdatedAt: at, Metadata: map[string]any{"rank": 1}})
			}
			data.Issues = append(data.Issues, item)
		}
		// Candidate-only issues: an unbatched open issue, an archived and a
		// completed one per group.
		for group := range (bulk + 19) / 20 {
			index := group * 20
			team := public
			if group%2 == 1 {
				team = second
			}
			open := issue(fmt.Sprintf("sw400-open-%02d", group), 3000+group, title(index), team)
			archived := issue(fmt.Sprintf("sw400-archived-%02d", group), 3100+group, title(index), team)
			archivedAt := at
			archived.ArchivedAt = &archivedAt
			done := issue(fmt.Sprintf("sw400-done-%02d", group), 3200+group, title(index), team)
			done.State = domain.WorkflowState{ID: "state_done", Name: "Done", Type: "completed"}
			data.Issues = append(data.Issues, open, archived, done)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	full, ok := f.repository.BootstrapFor(f.data.Workspace.URLKey)
	if !ok {
		t.Fatal("workspace missing")
	}
	var err error
	if f.baseline, err = json.Marshal(full); err != nil {
		t.Fatal(err)
	}
	return ids
}

func triageBatchActions(f scaleIssueUpdateFixture, edit func(*domain.TriageIntelligenceSettings)) func(*testing.T) {
	return func(t *testing.T) {
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.sw400_actions", "", nil, func(data *domain.Bootstrap) error {
			edit(&data.WorkspaceSettings.FeatureSettings.TriageIntelligence)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// Keep the batch cases and the expensive auto-action sources independently shardable.
func TestThousandIssueBatchTriageGolden(t *testing.T) {
	triageBatchRun(t, "priority-suggest", "warm", "reloaded")
}

func TestThousandIssueBatchTriageAutoGolden(t *testing.T) {
	triageBatchRun(t, "priority-auto", "warm")
}

func TestThousandIssueBatchTriageAutoReloadedGolden(t *testing.T) {
	triageBatchRun(t, "priority-auto", "reloaded")
}

func TestThousandIssueBatchTriageMoveGolden(t *testing.T) {
	triageBatchRun(t, "team-auto-move", "warm")
}

func TestThousandIssueBatchTriageMoveReloadedGolden(t *testing.T) {
	triageBatchRun(t, "team-auto-move", "reloaded")
}

func TestThousandIssueBatchTriageMoveIntoTriageGolden(t *testing.T) {
	triageBatchRun(t, "batch-move-into-triage-team", "warm")
}

func TestThousandIssueBatchTriageMoveIntoTriageReloadedGolden(t *testing.T) {
	triageBatchRun(t, "batch-move-into-triage-team", "reloaded")
}

func triageBatchRun(t *testing.T, name string, sources ...string) {
	t.Helper()
	f := scaleIssueUpdateSetup(t)
	ids := triageBatchBulk(t, f, 1000)
	owner := f.data.Viewer
	for _, test := range []struct {
		name   string
		setup  func(*testing.T)
		update map[string]any
		// moved is the least number of batch issues the triage step moves.
		moved int
	}{
		{name: "priority-suggest", update: map[string]any{"priority": 2}},
		{name: "priority-auto", setup: triageBatchActions(f, func(settings *domain.TriageIntelligenceSettings) {
			settings.AssigneeAction, settings.ProjectAction, settings.LabelAction = "auto", "auto", "auto"
			settings.DuplicateAction, settings.RelatedAction = "auto", "auto"
		}), update: map[string]any{"priority": 3}},
		{name: "team-auto-move", setup: triageBatchActions(f, func(settings *domain.TriageIntelligenceSettings) {
			settings.TeamAction, settings.LabelAction = "auto", "auto"
		}), update: map[string]any{"priority": 1}, moved: 100},
		{name: "batch-move-into-triage-team", update: map[string]any{"teamId": triageBatchTeam}},
	} {
		if test.name != name {
			continue
		}
		t.Run(test.name, func(t *testing.T) {
			f.prepareTriageReset(t, f.prepare(scaleIssueUpdateCase{setup: test.setup, issue: f.triage.ID}))
			for _, source := range sources {
				t.Run(source, func(t *testing.T) {
					var head int64
					var receipt []domain.Issue
					got, started := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						head = issueGoldenHead(t, service.store, f.data.Workspace.URLKey)
						w := f.batch(service, owner, nil, ids, test.update, false)
						receipt = checkBatchReceipt(t, f, w, ids, test.update)
						ctx := service.coldWorkerContext(t.Context())
						job, err := claimBesideProjectProgress(t, ctx, service.store)
						if err != nil || job.Kind != store.PostCommitTriage || job.Workspace != f.data.Workspace.URLKey ||
							job.UserID != owner.ID || job.Attempts != 1 || job.UseModel || !slices.Equal(job.IDs, ids) {
							// The claim takes the next due job of the whole database.
							t.Fatalf("batch did not commit its ordered triage job: %v; claimed kind=%q id=%q workspace=%q attempts=%d ids=%d of %d, same order %v, same user %v, model %v; test workspace %q, now %d; queue (id, workspace, kind, due, attempts) %v",
								err, job.Kind, job.ID, job.Workspace, job.Attempts, len(job.IDs), len(ids), slices.Equal(job.IDs, ids), job.UserID == owner.ID, job.UseModel,
								f.data.Workspace.URLKey, time.Now().UnixMilli(),
								f.rows(t, `SELECT id,workspace_key,kind,due_at,attempts FROM post_commit_jobs WHERE due_at>=? ORDER BY due_at,id LIMIT 20`, 0))
						}
						if err := service.runPostCommitJob(ctx, job); err != nil {
							t.Fatal(err)
						}
						if err := service.store.FinishPostCommitJob(ctx, job); !errors.Is(err, store.ErrPostCommitLeaseLost) {
							t.Fatal("generation did not consume the claimed job", err)
						}
						if job, err := claimBesideProjectProgress(t, ctx, service.store); err != nil || job.ID != "" {
							t.Fatal("batch committed another job", job.Kind, err)
						}
						return w
					})
					f.checkBatchTriageRows(t, receipt, got, started, strings.Contains(test.name, "auto"), test.moved)
					f.checkIssueGoldenEvents(t, head, got, "issue.batch_updated", "issue.suggestions_generated")
				})
			}
		})
		return
	}
	t.Fatal("unknown SW400 case", name)
}

// The batch also queues the progress of its projects, in the same commit and
// often due first. It postpones those jobs and claims the next other one.
func claimBesideProjectProgress(t *testing.T, ctx context.Context, repo *store.SQLiteStore) (store.PostCommitJob, error) {
	t.Helper()
	for {
		job, err := repo.ClaimPostCommitJob(ctx, time.Now(), postCommitLease)
		if err != nil || job.Kind != store.PostCommitProjectProgress {
			return job, err
		}
		if err := repo.RetryPostCommitJob(ctx, job, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
}

func checkBatchReceipt(t *testing.T, f scaleIssueUpdateFixture, w *httptest.ResponseRecorder, ids []string, update map[string]any) []domain.Issue {
	t.Helper()
	var receipt []domain.Issue
	if err := json.Unmarshal(w.Body.Bytes(), &receipt); w.Code != http.StatusOK || err != nil || len(receipt) != len(ids) {
		t.Fatalf("batch receipt status=%d issues=%d want=%d, decode error=%v", w.Code, len(receipt), len(ids), err)
	}
	rows := map[string]domain.Issue{}
	for _, raw := range f.scaleTriageWriterFixture.state(t).Issues {
		var issue domain.Issue
		if err := json.Unmarshal([]byte(raw[3].(string)), &issue); err != nil {
			t.Fatal(err)
		}
		rows[issue.ID] = issue
	}
	for i, issue := range receipt {
		row := rows[ids[i]]
		priority, hasPriority := update["priority"].(int)
		team, hasTeam := update["teamId"].(string)
		if issue.ID != ids[i] || issue.Version != row.Version || issue.Team.ID != row.Team.ID || issue.Priority != row.Priority ||
			hasPriority && row.Priority != priority || hasTeam && row.Team.ID != team {
			t.Fatalf("receipt %d and committed issue row disagree for %s", i, ids[i])
		}
	}
	return receipt
}

func (f scaleIssueUpdateFixture) checkBatchTriageRows(t *testing.T, receipt []domain.Issue, got scaleIssueUpdateOutcome, started time.Time, auto bool, minMoves int) {
	t.Helper()
	ids := map[string]bool{}
	for _, issue := range receipt {
		ids[issue.ID] = true
		if issue.SuggestionsGeneratedAt != nil && !issue.SuggestionsGeneratedAt.Before(started) {
			t.Fatal("receipt included post-commit suggestions")
		}
	}
	generated, moved, accepted := 0, 0, 0
	for _, row := range got.State.Issues {
		var issue domain.Issue
		if err := json.Unmarshal([]byte(row[3].(string)), &issue); err != nil {
			t.Fatal(err)
		}
		if issue.SuggestionsGeneratedAt != nil && !issue.SuggestionsGeneratedAt.Before(started) {
			if !ids[issue.ID] {
				t.Fatal("generated suggestions for unbatched issue", issue.ID)
			}
			generated++
		}
		if ids[issue.ID] && len(issue.PreviousIdentifiers) > 0 {
			moved++
		}
	}
	for _, row := range got.State.Suggestions {
		var item domain.IssueSuggestion
		if err := json.Unmarshal([]byte(row[2].(string)), &item); err != nil {
			t.Fatal(err)
		}
		if item.SuggestedIssueID == item.IssueID {
			t.Fatal("suggestion targets its own issue", item.ID)
		}
		if item.State == "accepted" && strings.HasPrefix(item.ID, "issue_suggestion_") {
			accepted++
		}
	}
	if generated < 900 || moved < minMoves || (accepted > 0) != auto {
		t.Fatalf("triage produced %d generations, %d moves and %d accepted suggestions", generated, moved, accepted)
	}
}

// The same 1000-issue batch with triage off over issues that already carry
// an update history (activities and notifications to their subscribers):
// the batch writer preserves every historical row.
func TestThousandIssueBatchWithHistoryGolden(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := triageBatchBulk(t, f, 1000)
	at := time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC)
	member := f.principals[2].user
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.sw402_history", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = false
		for index, id := range ids {
			for step := range 2 {
				activity := domain.ActivityEvent{ID: fmt.Sprintf("sw402-a-%04d-%d", index, step), Type: "issue.updated", CreatedAt: at.Add(time.Duration(step) * time.Minute),
					Actor: f.data.Viewer, Metadata: map[string]string{"priority": fmt.Sprint(step + 1), "priorityBefore": fmt.Sprint(step)}}
				data.Activities[id] = append(data.Activities[id], activity)
				data.Notifications = append(data.Notifications, domain.Notification{ID: fmt.Sprintf("sw402-n-%04d-%d", index, step), RecipientID: member.ID, SourceType: "issue", SourceID: id, ActivityID: activity.ID, Actor: f.data.Viewer,
					IssueID: id, Type: "issue.updated", Category: "updates", GroupKey: "issue:" + id, OccurrenceCount: 1, CreatedAt: activity.CreatedAt})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	full, ok := f.repository.BootstrapFor(f.data.Workspace.URLKey)
	if !ok {
		t.Fatal("workspace missing")
	}
	var err error
	if f.baseline, err = json.Marshal(full); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"warm", "reloaded"} {
		t.Run(source, func(t *testing.T) {
			workspace, owner := f.data.Workspace.URLKey, f.data.Viewer
			var head int64
			got, _ := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
				head = issueGoldenHead(t, service.store, workspace)
				update := map[string]any{"priority": 2}
				w := f.batch(service, owner, nil, ids, update, false)
				checkBatchReceipt(t, f, w, ids, update)
				before := f.state(t)
				if again := f.batch(service, owner, nil, []string{ids[0], ids[0]}, update, false); again.Code != http.StatusOK {
					t.Fatal("unchanged duplicate request status", again.Code)
				}
				if stopped := f.batch(service, owner, nil, ids[:2], map[string]any{"priority": 1}, true); stopped.Code != http.StatusRequestTimeout {
					t.Fatal("canceled batch status", stopped.Code)
				}
				if refused := f.batch(service, owner, nil, ids[:2], map[string]any{"teamId": f.private}, false); refused.Code != http.StatusForbidden {
					t.Fatal("batch move into an inaccessible team status", refused.Code)
				}
				if !reflect.DeepEqual(before, f.state(t)) {
					t.Fatal("unchanged, canceled or refused batch changed SQL state")
				}
				return w
			})
			seeded := 0
			for _, row := range got.State.Content {
				if data := row[3].(string); strings.HasPrefix(data, `{"id":"sw402-a-`) || strings.HasPrefix(data, `{"id":"sw402-n-`) {
					seeded++
				}
			}
			if seeded != 4*len(ids) {
				t.Fatalf("retained %d seeded history rows, want %d", seeded, 4*len(ids))
			}
			f.checkIssueGoldenEvents(t, head, got, "issue.batch_updated")
		})
	}
}
