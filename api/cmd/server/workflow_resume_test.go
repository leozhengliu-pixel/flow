package main

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestWorkflowScheduledRetryResumes(t *testing.T) {
	env := workflowCloseSetup(t)
	create := func(title string) domain.WorkflowAction {
		return workflowCloseAction("createIssue", "teamId", env.issue.Team.ID, "title", title)
	}
	notify := workflowCloseAction("notify")
	missing := workflowCloseAction("notify", "recipientId", "missing-user")
	env.reset(t, workflowCloseCase{defTrigger: "schedule", schedule: "@daily",
		actions: workflowCloseActions(create("Original"), notify, missing)}, nil)
	s := &server{store: env.repo}
	peer := &server{store: env.peer}
	check := func(notices int, titles ...string) {
		t.Helper()
		data, ok := env.repo.BootstrapFor(env.workspace)
		if !ok {
			t.Fatal("missing workspace")
		}
		count := 0
		for _, n := range data.Notifications {
			if n.SourceID == env.workflowID {
				count++
			}
		}
		var created []string
		for _, issue := range data.Issues {
			if _, err := issueByID(&env.baseline, issue.ID); err != nil {
				created = append(created, issue.Title)
			}
		}
		slices.Sort(created)
		if !slices.Equal(created, titles) || count != notices {
			t.Fatalf("created %q and %d notices, want %q and %d", created, count, titles, notices)
		}
	}

	first, err := s.runWorkflow(t.Context(), env.workspace, env.workflowID, "schedule", "", "", true)
	if err != nil || first.Error != "notification recipient no longer exists" || first.NextRetryAt == nil || first.Output["issueId"] == "" {
		t.Fatalf("scheduled run = %+v, %v", first, err)
	}
	check(1, "Original")
	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		data.WorkflowRuns[0].NextRetryAt = &env.past
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo, env.peer)
	second, err := peer.runWorkflow(t.Context(), env.workspace, env.workflowID, "retry", "", "", true)
	if err != nil || second.Error != first.Error || second.NextRetryAt == nil {
		t.Fatalf("second attempt = %+v, %v", second, err)
	}
	if _, err := s.runWorkflow(t.Context(), env.workspace, env.workflowID, "retry", "", "", true); !errors.Is(err, errWorkflowNotDue) {
		t.Fatalf("stale retry = %v", err)
	}
	check(1, "Original")
	if second.Output["issueId"] != first.Output["issueId"] {
		t.Fatal("retry lost the original issue")
	}

	// Move the completed action past an edited action and two identical new ones.
	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		data.WorkflowRuns[1].NextRetryAt = &env.past
		env.definition(data).Actions = []domain.WorkflowAction{notify, create("Edited"), notify, create("New"), create("New"), create("Original")}
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo)
	s.boundedWorkflowScheduleTick(t.Context(), env.past)
	runs := env.workflowRuns(t)
	if len(runs) != 3 || runs[2].Status != "succeeded" || runs[2].Trigger != "retry" || runs[0].NextRetryAt != nil || runs[1].NextRetryAt != nil {
		t.Fatalf("retry history = %+v", runs)
	}
	check(2, "Edited", "New", "New", "Original")

	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		d := env.definition(data)
		d.NextRunAt, d.LastRunAt = &env.past, nil
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo)
	s.boundedWorkflowScheduleTick(t.Context(), env.past)
	check(4, "Edited", "Edited", "New", "New", "New", "New", "Original", "Original")
}

