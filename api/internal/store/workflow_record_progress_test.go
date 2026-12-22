package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer edits only a project after VisitDue selects a scheduled reminder.
// The run must commit, without waiting for a workspace publication build.
func TestWorkflowRecordProgressAfterPeerSummary(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	const workflow = "workflow_record_reminder"
	const summary = "peer changed only the project"
	const runID = "workflow_run_reminder"
	const noticeID = "notification_workflow_reminder"
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	next := now.Add(time.Minute)
	creator := f.data.Viewer.ID
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "workflow.created", workflow, nil, func(data *domain.Bootstrap) error {
		data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{
			ID: workflow, Name: "Load reminder 0", CreatorID: creator, Enabled: true,
			Trigger: "schedule", Schedule: "* * * * *", MaxAttempts: 3, NextRunAt: &now,
			Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{}}},
		})
		data.WorkflowRuns = []domain.WorkflowRun{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	peer := coldIncrementalReloadedView(t, f, ws)
	before, err := view.WorkspacePeerState(ctx, ws)
	if err != nil || !before.Current {
		t.Fatalf("initial state=%+v err=%v", before, err)
	}
	var locks, lockedCallbacks, callbacks, scans int
	var trace WorkspaceReloadTrace
	var events []domain.RealtimeEvent
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		return apply()
	}))
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
	schedule, found, err := view.BeginWorkflowScheduleRead(ctx, ws)
	if err != nil || !found {
		t.Fatalf("schedule found=%t err=%v", found, err)
	}
	defer schedule.Close()
	var full, fallback int64
	err = schedule.VisitDue(ctx, now, func(item WorkflowScheduleItem) error {
		if item.WorkflowID != workflow {
			return nil
		}
		if item.Trigger != "schedule" || item.ResourceType != "" || item.ResourceID != "" {
			t.Fatalf("unexpected reminder %+v", item)
		}
		if err := editSummary(summaryEditContext(ctx, f.data.Viewer), peer, ws, summary, nil); err != nil {
			return err
		}
		lag, err := view.WorkspacePeerState(ctx, ws)
		if err != nil || lag.Current || lag.AuthzEpoch != before.AuthzEpoch || lag.MetadataRevision <= before.MetadataRevision {
			t.Fatalf("expected project-only lag before=%+v lag=%+v err=%v", before, lag, err)
		}

		// Measure only the workflow write, excluding peer setup and verification reloads.
		output := WithWorkspaceReloadTrace(scaleResourceOutputContext(t), &trace)
		output = WithSQLStatementObserver(output, func(query string) {
			if strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
				scans++
			}
		})
		reloads, attempts := residentReloadFulls.Load(), WorkflowRunFullImageAttemptsForTesting()
		handled, err := view.TryScheduledNotify(output, ws, item, func(data *domain.Bootstrap) error {
			callbacks++
			if view.writeMu.TryLock() {
				view.writeMu.Unlock()
			} else {
				lockedCallbacks++
			}
			// Mirror the scheduler's due check and notify action with fixed IDs and clock.
			i := slices.IndexFunc(data.WorkflowDefinitions, func(d domain.WorkflowDefinition) bool { return d.ID == workflow })
			if i < 0 || len(data.WorkflowRuns) != 0 {
				return errors.New("missing definition or unexpected prior run")
			}
			d := &data.WorkflowDefinitions[i]
			if !d.Enabled || d.Trigger != item.Trigger || d.NextRunAt == nil || d.NextRunAt.After(now) ||
				len(d.Actions) != 1 || d.Actions[0].Type != "notify" || len(d.Actions[0].Config) != 0 {
				return errors.New("expected a due reminder with default recipient")
			}
			if d.CreatorID != creator || data.Viewer.ID != creator ||
				!slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == creator }) ||
				data.FormerMembers == nil || data.FormerMembers()[creator] {
				return errors.New("missing active recipient or viewer")
			}
			data.Notifications = append(data.Notifications, domain.Notification{
				ID: noticeID, RecipientID: d.CreatorID, Type: "workflow", SourceType: "workflow", SourceID: d.ID,
				Actor: data.Viewer, Category: "loops", GroupKey: "workflow:" + d.ID, OccurrenceCount: 1,
				LatestActorIDs: []string{data.Viewer.ID}, CreatedAt: now, UpdatedAt: now,
			})
			data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{
				ID: runID, WorkflowID: d.ID, Trigger: item.Trigger, Status: "succeeded", Attempt: 1,
				Output: map[string]string{}, ScheduledAt: now, StartedAt: now, CompletedAt: &now,
			})
			d.LastRunAt, d.UpdatedAt, d.NextRunAt = &now, now, &next
			d.LastRunStatus, d.ConsecutiveErr = "succeeded", 0
			return nil
		})
		if !handled {
			t.Fatal("scheduled reminder unexpectedly needs compatibility execution")
		}
		full = residentReloadFulls.Load() - reloads
		fallback = WorkflowRunFullImageAttemptsForTesting() - attempts
		return err
	})
	if err != nil || callbacks != 1 || len(events) != 1 || events[0].Type != "workflow_run.executed" ||
		events[0].AggregateID != workflow || events[0].ID == "" {
		t.Fatalf("callbacks=%d events=%+v err=%v", callbacks, events, err)
	}
	var total, matching int
	err = f.db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(CASE WHEN id=? THEN 1 END) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='workflow_run.executed'", events[0].ID, before.WorkspaceID, workflow).Scan(&total, &matching)
	if err != nil || total != 1 || matching != 1 {
		t.Fatalf("events=%d matching=%d err=%v", total, matching, err)
	}
	err = f.db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(CASE WHEN id=? AND owner_id=? THEN 1 END) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=?", noticeID, creator, ws, workflow).Scan(&total, &matching)
	if err != nil || total != 1 || matching != 1 {
		t.Fatalf("notifications=%d matching=%d err=%v", total, matching, err)
	}
	fresh := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws)
	if len(fresh.WorkflowRuns) != 1 || fresh.WorkflowRuns[0].ID != runID || fresh.WorkflowRuns[0].WorkflowID != workflow ||
		fresh.WorkflowRuns[0].Status != "succeeded" || fresh.WorkflowRuns[0].Attempt != 1 {
		t.Fatalf("stored runs=%+v", fresh.WorkflowRuns)
	}
	if !slices.ContainsFunc(fresh.WorkflowDefinitions, func(d domain.WorkflowDefinition) bool {
		return d.ID == workflow && d.LastRunStatus == "succeeded" && d.NextRunAt != nil && d.NextRunAt.Equal(next)
	}) || documentPointStoredProject(t, f, summaryProjectID).Summary != summary {
		t.Fatal("lost schedule advancement or peer summary")
	}
	state, err := view.WorkspacePeerState(ctx, ws)
	if err != nil || state.Current && !reflect.DeepEqual(scaleColdTeamNative(t, view, ws), fresh) {
		t.Fatalf("installed state diverged from SQL state=%+v err=%v", state, err)
	}
	if locks != 0 || lockedCallbacks != 0 || scans != 0 || full != 0 || fallback != 0 ||
		trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || trace.LockedReload != 0 {
		t.Fatalf("committed reminder locks=%d lockedCallbacks=%d scans=%d full=%d fallback=%d trace=%+v", locks, lockedCallbacks, scans, full, fallback, trace)
	}
}
