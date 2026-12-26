package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestWorkflowScheduleBeyondWindow(t *testing.T) {
	env := workflowCloseSetup(t)
	s := &server{store: env.repo}
	now := time.Now().UTC()
	// The weekday of the previous leap day cannot recur on a leap day next year.
	due := time.Date(now.Year()-1, 2, 29, 0, 0, 0, 0, time.UTC)
	for due.Month() != time.February {
		due = time.Date(due.Year()-1, 2, 29, 0, 0, 0, 0, time.UTC)
	}
	schedule := fmt.Sprintf("0 0 29 2 %d", due.Weekday())
	if next, err := nextWorkflowSchedule(schedule, due.Add(-time.Minute)); err != nil || !next.Equal(due) {
		t.Fatalf("first occurrence=%v err=%v", next, err)
	}
	for _, tc := range []struct {
		name              string
		actions, wantRuns int
	}{
		{"reminder", 1, 1}, {"multiple-actions", 2, 1}, {"already-ran", 1, 0}, {"failed", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env.workflowID = idgen.New("workflow_")
			env.reset(t, workflowCloseCase{defTrigger: "schedule", schedule: schedule, seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
				d := env.definition(data)
				d.NextRunAt = &due
				if tc.actions == 0 {
					d.Actions = []domain.WorkflowAction{workflowCloseAction("assignIssue")}
				} else if tc.actions == 2 {
					d.Actions = append(d.Actions, workflowCloseAction("notify", "recipientId", env.other.ID))
				}
				if tc.wantRuns == 0 {
					done := due.Add(time.Second)
					d.LastRunAt, d.LastRunStatus, d.UpdatedAt = &done, "succeeded", done
				}
			}}, nil)
			for range 2 {
				if err := env.repo.ReloadWorkspace(t.Context(), env.workspace); err != nil {
					t.Fatal(err)
				}
				s.boundedWorkflowScheduleTick(s.coldWorkerContext(t.Context()), now)
			}
			runs := env.workflowRuns(t)
			wantStatus := "succeeded"
			if tc.actions == 0 {
				wantStatus = "failed"
			}
			if len(runs) != tc.wantRuns || len(runs) > 0 && (runs[0].Status != wantStatus || runs[0].NextRetryAt != nil) {
				t.Fatalf("runs=%v", runs)
			}
			rows := env.database.query(t, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='workflowDefinitions'", env.workspace)
			defer rows.Close()
			var raw []byte
			var d domain.WorkflowDefinition
			if !rows.Next() || rows.Scan(&raw) != nil || json.Unmarshal(raw, &d) != nil || d.ID != env.workflowID || d.Enabled || d.NextRunAt != nil || d.LastRunAt == nil {
				t.Fatalf("expected a stopped schedule, got %s", raw)
			}
			rows.Close()
			rows = env.database.query(t, "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification'", env.workspace)
			defer rows.Close()
			count := 0
			for rows.Next() {
				var n domain.Notification
				if rows.Scan(&raw) != nil || json.Unmarshal(raw, &n) != nil {
					t.Fatal("invalid notification")
				}
				if n.SourceID == env.workflowID {
					count++
				}
			}
			if err := rows.Err(); err != nil || count != tc.actions*tc.wantRuns {
				t.Fatalf("notifications=%d err=%v", count, err)
			}
		})
	}
}