func TestWorkflowRetryOrdinalReceipts(t *testing.T) {
	for _, edited := range []bool{false, true} {
		name := "unchanged"
		if edited {
			name = "edited"
		}
		t.Run(name, func(t *testing.T) {
			env := workflowCloseSetup(t)
			first := env.priorRun("first", env.workflowID, "failed", 1, &env.past)
			first.ResourceType, first.ResourceID, first.CompletedAt = "", "", &env.fixtureClock
			first.Output = map[string]string{"occurrenceId": first.ID, "issueId": env.issue.ID, "createIssue:1": first.ID, "notify:1": first.ID}
			create := workflowCloseAction("createIssue", "teamId", env.issue.Team.ID, "title", env.issue.Title)
			env.reset(t, workflowCloseCase{
				actions: workflowCloseActions(create, workflowCloseAction("notify"), workflowCloseAction("notify", "recipientId", env.other.ID)),
				seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
					data.WorkflowRuns = []domain.WorkflowRun{first}
					if edited {
						d := env.definition(data)
						d.Actions[0].Config["title"] = "Edited"
						d.UpdatedAt = env.fixtureClock.Add(time.Minute)
					}
				},
			}, nil)
			s := &server{store: env.repo}
			retry := func() domain.WorkflowRun {
				t.Helper()
				run, err := s.runWorkflow(t.Context(), env.workspace, env.workflowID, "retry", "", "", false, first.ID)
				if err != nil || run.Output["issueId"] != env.issue.ID {
					t.Fatalf("retry = %+v, %v", run, err)
				}
				return run
			}
			run := retry()
			if edited {
				if run.Status != "failed" || run.Error != "Workflow needs review. Completed actions were not repeated." || retry().Error != run.Error {
					t.Fatalf("edited retry = %+v", run)
				}
			} else if run.Status != "succeeded" {
				t.Fatalf("unchanged retry = %+v", run)
			}
			data, ok := env.repo.BootstrapFor(env.workspace)
			if !ok || len(data.Issues) != len(env.baseline.Issues) {
				t.Fatal("expected only the original issues")
			}
			var recipients []string
			for _, n := range data.Notifications {
				if n.SourceID == env.workflowID {
					recipients = append(recipients, n.RecipientID)
				}
			}
			if edited && len(recipients) != 0 || !edited && !slices.Equal(recipients, []string{env.other.ID}) {
				t.Fatalf("retry recipients = %v", recipients)
			}
		})
	}
}

func TestWorkflowRetryCorrectedRecipient(t *testing.T) {
	data := domain.Bootstrap{Users: []domain.User{{ID: "a"}, {ID: "b"}}}
	notify := func(id string) domain.WorkflowAction {
		return workflowCloseAction("notify", "recipientId", id)
	}
	d := domain.WorkflowDefinition{ID: "workflow", Actions: []domain.WorkflowAction{notify("a"), notify("missing")}}
	run := domain.WorkflowRun{ID: "first", Output: map[string]string{}}
	if err := applyWorkflowActions(&data, d, &run, true, nil); err == nil || err.Error() != "notification recipient no longer exists" ||
		len(data.Notifications) != 1 || data.Notifications[0].RecipientID != "a" || run.Output["occurrenceId"] != run.ID {
		t.Fatalf("initial run = %+v, notifications = %+v, err = %v", run, data.Notifications, err)
	}
	d.Actions = []domain.WorkflowAction{notify("b")}
	retry := domain.WorkflowRun{ID: "second", Trigger: "retry", Output: run.Output}
	if err := applyWorkflowActions(&data, d, &retry, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(data.Notifications) != 2 || data.Notifications[1].RecipientID != "b" {
		t.Fatalf("want one notification each for a and b, got %+v", data.Notifications)
	}
}

func TestWorkflowRetryKeepsScheduleTimes(t *testing.T) {
	env := workflowCloseSetup(t)
	last := env.past.Add(90 * time.Second)
	due := env.past.Add(120 * time.Second)
	next := env.past.Add(180 * time.Second)
	env.reset(t, workflowCloseCase{defTrigger: "schedule", schedule: "@every 90s", seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
		d := env.definition(data)
		d.LastRunAt, d.NextRunAt = &last, &next
		first := env.priorRun("first", d.ID, "failed", 1, &due)
		first.Trigger, first.ResourceType, first.ResourceID = "schedule", "", ""
		first.Output["occurrenceId"] = first.ID
		second := env.priorRun("second", d.ID, "succeeded", 2, nil)
		second.Trigger, second.ResourceType, second.ResourceID = "schedule", "", ""
		second.ScheduledAt, second.StartedAt, second.CompletedAt = last, last, &last
		data.WorkflowRuns = []domain.WorkflowRun{first, second}
	}}, nil)
	s := &server{store: env.repo}
	s.boundedWorkflowScheduleTick(t.Context(), due)
	runs := env.workflowRuns(t)
	if len(runs) != 3 || runs[2].Trigger != "retry" || runs[2].Status != "succeeded" ||
		runs[2].Output["occurrenceId"] != runs[0].ID || runs[0].NextRetryAt != nil {
		t.Fatalf("retry history = %+v", runs)
	}
	data, ok := env.source(t, "sql-reloaded").BootstrapFor(env.workspace)
	d := env.definition(&data)
	if !ok || d == nil || d.LastRunAt == nil || !d.LastRunAt.Equal(last) || d.NextRunAt == nil || !d.NextRunAt.Equal(next) {
		t.Fatalf("want regular runs at %v and %v, got %+v", last, next, d)
	}
}

