package store

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Let a real second replica finish after the first has selected its input
// and before it opens its write transaction. No timing or lock polling.
func TestWorkflowScheduledNotifyReplay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		same  bool
		count int
	}{
		{"same-definition", true, 0},
		{"different-definitions", false, 499},
		{"evicted-attempt", false, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, _, ws := coldIncrementalFixture(t)
			const first, second = "workflow_notify_first", "workflow_notify_second"
			now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
			next := now.Add(time.Minute)
			creator := f.data.Viewer.ID
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "scale_p21.notify_replay", "", nil, func(data *domain.Bootstrap) error {
				for _, id := range []string{first, second} {
					data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{
						ID: id, CreatorID: creator, Enabled: true, Name: id, Trigger: "schedule",
						Schedule: "* * * * *", MaxAttempts: 3, NextRunAt: &now,
						Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{}}},
					})
				}
				data.WorkflowRuns = make([]domain.WorkflowRun, tc.count)
				for i := range data.WorkflowRuns {
					data.WorkflowRuns[i] = domain.WorkflowRun{ID: fmt.Sprintf("workflow_run_prior_%03d", i), WorkflowID: "workflow_prior", Trigger: "manual", Status: "succeeded", Attempt: i + 1}
				}
				if tc.count != 0 {
					data.WorkflowRuns[0].WorkflowID = first
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			a, b := coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws)
			var notices, events []string
			f.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "notification.created" {
					notices = append(notices, e.AggregateID)
				}
			})
			defer f.SetRealtimeSink(nil)
			sink := func(_ string, e domain.RealtimeEvent) {
				if e.Type == "workflow_run.executed" {
					events = append(events, e.AggregateID)
				}
			}
			a.SetRealtimeSink(sink)
			b.SetRealtimeSink(sink)
			notDue := errors.New("no longer due")
			apply := func(data *domain.Bootstrap, suffix string) error {
				if len(data.Issues) != 0 || data.IssueReaders != nil {
					t.Fatal("scheduled notification received issue inputs")
				}
				d := &data.WorkflowDefinitions[0]
				if d.NextRunAt == nil || d.NextRunAt.After(now) {
					return notDue
				}
				attempt := 1
				if len(data.WorkflowRuns) > 0 {
					attempt = data.WorkflowRuns[len(data.WorkflowRuns)-1].Attempt + 1
				}
				data.Notifications = []domain.Notification{{
					ID: "notification_workflow_" + suffix, RecipientID: creator, Type: "workflow", SourceType: "workflow", SourceID: d.ID,
					Actor: data.Viewer, Category: "loops", GroupKey: "workflow:" + d.ID, OccurrenceCount: 1,
					LatestActorIDs: []string{creator}, CreatedAt: now, UpdatedAt: now,
				}}
				data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{
					ID: "workflow_run_" + suffix, WorkflowID: d.ID, Trigger: "schedule", Status: "succeeded", Attempt: attempt,
					Output: map[string]string{}, ScheduledAt: now, StartedAt: now, CompletedAt: &now,
				})
				d.LastRunAt, d.UpdatedAt, d.NextRunAt = &now, now, &next
				d.LastRunStatus, d.ConsecutiveErr = "succeeded", 0
				return nil
			}
			peerID := second
			if tc.same {
				peerID = first
			}
			item := func(id string) WorkflowScheduleItem { return WorkflowScheduleItem{WorkflowID: id, Trigger: "schedule"} }
			calls := 0
			var selected string
			var principal []byte
			account := func() (string, []byte) {
				t.Helper()
				var key string
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT last_workspace_key,viewer FROM account_state WHERE id=1").Scan(&key, &raw); err != nil {
					t.Fatal(err)
				}
				return key, raw
			}
			handled, err := a.TryScheduledNotify(scaleResourceOutputContext(t), ws, item(first), func(data *domain.Bootstrap) error {
				calls++
				if calls == 1 {
					handled, err := b.TryScheduledNotify(scaleResourceOutputContext(t), ws, item(peerID), func(other *domain.Bootstrap) error {
						return apply(other, "peer")
					})
					if !handled || err != nil {
						t.Fatalf("peer handled=%t err=%v", handled, err)
					}
					coldIncrementalAssertExact(t, f, b, ws, "winner")
					if tc.count == 499 {
						// The peer makes the attempt stale. A user then switches
						// workspace while that attempt is still in the callback.
						other := selectedExtraWorkspace(t, f, ws+"-selected").Workspace.URLKey
						if err := a.RefreshInstalledMetadataViewForTesting(ctx, f.SQLiteStore, other); err != nil {
							return err
						}
						a.setLastWorkspaceKey(other)
						selected, principal = account()
						if selected != other {
							t.Fatal("expected user selection before replay")
						}
					}
					return apply(data, "discard")
				}
				return apply(data, "replay")
			})
			var wantErr error
			wantEvents := []string{peerID}
			wantNotices := []string{"notification_workflow_peer"}
			if tc.same {
				wantErr = notDue
			} else {
				wantEvents = append(wantEvents, first)
				wantNotices = append(wantNotices, "notification_workflow_replay")
			}
			if !handled || !errors.Is(err, wantErr) || calls != 2 || !slices.Equal(events, wantEvents) || !slices.Equal(notices, wantNotices) {
				t.Fatalf("handled=%t calls=%d err=%v events=%v notices=%v", handled, calls, err, events, notices)
			}
			if selected != "" {
				a.mu.RLock()
				local := a.lastWorkspaceKey
				a.mu.RUnlock()
				key, raw := account()
				if key != selected || local != selected || !bytes.Equal(raw, principal) {
					t.Fatal("replay overwrote an intervening account selection")
				}
				for _, view := range []*SQLiteStore{a, b} {
					handled, err := view.TryScheduledNotify(scaleResourceOutputContext(t), ws, item(first), func(*domain.Bootstrap) error {
						t.Fatal("initial selection mismatch reached business callback")
						return nil
					})
					if handled || err != nil {
						t.Fatalf("initial selection mismatch handled=%t err=%v", handled, err)
					}
				}
			}
			var eventCount, noticeCount int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='workflow_run.executed' AND aggregate_id IN (?,?)`, f.data.Workspace.ID, first, second).Scan(&eventCount); err != nil {
				t.Fatal(err)
			}
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id IN (?,?)`, ws, first, second).Scan(&noticeCount); err != nil {
				t.Fatal(err)
			}
			if eventCount != len(wantEvents) || noticeCount != len(wantNotices) {
				t.Fatalf("durable events=%d notices=%d", eventCount, noticeCount)
			}
			fresh := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws)
			rows := fresh.WorkflowRuns
			if len(rows) != min(tc.count+len(wantEvents), 500) || rows[len(rows)-len(wantEvents)].ID != "workflow_run_peer" {
				t.Fatalf("unexpected tail of %d rows", len(rows))
			}
			if !tc.same {
				wantAttempt := 2
				if tc.count == 500 {
					wantAttempt = 1
				}
				if last := rows[len(rows)-1]; last.ID != "workflow_run_replay" || last.Attempt != wantAttempt {
					t.Fatalf("lost tail retry or stale predecessor %+v", last)
				}
				if rows[0].ID != fmt.Sprintf("workflow_run_prior_%03d", tc.count+2-500) {
					t.Fatalf("unexpected oldest survivor %s", rows[0].ID)
				}
			}
		})
	}
}

