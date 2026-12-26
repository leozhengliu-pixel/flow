package main

import (
	"errors"
	"slices"
	"testing"

	"flow/api/internal/domain"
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

	// Keep completed actions across edits and run both identical new actions.
	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		data.WorkflowRuns[1].NextRetryAt = &env.past
		env.definition(data).Actions = []domain.WorkflowAction{notify, create("Edited"), notify, create("New"), create("New")}
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo)
	s.boundedWorkflowScheduleTick(t.Context(), env.past)
	runs := env.workflowRuns(t)
	if len(runs) != 3 || runs[2].Status != "succeeded" || runs[2].Trigger != "retry" || runs[0].NextRetryAt != nil || runs[1].NextRetryAt != nil {
		t.Fatalf("retry history = %+v", runs)
	}
	check(2, "New", "New", "Original")

	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		d := env.definition(data)
		d.NextRunAt, d.LastRunAt = &env.past, nil
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo)
	s.boundedWorkflowScheduleTick(t.Context(), env.past)
	check(4, "Edited", "New", "New", "New", "New", "Original")
}

func TestWorkflowIssueRetryKeepsLaterPriority(t *testing.T) {
	env := workflowCloseSetup(t)
	env.reset(t, workflowCloseCase{defTrigger: "issueCreated", actions: workflowCloseActions(
		workflowCloseAction("setIssuePriority", "priority", "1"),
		workflowCloseAction("notify", "recipientId", "missing-user"),
	), seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
		applyTriggeredWorkflows(data, "issueCreated", "issue", env.issue.ID)
	}}, nil)
	runs := env.workflowRuns(t)
	if len(runs) != 1 || runs[0].Error != "notification recipient no longer exists" {
		t.Fatalf("issue trigger = %+v", runs)
	}
	env.peerWrite(t, func(env *workflowCloseEnv, data *domain.Bootstrap) {
		issue := env.target(data)
		if issue.Priority != 1 {
			t.Fatalf("initial priority = %d", issue.Priority)
		}
		issue.Priority, issue.PriorityLabel = 3, priorityLabel(3)
		env.definition(data).Actions[1] = workflowCloseAction("addIssueLabel", "labelId", env.plain)
	})
	metadataReloadSourceReloadSource(t, env.database, env.repo)
	s := &server{store: env.repo}
	retry, err := s.executeWorkflow(t.Context(), env.workspace, env.workflowID, "retry", "issue", env.issue.ID)
	if err != nil || retry.Status != "succeeded" {
		t.Fatalf("issue retry = %+v, %v", retry, err)
	}
	data, ok := env.repo.BootstrapFor(env.workspace)
	issue := env.target(&data)
	if !ok || issue == nil || issue.Priority != 3 || !slices.Contains(issueLabelIDs(issue.Labels), env.plain) {
		t.Fatalf("expected later priority and new label, got %+v", issue)
	}
}