func TestWorkflowScheduledRetryByOccurrence(t *testing.T) {
	env := workflowCloseSetup(t)
	env.reset(t, workflowCloseCase{actions: workflowCloseActions(
		workflowCloseAction("notify"),
		workflowCloseAction("notify", "recipientId", "missing-user"),
	)}, nil)
	s := &server{store: env.repo}
	for range 2 {
		run, err := s.executeWorkflow(t.Context(), env.workspace, env.workflowID, "manual", "", "")
		if err != nil || run.Status != "failed" || run.Error != "notification recipient no longer exists" ||
			run.NextRetryAt == nil || run.Output["occurrenceId"] != run.ID || run.Output["notify:1"] != run.ID {
			t.Fatalf("initial run = %+v, %v", run, err)
		}
	}
	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		if len(data.WorkflowRuns) != 2 || data.WorkflowRuns[0].ID == data.WorkflowRuns[1].ID {
			t.Fatalf("expected two occurrences, got %+v", data.WorkflowRuns)
		}
		for i := range data.WorkflowRuns {
			data.WorkflowRuns[i].NextRetryAt = &env.past
		}
		env.definition(data).Actions[1] = workflowCloseAction("notify")
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo)
	s.boundedWorkflowScheduleTick(t.Context(), env.past)
	runs := env.workflowRuns(t)
	if len(runs) != 4 {
		t.Fatalf("want two failures and two retries, got %+v", runs)
	}
	for i, failed := range runs[:2] {
		retry := runs[i+2]
		if failed.NextRetryAt != nil || retry.Trigger != "retry" || retry.Status != "succeeded" ||
			retry.Output["occurrenceId"] != failed.ID || retry.Attempt != failed.Attempt+1 {
			t.Fatalf("failed run = %+v, retry = %+v", failed, retry)
		}
	}
	data, ok := env.repo.BootstrapFor(env.workspace)
	if !ok {
		t.Fatal("missing workspace")
	}
	count := 0
	for _, n := range data.Notifications {
		if n.SourceID == env.workflowID {
			count++
		}
	}
	if count != 4 {
		t.Fatalf("got %d notifications, want each action once per occurrence", count)
	}
}

func TestWorkflowIssueRetryKeepsLaterPriority(t *testing.T) {
	env := workflowCloseSetup(t)
	env.reset(t, workflowCloseCase{defTrigger: "issueCreated", actions: workflowCloseActions(
		workflowCloseAction("createIssue", "teamId", env.issue.Team.ID, "title", "Follow up"),
		workflowCloseAction("setIssuePriority", "priority", "1"),
		workflowCloseAction("notify", "recipientId", "missing-user"),
	), seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
		applyTriggeredWorkflows(data, "issueCreated", "issue", env.issue.ID)
	}}, nil)
	runs := env.workflowRuns(t)
	if len(runs) != 1 || runs[0].Error != "notification recipient no longer exists" || runs[0].Output["issueId"] == "" {
		t.Fatalf("issue trigger = %+v", runs)
	}
	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		issue := env.target(data)
		if issue.Priority != 1 {
			t.Fatalf("initial priority = %d", issue.Priority)
		}
		issue.Priority, issue.PriorityLabel = 3, priorityLabel(3)
		env.definition(data).Actions[2] = workflowCloseAction("addIssueLabel", "labelId", env.plain)
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo)
	s := &server{store: env.repo}
	retry, err := s.executeWorkflow(t.Context(), env.workspace, env.workflowID, "retry", "issue", env.issue.ID)
	if err != nil || retry.Status != "succeeded" || retry.Output["issueId"] != runs[0].Output["issueId"] {
		t.Fatalf("issue retry = %+v, %v", retry, err)
	}
	data, ok := env.repo.BootstrapFor(env.workspace)
	issue := env.target(&data)
	if !ok || issue == nil || issue.Priority != 3 || !slices.Contains(issueLabelIDs(issue.Labels), env.plain) {
		t.Fatalf("expected later priority and new label, got %+v", issue)
	}
}

