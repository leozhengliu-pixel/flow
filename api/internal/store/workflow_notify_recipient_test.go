package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWorkflowScheduledNotifyRecipient(t *testing.T) {
	ctx := t.Context()
	f, _, ws := coldIncrementalFixture(t)
	const workflow = "workflow_notify_recipient"
	const noticeID = "notification_workflow_recipient"
	user := f.data.Viewer
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "scale_p21.workflow_recipient", "", nil, func(data *domain.Bootstrap) error {
		data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{
			ID: workflow, Name: "Reminder", CreatorID: user.ID, Enabled: true, Trigger: "schedule", Schedule: "* * * * *", MaxAttempts: 3, NextRunAt: &now,
			Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{}}},
		})
		data.WorkflowRuns = []domain.WorkflowRun{{ID: "workflow_run_recipient_seed", WorkflowID: workflow, Status: "succeeded", Attempt: 1}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
	view := coldIncrementalReloadedView(t, f, ws)
	base := copyStamp{workspaceID: f.data.Workspace.ID}
	work := view.MetadataWorkUsedForTesting()
	owner := &ResourceRead{store: view}
	defer owner.Close()
	begin := func(opts *sql.TxOptions) *smallRecordAttempt {
		t.Helper()
		tx, err := view.db.BeginTx(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		return newSmallRecordAttempt(view, tx, owner, ws, base, nil)
	}
	read := func(want error) *workflowNotifyRecipient {
		t.Helper()
		a := begin(metadataReadOptions(view.dialect))
		defer a.tx.Rollback()
		in, err := a.readScheduledNotifyInputs(ctx, WorkflowScheduleItem{WorkflowID: workflow, Trigger: "schedule"})
		if err != nil {
			t.Fatal(err)
		}
		r, err := in.readRecipient(ctx, a)
		if !errors.Is(err, want) || (r != nil) != (want == nil) {
			t.Fatalf("recipient=%t err=%v want=%v", r != nil, err, want)
		}
		if want == nil {
			if r.id != user.ID || r.viewer.ID != user.ID {
				t.Fatal("wrong default viewer or creator")
			}
			if _, err := in.readRecipient(ContextWithActor(ctx, user), a); !errors.Is(err, ErrBoundedMetadataCoverage) {
				t.Fatalf("request actor admitted: %v", err)
			}
			in.definition.Actions[0].Config = map[string]string{"recipientId": "missing"}
			if _, err := in.readRecipient(ctx, a); !errors.Is(err, ErrBoundedMetadataCoverage) {
				t.Fatalf("missing explicit recipient fell back to creator: %v", err)
			}
		}
		return r
	}
	r := read(nil)
	notice := domain.Notification{
		ID: noticeID, RecipientID: user.ID, Type: "workflow", SourceType: "workflow", SourceID: workflow,
		Actor: r.viewer, Category: "loops", GroupKey: "workflow:" + workflow, OccurrenceCount: 1,
		LatestActorIDs: []string{r.viewer.ID}, CreatedAt: now, UpdatedAt: now,
	}
	var events []domain.RealtimeEvent
	f.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "notification.created" {
			events = append(events, event)
		}
	})
	defer f.SetRealtimeSink(nil)
	stage := func(ctx context.Context, r *workflowNotifyRecipient, n domain.Notification, want error, commit bool) {
		t.Helper()
		a := begin(view.recordTxOptions())
		defer a.tx.Rollback()
		before := len(events)
		_, err := r.stage(ctx, a, []domain.Notification{n}, nil)
		if !errors.Is(err, want) {
			t.Fatalf("stage: %v want %v", err, want)
		}
		if len(events) != before {
			t.Fatal("signal escaped before commit")
		}
		if want != nil {
			if len(a.tx.signals) != 0 {
				t.Fatal("failed stage left a signal")
			}
			return
		}
		if len(a.tx.signals) != 1 || a.tx.signals[0] != (notificationSignal{workspace: ws, id: n.ID, recipient: r.id}) {
			t.Fatalf("wrong pending signals %+v", a.tx.signals)
		}
		if commit {
			if err := a.tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	}
	count := func(want int) {
		t.Helper()
		var total int
		err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", ws, workflow, noticeID).Scan(&total)
		if err != nil || total != want || len(events) != want {
			t.Fatalf("rows=%d events=%d want=%d err=%v", total, len(events), want, err)
		}
	}
	wrong := notice
	wrong.RecipientID = "other"
	stage(ctx, r, wrong, ErrBoundedMetadataCoverage, false)
	wrong = notice
	wrong.Actor.ID = "other"
	stage(ctx, r, wrong, ErrBoundedMetadataCoverage, false)
	wrongWorkspace := *r
	wrongWorkspace.workspaceID = "elsewhere"
	stage(ctx, &wrongWorkspace, notice, ErrResourceAccessChanged, false)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	stage(cancelled, r, notice, context.Canceled, false)
	stage(ctx, r, notice, nil, false)
	count(0)
	membership := func(status string) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status=? WHERE workspace_id=? AND user_id=?", status, base.workspaceID, user.ID); err != nil {
			t.Fatal(err)
		}
	}
	membership("suspended")
	stage(ctx, r, notice, ErrConcurrentWrite, false)
	read(ErrBoundedMetadataCoverage)
	membership("active")
	stage(ctx, r, notice, ErrConcurrentWrite, false)
	count(0)
	r = read(nil)
	peer := coldIncrementalReloadedView(t, f, ws)
	if err := editSummary(summaryEditContext(ctx, user), peer, ws, "project only", nil); err != nil {
		t.Fatal(err)
	}
	stage(ctx, r, notice, nil, true)
	count(1)
	key, _ := json.Marshal([]string{workflow, noticeID})
	version, deleted, err := f.RecordVersion(ctx, ws, RecordKey{"notifications", string(key)})
	if err != nil || deleted || version == "" {
		t.Fatalf("missing notification capture version=%s deleted=%v err=%v", version, deleted, err)
	}
	collision := notice
	collision.UpdatedAt = now.Add(time.Hour)
	collision.CreatedAt = collision.UpdatedAt
	stage(ctx, r, collision, ErrConcurrentWrite, false)
	count(1)
	var raw []byte
	var status, ownerID string
	if err := f.db.QueryRowContext(ctx, "SELECT data,status,owner_id FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", ws, workflow, noticeID).Scan(&raw, &status, &ownerID); err != nil {
		t.Fatal(err)
	}
	var stored domain.Notification
	if err := json.Unmarshal(raw, &stored); err != nil || status != "unread" || ownerID != user.ID || !resourceWireEqual(stored, notice) || events[0].AggregateID != noticeID {
		t.Fatalf("stored notice or signal differs, status=%s owner=%s err=%v", status, ownerID, err)
	}
	owner.Close()
	if actual := view.MetadataWorkUsedForTesting(); actual != work {
		t.Fatalf("work before %d after %d", work, actual)
	}
}