// Both replicas have already selected the same due definition. Rechecking
// inside the writer must also reject the second replica's retained ticket.
func TestScheduledNotifyPeerTicket(t *testing.T) {
	env := workflowCloseSetup(t)
	env.workflowID = idgen.New("workflow_")
	env.reset(t, workflowCloseCase{defTrigger: "schedule", schedule: "@every 1h", maxAttempts: 3}, nil)
	defer checkMySQLCaptureStep(t, env.repo, env.workspace, "workflowDefinitions", env.workflowID)()
	ctx := t.Context()
	now := time.Now().UTC()
	replicas := []*store.SQLiteStore{env.repo, env.peer}
	var selected []store.WorkflowScheduleItem
	for _, repo := range replicas {
		if err := repo.ReloadWorkspace(ctx, env.workspace); err != nil {
			t.Fatal(err)
		}
		schedule, found, err := repo.BeginWorkflowScheduleRead(ctx, env.workspace)
		if err != nil || !found {
			t.Fatalf("schedule found=%t err=%v", found, err)
		}
		defer schedule.Close()
		if err := schedule.VisitDue(ctx, now, func(item store.WorkflowScheduleItem) error {
			if item.WorkflowID == env.workflowID {
				selected = append(selected, item)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(selected) != 2 {
		t.Fatalf("selected %d tickets", len(selected))
	}
	coordinator := &deliveryOutcomesCoordinator{}
	var events []domain.DomainEvent
	var realtime []domain.RealtimeEvent
	var winner domain.WorkflowRun
	for i, repo := range replicas {
		repo.SetWorkspaceCoordinator(coordinator)
		defer repo.SetWorkspaceCoordinator(nil)
		repo.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
		defer repo.SetWebhookSink(nil)
		repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { realtime = append(realtime, e) })
		defer repo.SetRealtimeSink(nil)
		item := selected[i]
		s := &server{store: repo}
		runCtx, release := beginIndependentMetadataOutputReads(ctx)
		run, err := s.runWorkflow(runCtx, env.workspace, item.WorkflowID, item.Trigger, item.ResourceType, item.ResourceID, true)
		release()
		if i == 0 {
			if err != nil || run.Status != "succeeded" || run.Attempt != 1 {
				t.Fatalf("first status=%s attempt=%d err=%v", run.Status, run.Attempt, err)
			}
			winner = run
		} else if !errors.Is(err, errWorkflowNotDue) {
			t.Fatalf("second err=%v", err)
		}
	}
	if len(events) != 1 || len(realtime) != 2 || events[0].Type != "workflow_run.executed" || events[0].AggregateID != env.workflowID {
		t.Fatalf("events=%d realtime=%d", len(events), len(realtime))
	}
	var noticeID string
	for _, e := range realtime {
		switch e.Type {
		case "notification.created":
			var payload struct{ ID, RecipientID string }
			if json.Unmarshal(e.Payload, &payload) != nil || payload.RecipientID != env.viewer.ID || payload.ID != e.AggregateID || payload.ID == "" || noticeID != "" {
				t.Fatal("unexpected notification signal")
			}
			noticeID = payload.ID
		case "workflow_run.executed":
			if e.ID != events[0].ID || e.AggregateID != env.workflowID {
				t.Fatal("unexpected run signal")
			}
		default:
			t.Fatalf("unexpected realtime type %q", e.Type)
		}
	}
	if runs := env.workflowRuns(t); len(runs) != 1 || runs[0].ID != winner.ID {
		t.Fatalf("persisted runs=%d", len(runs))
	}
	rows := env.database.query(t, "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification'", env.workspace)
	defer rows.Close()
	count := 0
	for rows.Next() {
		var raw []byte
		var n domain.Notification
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Fatal(err)
		}
		if n.SourceID != env.workflowID {
			continue
		}
		if n.ID != noticeID || n.Type != "workflow" || n.Actor.ID != env.viewer.ID || n.RecipientID != env.viewer.ID {
			t.Fatal("notification lost viewer or recipient")
		}
		count++
	}
	if err := rows.Err(); err != nil || count != 1 {
		t.Fatalf("notifications=%d err=%v", count, err)
	}
	coordinator.mu.Lock()
	locks := coordinator.locks
	coordinator.mu.Unlock()
	t.Logf("selected=2 committed=1 notifications=1 coordinator=%d", locks)
	if locks != 0 {
		t.Errorf("scheduled notify used workspace coordinator %d times", locks)
	}
}