func TestWorkflowRetryAfterAnotherIssueSucceeds(t *testing.T) {
	for _, writer := range []string{"point", "full-image"} {
		t.Run(writer, func(t *testing.T) {
			env := workflowCloseSetup(t)
			if writer == "full-image" {
				// A workflow sharing an issue ID needs the full image for its event.
				env.workflowID = env.otherIssueID
			}
			env.reset(t, workflowCloseCase{defTrigger: "issueCreated", actions: workflowCloseActions(
				workflowCloseAction("setIssuePriority", "priority", "1"),
				workflowCloseAction("notify", "recipientId", "missing-user"),
			), seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
				applyTriggeredWorkflows(data, "issueCreated", "issue", env.issue.ID)
				issue := env.target(data)
				if issue.Priority != 1 {
					t.Fatalf("first action set priority to %d", issue.Priority)
				}
				issue.Priority, issue.PriorityLabel = 3, priorityLabel(3)
				env.definition(data).Actions[1] = workflowCloseAction("addIssueLabel", "labelId", env.plain)
				applyTriggeredWorkflows(data, "issueCreated", "issue", env.otherIssueID)
			}}, nil)
			runs := env.workflowRuns(t)
			if len(runs) != 2 || runs[0].Status != "failed" || runs[0].Output["occurrenceId"] != runs[0].ID ||
				runs[1].Status != "succeeded" || runs[1].ResourceID != env.otherIssueID {
				t.Fatalf("issue triggers = %+v", runs)
			}
			s := &server{store: env.repo, authDisabled: true}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/workflow-runs/{runId}/retry", s.retryWorkflowRun)
			path := func(id string) string { return "/api/workflow-runs/" + id + "/retry?workspace=" + env.workspace }
			before := store.WorkflowRunFullImageAttemptsForTesting()
			retry := requestJSON[domain.WorkflowRun](t, mux, http.MethodPost, path(runs[0].ID), nil, http.StatusAccepted)
			if full := store.WorkflowRunFullImageAttemptsForTesting() > before; full != (writer == "full-image") {
				t.Fatalf("full-image retry = %t", full)
			}
			if retry.Status != "succeeded" || retry.ResourceID != env.issue.ID || retry.Output["occurrenceId"] != runs[0].ID {
				t.Fatalf("retry = %+v", retry)
			}
			data, _ := env.source(t, "sql-reloaded").BootstrapFor(env.workspace)
			if issue := env.target(&data); issue == nil || issue.Priority != 3 || !slices.Contains(issueLabelIDs(issue.Labels), env.plain) {
				t.Fatalf("expected only the unfinished action on the first issue, got %+v", issue)
			}
			for _, id := range []string{runs[0].ID, runs[1].ID} {
				body := requestJSON[map[string]string](t, mux, http.MethodPost, path(id), nil, http.StatusConflict)
				if body["error"] != "This workflow run has already succeeded" {
					t.Fatalf("retry after success = %v", body)
				}
			}
			if history := env.workflowRuns(t); len(history) != 3 || history[2].ID != retry.ID {
				t.Fatalf("retry history = %+v", history)
			}
		})
	}
}

func TestWorkflowRetryEarlierIssue(t *testing.T) {
	env := workflowCloseSetup(t)
	env.reset(t, workflowCloseCase{defTrigger: "issueCreated", actions: workflowCloseActions(
		workflowCloseAction("setIssuePriority", "priority", "1"),
		workflowCloseAction("notify", "recipientId", "missing-user"),
	), seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
		applyTriggeredWorkflows(data, "issueCreated", "issue", env.issue.ID)
		applyTriggeredWorkflows(data, "issueCreated", "issue", env.otherIssueID)
	}}, nil)
	runs := env.workflowRuns(t)
	if len(runs) != 2 || runs[0].ID == runs[1].ID {
		t.Fatalf("issue triggers = %+v", runs)
	}
	for _, run := range runs {
		if run.Error != "notification recipient no longer exists" || run.Output["occurrenceId"] != run.ID {
			t.Fatalf("initial failure = %+v", run)
		}
	}
	s := &server{store: env.repo, authDisabled: true}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/workflow-runs/{runId}/retry", s.retryWorkflowRun)
	path := func(id string) string { return "/api/workflow-runs/" + id + "/retry?workspace=" + env.workspace }
	for _, run := range runs {
		retry := requestJSON[domain.WorkflowRun](t, mux, http.MethodPost, path(run.ID), nil, http.StatusAccepted)
		if retry.Status != "failed" || retry.NextRetryAt == nil || retry.Attempt != 2 || retry.Output["occurrenceId"] != run.ID {
			t.Fatalf("retry = %+v", retry)
		}
	}
	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		issue := env.target(data)
		issue.Priority, issue.PriorityLabel = 3, priorityLabel(3)
		env.definition(data).Actions[1] = workflowCloseAction("addIssueLabel", "labelId", env.plain)
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo)
	retry := requestJSON[domain.WorkflowRun](t, mux, http.MethodPost, path(runs[0].ID), nil, http.StatusAccepted)
	history := env.workflowRuns(t)
	if retry.Status != "succeeded" || retry.Attempt != 3 || len(history) != 5 || history[2].NextRetryAt != nil || history[3].NextRetryAt == nil {
		t.Fatalf("retry history = %+v", history)
	}
	data, _ := env.repo.BootstrapFor(env.workspace)
	if issue := env.target(&data); issue == nil || issue.Priority != 3 || !slices.Contains(issueLabelIDs(issue.Labels), env.plain) {
		t.Fatalf("expected the unfinished action on the first issue, got %+v", issue)
	}
	requestJSON[any](t, mux, http.MethodPost, path(runs[0].ID), nil, http.StatusConflict)
}

