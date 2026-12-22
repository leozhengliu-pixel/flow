package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Both replicas have 499 runs when B checks its source. A commits before B
// reads its SQL base. The writers have no common workspace coordinator, as
// when a new record writer races a writer still using the old protocol.
func TestWorkflowRecordTailAfterPeerAppend(t *testing.T) {
	ctx := t.Context()
	f := journalScaleDatabase(t)
	ws, creator := f.data.Workspace.URLKey, f.data.Viewer.ID
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	next := now.Add(time.Minute)
	const first = "workflow_tail_first"
	const second = "workflow_tail_second"
	seedID := func(i int) string { return fmt.Sprintf("workflow_run_seed_%03d", i) }
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "scale_p21.workflow_tail", "", nil, func(data *domain.Bootstrap) error {
		for _, id := range []string{first, second} {
			data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{
				ID: id, CreatorID: creator, Enabled: true, Name: id, Trigger: "schedule",
				Schedule: "* * * * *", MaxAttempts: 3, NextRunAt: &now,
				Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{}}},
			})
		}
		data.WorkflowRuns = make([]domain.WorkflowRun, 499)
		for i := range data.WorkflowRuns {
			data.WorkflowRuns[i] = domain.WorkflowRun{ID: seedID(i), WorkflowID: "workflow_prior", Trigger: "manual", Status: "succeeded", Attempt: i + 1}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
	f.db.boundedCatalog.Store(true)
	t.Cleanup(func() { f.db.boundedCatalog.Store(false) })
	a := coldIncrementalReloadedView(t, f, ws)
	b := coldIncrementalReloadedView(t, f, ws)
	version := func(kind, id string) string {
		t.Helper()
		v, deleted, err := f.RecordVersion(ctx, ws, RecordKey{Kind: kind, ID: id})
		if err != nil || deleted || v == "" {
			t.Fatalf("version %s/%s=%q deleted=%t err=%v", kind, id, v, deleted, err)
		}
		return v
	}
	checkpoint := func() string {
		t.Helper()
		var revision string
		if err := f.db.QueryRowContext(ctx, "SELECT revision FROM metadata_catalog_collections WHERE workspace_key=? AND field='workflowRuns' AND phase=2", ws).Scan(&revision); err != nil || revision == "" {
			t.Fatalf("history checkpoint=%q err=%v", revision, err)
		}
		return revision
	}
	checkCount := func(want int) {
		t.Helper()
		var count, positions int
		err := f.db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(DISTINCT collection_order) FROM workspace_metadata_records WHERE workspace_key=? AND field='workflowRuns'", ws).Scan(&count, &positions)
		if err != nil || count != want || positions != want {
			t.Fatalf("history rows=%d positions=%d want=%d err=%v", count, positions, want, err)
		}
	}
	execute := func(view *SQLiteStore, id string) {
		t.Helper()
		var events []domain.RealtimeEvent
		view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
		calls := 0
		err := view.MutateWorkflowRun(scaleResourceOutputContext(t), ws, id, "", "", map[string]string{"trigger": "schedule"}, func(data *domain.Bootstrap) error {
			calls++
			i := slices.IndexFunc(data.WorkflowDefinitions, func(d domain.WorkflowDefinition) bool { return d.ID == id })
			if i < 0 {
				return fmt.Errorf("missing reminder %s", id)
			}
			d := &data.WorkflowDefinitions[i]
			if !d.Enabled || d.NextRunAt == nil || d.NextRunAt.After(now) || d.CreatorID != creator ||
				!slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == creator }) ||
				data.FormerMembers == nil || data.FormerMembers()[creator] {
				return fmt.Errorf("reminder %s not due or recipient inactive", id)
			}
			data.Notifications = append(data.Notifications, domain.Notification{
				ID: "notification_" + id, RecipientID: creator, Type: "workflow", SourceType: "workflow", SourceID: id,
				Actor: data.Viewer, Category: "loops", GroupKey: "workflow:" + id, OccurrenceCount: 1,
				LatestActorIDs: []string{data.Viewer.ID}, CreatedAt: now, UpdatedAt: now,
			})
			data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{
				ID: "run_" + id, WorkflowID: id, Trigger: "schedule", Status: "succeeded", Attempt: 1,
				Output: map[string]string{}, ScheduledAt: now, StartedAt: now, CompletedAt: &now,
			})
			if len(data.WorkflowRuns) > 500 {
				data.WorkflowRuns = data.WorkflowRuns[len(data.WorkflowRuns)-500:]
			}
			d.LastRunAt, d.UpdatedAt, d.NextRunAt, d.LastRunStatus = &now, now, &next, "succeeded"
			return nil
		})
		if err != nil || calls == 0 || len(events) != 1 || events[0].ID == "" || events[0].Type != "workflow_run.executed" || events[0].AggregateID != id {
			t.Fatalf("%s callbacks=%d events=%+v err=%v", id, calls, events, err)
		}
		var total, matching int
		err = f.db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(CASE WHEN id=? THEN 1 END) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='workflow_run.executed'", events[0].ID, f.data.Workspace.ID, id).Scan(&total, &matching)
		if err != nil || total != 1 || matching != 1 {
			t.Fatalf("%s events=%d matching=%d err=%v", id, total, matching, err)
		}
		err = f.db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(CASE WHEN id=? AND owner_id=? THEN 1 END) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=?", "notification_"+id, creator, ws, id).Scan(&total, &matching)
		if err != nil || total != 1 || matching != 1 {
			t.Fatalf("%s notices=%d matching=%d err=%v", id, total, matching, err)
		}
	}

	checkCount(499)
	if err := b.checkResidentMutationCopy(ctx, ws); err != nil {
		t.Fatal(err)
	}
	base := checkpoint()
	tail, definition := version("workflowRuns", seedID(498)), version("workflowDefinitions", second)
	execute(a, first)
	checkCount(500)
	if checkpoint() == base || version("workflowRuns", seedID(498)) != tail || version("workflowDefinitions", second) != definition {
		t.Fatal("expected the history checkpoint alone to change among these three versions")
	}
	if state, err := b.WorkspacePeerState(ctx, ws); err != nil || state.Current {
		t.Fatalf("B must still hold the prior generation state=%+v err=%v", state, err)
	}
	execute(b, second)
	checkCount(500)
	fresh := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws)
	if len(fresh.WorkflowRuns) != 500 {
		t.Fatalf("reloaded %d runs", len(fresh.WorkflowRuns))
	}
	for i, run := range fresh.WorkflowRuns[:498] {
		if run.ID != seedID(i+1) {
			t.Fatalf("survivor %d is %s", i, run.ID)
		}
	}
	for i, id := range []string{first, second} {
		run := fresh.WorkflowRuns[498+i]
		if run.ID != "run_"+id || run.WorkflowID != id || run.Attempt != 1 || run.Status != "succeeded" ||
			!slices.ContainsFunc(fresh.WorkflowDefinitions, func(d domain.WorkflowDefinition) bool {
				return d.ID == id && d.LastRunStatus == "succeeded" && d.NextRunAt != nil && d.NextRunAt.Equal(next)
			}) {
			t.Fatalf("lost or reordered committed reminder %s at %d", id, 498+i)
		}
	}
}