// Do not hand a job back after its callback saw an authorized recipient.
// In particular, no notification may survive a revocation in that gap.
func TestWorkflowScheduledNotifyRevoked(t *testing.T) {
	ctx := t.Context()
	f, _, ws := coldIncrementalFixture(t)
	const id = "workflow_notify_revoked"
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	next := now.Add(time.Minute)
	creator := f.data.Viewer.ID
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "scale_p21.notify_revocation", "", nil, func(data *domain.Bootstrap) error {
		data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{
			ID: id, CreatorID: creator, Enabled: true, Name: id, Trigger: "schedule", Schedule: "* * * * *", MaxAttempts: 3, NextRunAt: &now,
			Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{}}},
		})
		data.WorkflowRuns = []domain.WorkflowRun{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	item := WorkflowScheduleItem{Trigger: "schedule", WorkflowID: id}
	unexpected := func(*domain.Bootstrap) error { t.Fatal("unsupported execution invoked callback"); return nil }
	assertDeclined := func(handled bool, err error) {
		t.Helper()
		if handled || err != nil {
			t.Fatalf("expected compatibility execution, handled=%t err=%v", handled, err)
		}
	}
	assertDeclined(view.TryScheduledNotify(ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer), ws, item, unexpected))
	assertDeclined(view.TryScheduledNotify(ctx, ws, item, unexpected))
	view.mu.Lock()
	prior := view.viewer
	view.viewer.Name += " changed locally"
	view.mu.Unlock()
	assertDeclined(view.TryScheduledNotify(scaleResourceOutputContext(t), ws, item, unexpected))
	view.mu.Lock()
	view.viewer = prior
	view.mu.Unlock()
	signals, calls := 0, 0
	sink := func(_ string, e domain.RealtimeEvent) {
		if e.Type == "workflow_run.executed" || e.Type == "notification.created" {
			signals++
		}
	}
	f.SetRealtimeSink(sink)
	defer f.SetRealtimeSink(nil)
	view.SetRealtimeSink(sink)
	handled, err := view.TryScheduledNotify(scaleResourceOutputContext(t), ws, item, func(data *domain.Bootstrap) error {
		calls++
		d := &data.WorkflowDefinitions[0]
		data.Notifications = []domain.Notification{{
			ID: "notification_workflow_revoked", RecipientID: creator, Type: "workflow", SourceType: "workflow", SourceID: d.ID,
			Actor: data.Viewer, Category: "loops", GroupKey: "workflow:" + d.ID, OccurrenceCount: 1,
			LatestActorIDs: []string{creator}, CreatedAt: now, UpdatedAt: now,
		}}
		data.WorkflowRuns = []domain.WorkflowRun{{
			ID: "workflow_run_revoked", WorkflowID: d.ID, Trigger: "schedule", Status: "succeeded", Attempt: 1,
			Output: map[string]string{}, ScheduledAt: now, StartedAt: now, CompletedAt: &now,
		}}
		d.LastRunAt, d.UpdatedAt, d.NextRunAt = &now, now, &next
		d.LastRunStatus, d.ConsecutiveErr = "succeeded", 0
		_, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, creator)
		return err
	})
	if !handled || !errors.Is(err, ErrBoundedMetadataCoverage) || calls != 1 || signals != 0 {
		t.Fatalf("handled=%t err=%v calls=%d signals=%d", handled, err, calls, signals)
	}
	assertDeclined(view.TryScheduledNotify(scaleResourceOutputContext(t), ws, item, unexpected))
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='workflow_run.executed' AND aggregate_id=?)
		+ (SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=?)
		+ (SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='workflowRuns')`, f.data.Workspace.ID, id, ws, id, ws).Scan(&count); err != nil || count != 0 {
		t.Fatalf("revoked recipient rows=%d err=%v", count, err)
	}
}

func TestWorkflowScheduledNotifyOutputLifetime(t *testing.T) {
	_, view, _ := coldIncrementalFixture(t)
	ctx := t.Context()
	baseline := view.MetadataWorkUsedForTesting()
	in := workflowNotifyInputs{definition: domain.WorkflowDefinition{ID: "workflow_lifetime", Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{"recipientId": "user1"}}}}}
	r := &workflowNotifyRecipient{definition: in.definition.ID, id: "user1", viewer: domain.User{ID: "viewer"}}
	var owners []func()
	output := WithMetadataOutputOwner(ctx, func(close func()) bool { owners = append(owners, close); return true })
	// Allow only the initial callback reservation. No callback has seen
	// these objects, so this failure must not occupy room for the retry.
	budget := view.metadataResidency.work
	budget.mu.Lock()
	room := budget.readRoom()
	budget.mu.Unlock()
	_, release, err := view.tryAdmitAdditionalMetadataWork(ctx, room-(80<<10))
	if err != nil {
		t.Fatal(err)
	}
	_, err = in.notifyCallbackInput(output, &ResourceRead{store: view}, r)
	release()
	if !errors.Is(err, ErrMetadataWorkBudget) || len(owners) != 0 || view.MetadataWorkUsedForTesting() != baseline {
		t.Fatalf("admission err=%v owners=%d retained=%d", err, len(owners), view.MetadataWorkUsedForTesting()-baseline)
	}
	reject := WithMetadataOutputOwner(ctx, func(func()) bool { return false })
	if _, err := in.notifyCallbackInput(reject, &ResourceRead{store: view}, r); !errors.Is(err, ErrBoundedMetadataCoverage) || view.MetadataWorkUsedForTesting() != baseline {
		t.Fatalf("rejected output err=%v retained=%d", err, view.MetadataWorkUsedForTesting()-baseline)
	}
	a, err := in.notifyCallbackInput(output, &ResourceRead{store: view}, r)
	if err != nil {
		t.Fatal(err)
	}
	retained := view.MetadataWorkUsedForTesting()
	a.WorkflowDefinitions[0].Actions[0].Config["recipientId"] = "retained"
	b, err := in.notifyCallbackInput(output, &ResourceRead{store: view}, r)
	if err != nil {
		t.Fatal(err)
	}
	if len(owners) != 2 || retained <= baseline || view.MetadataWorkUsedForTesting() <= retained || b.WorkflowDefinitions[0].Actions[0].Config["recipientId"] != "user1" {
		t.Fatal("attempts aliased or lost their output charge")
	}
	owners[1]()
	if view.MetadataWorkUsedForTesting() != retained || a.WorkflowDefinitions[0].Actions[0].Config["recipientId"] != "retained" {
		t.Fatal("second output closed the first")
	}
	owners[0]()
	if view.MetadataWorkUsedForTesting() != baseline {
		t.Fatal("output work leaked")
	}
}