func TestWorkflowRetryOccurrenceLimit(t *testing.T) {
	env := workflowCloseSetup(t)
	s := &server{store: env.repo}
	missing := workflowCloseAction("notify", "recipientId", "missing-user")
	t.Run("fresh allowance after successes", func(t *testing.T) {
		env.reset(t, workflowCloseCase{maxAttempts: 3, actions: workflowCloseActions(missing),
			seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
				data.WorkflowRuns = []domain.WorkflowRun{
					env.priorRun("first", env.workflowID, "succeeded", 1, nil),
					env.priorRun("second", env.workflowID, "succeeded", 2, nil),
				}
			}}, nil)
		run, err := s.executeWorkflow(t.Context(), env.workspace, env.workflowID, "manual", "", "")
		if err != nil || run.Status != "failed" || run.Attempt != 3 || run.Output["occurrenceId"] != run.ID {
			t.Fatalf("independent failure = %+v, %v", run, err)
		}
		occurrence := run.ID
		for _, delay := range []time.Duration{2 * time.Minute, 4 * time.Minute} {
			if run.CompletedAt == nil || run.NextRetryAt == nil || !run.NextRetryAt.Equal(run.CompletedAt.Add(delay)) {
				t.Fatalf("want another attempt after %v, got %+v", delay, run)
			}
			env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
				data.WorkflowRuns[len(data.WorkflowRuns)-1].NextRetryAt = &env.past
			})
			metadataReloadSourceReloadSource(t, env.database, env.repo)
			run, err = s.runWorkflow(t.Context(), env.workspace, env.workflowID, "retry", "", "", true, occurrence)
			if err != nil || run.Error != "notification recipient no longer exists" || run.Output["occurrenceId"] != occurrence {
				t.Fatalf("retry = %+v, %v", run, err)
			}
		}
		if run.NextRetryAt != nil || run.Attempt != 5 {
			t.Fatalf("expected the last attempt, got %+v", run)
		}
	})
	t.Run("editing clears exhausted retries", func(t *testing.T) {
		env.reset(t, workflowCloseCase{maxAttempts: 3, actions: workflowCloseActions(missing)}, nil)
		run, err := s.executeWorkflow(t.Context(), env.workspace, env.workflowID, "manual", "", "")
		if err != nil || run.NextRetryAt == nil {
			t.Fatalf("first failure = %+v, %v", run, err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("PATCH /api/workflows/{id}", s.updateWorkflowDefinition)
		receiptRequest[domain.WorkflowDefinition](t, workspaceFixtureContext(t.Context()), mux, http.MethodPatch,
			"/api/workflows/"+env.workflowID, env.workspace, "",
			workflowInput{Name: "Updated", Trigger: "manual", Actions: []domain.WorkflowAction{missing}, MaxAttempts: 1}, http.StatusOK)
		if runs := env.workflowRuns(t); len(runs) != 1 || runs[0].ID != run.ID || runs[0].NextRetryAt != nil {
			t.Fatalf("history after editing the definition = %+v", runs)
		}
	})
	t.Run("lowered limit", func(t *testing.T) {
		env.reset(t, workflowCloseCase{maxAttempts: 3, actions: workflowCloseActions(missing)}, nil)
		run, err := s.executeWorkflow(t.Context(), env.workspace, env.workflowID, "manual", "", "")
		if err != nil || run.NextRetryAt == nil {
			t.Fatalf("first failure = %+v, %v", run, err)
		}
		env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
			data.WorkflowRuns[0].NextRetryAt = &env.past
			env.definition(data).MaxAttempts = 1
		})
		metadataReloadSourceReloadSource(t, env.database, env.repo)
		if _, err := s.runWorkflow(t.Context(), env.workspace, env.workflowID, "retry", "", "", true, run.ID); !errors.Is(err, errWorkflowNotDue) {
			t.Fatalf("automatic retry at the limit = %v", err)
		}
		if runs := env.workflowRuns(t); len(runs) != 1 || runs[0].ID != run.ID {
			t.Fatalf("history after lowering the limit = %+v", runs)
		}
	})
}

func TestWorkflowLegacyFirstRetryAfterLimitChange(t *testing.T) {
	for _, trigger := range []string{"manual", "schedule", "retry"} {
		t.Run(trigger, func(t *testing.T) {
			env := workflowCloseSetup(t)
			failed := env.priorRun("due", env.workflowID, "failed", 2, &env.past)
			failed.Trigger = trigger
			env.reset(t, workflowCloseCase{maxAttempts: 3, seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
				first := env.priorRun("earlier", env.workflowID, "succeeded", 1, nil)
				if trigger == "retry" {
					first.Status = "failed"
				}
				data.WorkflowRuns = []domain.WorkflowRun{first, failed}
			}}, nil)
			s := &server{store: env.repo}
			mux := http.NewServeMux()
			mux.HandleFunc("PATCH /api/workflows/{id}", s.updateWorkflowDefinition)
			receiptRequest[domain.WorkflowDefinition](t, workspaceFixtureContext(t.Context()), mux, http.MethodPatch,
				"/api/workflows/"+env.workflowID, env.workspace, "",
				workflowInput{Name: "Updated", Trigger: "manual", Actions: []domain.WorkflowAction{workflowCloseAction("notify")}, MaxAttempts: 2}, http.StatusOK)
			if runs := env.workflowRuns(t); len(runs) != 2 || (runs[1].NextRetryAt == nil) != (trigger == "retry") {
				t.Fatalf("history after lowering the limit = %+v", runs)
			}
			s.boundedWorkflowScheduleTick(t.Context(), env.past)
			runs := env.workflowRuns(t)
			if trigger == "retry" {
				if len(runs) != 2 {
					t.Fatalf("exhausted retry ran again: %+v", runs)
				}
			} else if len(runs) != 3 || runs[1].NextRetryAt != nil || runs[2].Status != "succeeded" ||
				runs[2].Attempt != 3 || runs[2].Output["occurrenceId"] != failed.ID {
				t.Fatalf("first automatic retry = %+v", runs)
			}
		})
	}
}

func TestWorkflowRetryLegacyIssueByRunID(t *testing.T) {
	for _, writer := range []string{"point", "full-image"} {
		t.Run(writer, func(t *testing.T) {
			env := workflowCloseSetup(t)
			if writer == "full-image" {
				env.workflowID = env.otherIssueID
			}
			first := env.priorRun("first", env.workflowID, "failed", 1, &env.past)
			if writer == "full-image" {
				first.Output["occurrenceId"] = ""
			}
			other := env.priorRun("other", env.workflowID, "failed", 4, &env.futureTime)
			other.ResourceID = env.otherIssueID
			env.reset(t, workflowCloseCase{actions: workflowCloseActions(workflowCloseAction("setIssuePriority", "priority", "1")),
				seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
					data.WorkflowRuns = []domain.WorkflowRun{first, other}
				}}, nil)
			s := &server{store: env.repo, authDisabled: true}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/workflow-runs/{runId}/retry", s.retryWorkflowRun)
			path := "/api/workflow-runs/" + first.ID + "/retry?workspace=" + env.workspace
			retry := requestJSON[domain.WorkflowRun](t, mux, http.MethodPost, path, nil, http.StatusAccepted)
			if retry.Status != "succeeded" || retry.Attempt != 2 || retry.ResourceID != first.ResourceID || retry.Output["occurrenceId"] != first.ID {
				t.Fatalf("retry = %+v", retry)
			}
			requestJSON[any](t, mux, http.MethodPost, path, nil, http.StatusConflict)
			runs := env.workflowRuns(t)
			if len(runs) != 3 || runs[0].NextRetryAt != nil || runs[1].NextRetryAt == nil || !runs[1].NextRetryAt.Equal(env.futureTime) {
				t.Fatalf("retry history = %+v", runs)
			}
		})
	}
}

func TestWorkflowLegacyAutomaticRetryByRunID(t *testing.T) {
	for _, writer := range []string{"point", "full-image"} {
		t.Run(writer, func(t *testing.T) {
			env := workflowCloseSetup(t)
			if writer == "full-image" {
				env.workflowID = env.otherIssueID
			}
			failed := env.priorRun("due", env.workflowID, "failed", 1, &env.past)
			test := workflowCloseCase{maxAttempts: 1, seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
				data.WorkflowRuns = []domain.WorkflowRun{failed}
			}}
			env.reset(t, test, nil)
			s := &server{store: env.repo, authDisabled: true}
			s.boundedWorkflowScheduleTick(t.Context(), env.past)
			if runs := env.workflowRuns(t); len(runs) != 1 || runs[0].NextRetryAt == nil {
				t.Fatalf("history at the attempt limit = %+v", runs)
			}
			test.maxAttempts = 2
			env.reset(t, test, nil)
			before := store.WorkflowRunFullImageAttemptsForTesting()
			s.boundedWorkflowScheduleTick(t.Context(), env.past)
			if full := store.WorkflowRunFullImageAttemptsForTesting() > before; full != (writer == "full-image") {
				t.Fatalf("full-image retry = %t", full)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/workflow-runs/{runId}/retry", s.retryWorkflowRun)
			path := "/api/workflow-runs/" + failed.ID + "/retry?workspace=" + env.workspace
			body := requestJSON[map[string]string](t, mux, http.MethodPost, path, nil, http.StatusConflict)
			if body["error"] != "This workflow run has already succeeded" {
				t.Fatalf("retry after success = %v", body)
			}
			runs := env.workflowRuns(t)
			if len(runs) != 2 || runs[0].NextRetryAt != nil || runs[1].Trigger != "retry" || runs[1].Status != "succeeded" ||
				runs[1].Attempt != 2 || runs[1].Output["occurrenceId"] != failed.ID {
				t.Fatalf("automatic retry history = %+v", runs)
			}
		})
	}
}

func TestWorkflowLegacyRetryUsesLatestIssue(t *testing.T) {
	for _, writer := range []string{"point", "full-image"} {
		t.Run(writer, func(t *testing.T) {
			env := workflowCloseSetup(t)
			if writer == "full-image" {
				env.workflowID = env.otherIssueID
			}
			older := env.priorRun("older", env.workflowID, "failed", 1, &env.past)
			latest := env.priorRun("latest", env.workflowID, "failed", 2, &env.past)
			latest.ResourceID = env.otherIssueID
			env.reset(t, workflowCloseCase{actions: workflowCloseActions(workflowCloseAction("setIssuePriority", "priority", "1")),
				seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
					data.WorkflowRuns = []domain.WorkflowRun{older, latest}
					issue, err := issueByID(data, latest.ResourceID)
					if err != nil {
						t.Fatal(err)
					}
					issue.Priority, issue.PriorityLabel = 4, priorityLabel(4)
				}}, nil)
			s := &server{store: env.repo}
			s.boundedWorkflowScheduleTick(t.Context(), env.past)
			runs := env.workflowRuns(t)
			if len(runs) != 3 || runs[0].ID != older.ID || runs[0].NextRetryAt == nil || !runs[0].NextRetryAt.Equal(env.past) ||
				runs[1].ID != latest.ID || runs[1].NextRetryAt != nil || runs[2].Trigger != "retry" || runs[2].Status != "succeeded" ||
				runs[2].Attempt != 3 || runs[2].Output["occurrenceId"] != latest.ID ||
				runs[2].ResourceType != latest.ResourceType || runs[2].ResourceID != latest.ResourceID {
				t.Fatalf("automatic retry history = %+v", runs)
			}
			for id, want := range map[string]int{older.ResourceID: 4, latest.ResourceID: 1} {
				issue, err := env.repo.IssueRecord(t.Context(), env.workspace, id)
				if err != nil || issue.Priority != want {
					t.Fatalf("issue %s priority = %d, want %d, err = %v", id, issue.Priority, want, err)
				}
			}
			s.boundedWorkflowScheduleTick(t.Context(), env.past)
			if after := env.workflowRuns(t); !reflect.DeepEqual(runs, after) {
				t.Fatalf("second tick changed retry history = %+v", after)
			}
		})
	}
}

func TestWorkflowLegacySupersededFailuresSkipTransactions(t *testing.T) {
	for _, kind := range []string{"latest", "independent occurrence"} {
		t.Run(kind, func(t *testing.T) {
			env := workflowCloseSetup(t)
			due := env.priorRun("due", env.workflowID, "failed", 2, &env.past)
			if kind == "independent occurrence" {
				due.Output["occurrenceId"] = due.ID
			}
			env.reset(t, workflowCloseCase{seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
				for i := range 497 {
					data.WorkflowRuns = append(data.WorkflowRuns, env.priorRun(fmt.Sprintf("past-%d", i), env.workflowID, "succeeded", 1, nil))
				}
				old := env.priorRun("old", env.workflowID, "failed", 1, &env.past)
				old.ResourceID = "issue_elsewhere"
				data.WorkflowRuns = append(data.WorkflowRuns, old)
				if kind == "independent occurrence" {
					data.WorkflowRuns = append(data.WorkflowRuns, due, env.priorRun("newer", env.workflowID, "succeeded", 1, nil))
				} else {
					data.WorkflowRuns = append(data.WorkflowRuns, env.priorRun("older", env.workflowID, "failed", 1, &env.past), due)
				}
			}}, nil)
			s := &server{store: env.source(t, "sql-reloaded")}
			var starts atomic.Int64
			ctx := store.WithSQLTransactionCountForTesting(t.Context(), &starts)
			s.boundedWorkflowScheduleTick(ctx, env.past)
			runs := env.workflowRuns(t)
			if starts.Swap(0) == 0 || len(runs) != 500 || runs[496].ID != env.prefix+"old" || runs[496].NextRetryAt == nil ||
				runs[499].Trigger != "retry" || runs[499].Status != "succeeded" || runs[499].Output["occurrenceId"] != due.ID {
				t.Fatalf("expected one retry of %s in a full history of 500 runs, got %d runs", due.ID, len(runs))
			}
			s.boundedWorkflowScheduleTick(ctx, env.past)
			if n := starts.Load(); n != 0 {
				t.Fatalf("second tick started %d transactions, want zero", n)
			}
			if after := env.workflowRuns(t); !reflect.DeepEqual(runs, after) {
				t.Fatal("second tick changed retry history")
			}
		})
	}
}

func TestWorkflowLegacySupersededFailuresStayUntouched(t *testing.T) {
	env := workflowCloseSetup(t)
	env.reset(t, workflowCloseCase{seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
		for i := range 10 {
			run := env.priorRun(fmt.Sprintf("old-%d", i), env.workflowID, "failed", 1, &env.past)
			data.WorkflowRuns = append(data.WorkflowRuns, run)
		}
		data.WorkflowRuns = append(data.WorkflowRuns, env.priorRun("latest", env.workflowID, "succeeded", 2, nil))
	}}, nil)
	before := env.workflowRuns(t)
	s := &server{store: env.source(t, "sql-reloaded")}
	s.boundedWorkflowScheduleTick(t.Context(), time.Now().UTC())
	if after := env.workflowRuns(t); len(before) != 11 || !reflect.DeepEqual(before, after) {
		t.Fatalf("superseded history changed from %+v to %+v", before, after)
	}
}

func TestWorkflowLegacyManualRetryKeepsDueSchedule(t *testing.T) {
	env := workflowCloseSetup(t)
	due := env.past.Add(90 * time.Second)
	failed := env.priorRun("scheduled", env.workflowID, "failed", 1, nil)
	failed.Trigger, failed.ResourceType, failed.ResourceID = "schedule", "", ""
	failed.Output["occurrenceId"] = ""
	env.reset(t, workflowCloseCase{defTrigger: "schedule", schedule: "@every 90s", seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
		d := env.definition(data)
		d.LastRunAt, d.NextRunAt = &env.past, &due
		data.WorkflowRuns = []domain.WorkflowRun{failed}
	}}, nil)
	s := &server{store: env.repo, authDisabled: true}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/workflow-runs/{runId}/retry", s.retryWorkflowRun)
	path := "/api/workflow-runs/" + failed.ID + "/retry?workspace=" + env.workspace
	retry := requestJSON[domain.WorkflowRun](t, mux, http.MethodPost, path, nil, http.StatusAccepted)
	if retry.Status != "succeeded" || retry.Output["occurrenceId"] != failed.ID {
		t.Fatalf("manual retry = %+v", retry)
	}
	data, ok := env.source(t, "sql-reloaded").BootstrapFor(env.workspace)
	d := env.definition(&data)
	if !ok || d == nil || d.LastRunAt == nil || !d.LastRunAt.Equal(env.past) || d.NextRunAt == nil || !d.NextRunAt.Equal(due) {
		t.Fatalf("want regular runs at %v and %v, got %+v", env.past, due, d)
	}
	s.boundedWorkflowScheduleTick(t.Context(), due)
	if runs := env.workflowRuns(t); len(runs) != 3 || runs[2].Trigger != "schedule" || runs[2].Status != "succeeded" {
		t.Fatalf("regular run at %v, history = %+v", due, runs)
	}
}

func TestWorkflowRetrySkipsNoticeForRemovedIssue(t *testing.T) {
	env := workflowCloseSetup(t)
	first := env.priorRun("first", env.workflowID, "failed", 1, &env.past)
	first.ResourceID = env.prefix + "removed"
	first.Output["occurrenceId"] = first.ID
	env.reset(t, workflowCloseCase{
		actions: workflowCloseActions(workflowCloseAction("notify"),
			workflowCloseAction("createIssue", "teamId", env.issue.Team.ID, "title", "Follow up")),
		seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
			data.WorkflowRuns = []domain.WorkflowRun{first}
		},
	}, nil)
	s := &server{store: env.repo}
	run, err := s.runWorkflow(t.Context(), env.workspace, env.workflowID, "retry", "issue", first.ResourceID, true, first.ID)
	if err != nil || run.Status != "succeeded" || run.Output["issueId"] == "" {
		t.Fatalf("expected the remaining action to run, got %+v, %v", run, err)
	}
	data := env.database.bootstrap(t)
	for _, notice := range data.Notifications {
		if notice.SourceID == env.workflowID {
			t.Fatalf("unexpected workflow notice for %q", notice.IssueID)
		}
	}
}
