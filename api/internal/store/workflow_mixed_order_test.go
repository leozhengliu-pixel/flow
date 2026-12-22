package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWorkflowMySQLMixedLockOrder(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL full-image history range")
	}
	for _, n := range []int{499, 500} {
		for _, large := range []bool{false, true} {
			t.Run(fmt.Sprintf("history=%d/large=%t", n, large), func(t *testing.T) {
				testWorkflowMySQLMixedLockOrder(t, n, large)
			})
		}
	}
}

func testWorkflowMySQLMixedLockOrder(t *testing.T, count int, large bool) {
	f, _, ws := coldIncrementalFixture(t)
	const id = "ci-flow-0"
	oldID := func(i int) string { return fmt.Sprintf("workflow_old_%03d", i) }
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "scale_p21.workflow_mixed", "", nil, func(data *domain.Bootstrap) error {
		data.WorkflowRuns = make([]domain.WorkflowRun, count)
		for i := range data.WorkflowRuns {
			data.WorkflowRuns[i] = domain.WorkflowRun{ID: oldID(i), WorkflowID: "ci-flow-1", Attempt: i + 1, Status: "succeeded"}
		}
		if large {
			for i := range data.WorkflowDefinitions {
				if data.WorkflowDefinitions[i].ID == id {
					data.WorkflowDefinitions[i].Name = strings.Repeat("x", largeRowNodeCost+1)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// An existing content record with this ID selects the real full writer
	// before the point callback, irrespective of the definition's size.
	seed, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Rollback()
	if err := writeWorkflowRunNotifications(t.Context(), seed, ws, []domain.Notification{{
		ID: id, RecipientID: f.data.Viewer.ID, Actor: f.data.Viewer, Type: "workflow",
		SourceType: "workflow", SourceID: id, Category: "loops", CreatedAt: now, UpdatedAt: now,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
	view := coldIncrementalReloadedView(t, f, ws)
	var events []domain.RealtimeEvent
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })

	ctx, cancel := context.WithTimeout(scaleResourceOutputContext(t), 30*time.Second)
	defer cancel()
	peer, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Rollback()
	peerLock := func(field, key string) error {
		var one int
		return peer.QueryRowContext(ctx, "SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=? FOR UPDATE NOWAIT", ws, field, key).Scan(&one)
	}
	var histories, definitions, calls int
	output := WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if !strings.Contains(query, "FOR UPDATE") {
			return
		}
		if strings.Contains(query, "FROM workspace_metadata_records h LEFT JOIN record_versions v") {
			histories++
			return
		}
		// The ordinary rebaser reads the already locked row again.
		// Observe only the first acquisition per history-locked attempt.
		if histories == definitions || !strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=?") ||
			!slices.Contains(args, any("workflowDefinitions")) {
			return
		}
		definitions++
		if definitions != 1 {
			return
		}
		if gotLarge := !strings.Contains(query, "CASE WHEN"); gotLarge != large {
			t.Fatalf("wrong definition lock path large=%t query=%s", gotLarge, query)
		}
		// The observer runs immediately before the SQL. The full writer
		// already owns H, and the other transaction can still acquire D.
		if err := peerLock("workflowDefinitions", id); err != nil {
			t.Fatalf("peer definition lock: %v", err)
		}
		if err := peerLock("workflowRuns", oldID(0)); DatabaseErrorCode(err) != "mysql_3572" {
			t.Fatalf("expected peer to conflict with full history range, got %v", err)
		}
		if !strings.Contains(query, "NOWAIT") {
			// Let the old implementation finish without spending a lock
			// timeout. It will persist the first callback's result.
			_ = peer.Rollback()
			t.Error("full writer waits for the peer definition while holding the history range")
		}
	})
	err = view.MutateWorkflowRun(output, ws, id, "", "", map[string]string{"trigger": "manual"}, func(data *domain.Bootstrap) error {
		calls++
		if calls == 2 {
			if err := peer.Rollback(); err != nil {
				return err
			}
		}
		// Inputs retain 499 predecessors plus any older matching run.
		// All seeded predecessors belong to the other definition.
		if len(data.WorkflowDefinitions) != 1 || data.WorkflowDefinitions[0].ID != id || len(data.WorkflowRuns) != 499 {
			return fmt.Errorf("wrong inputs definitions=%d history=%d", len(data.WorkflowDefinitions), len(data.WorkflowRuns))
		}
		at := now.Add(time.Duration(calls) * time.Second)
		d := &data.WorkflowDefinitions[0]
		d.LastRunAt, d.UpdatedAt, d.LastRunStatus = &at, at, "succeeded"
		data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{
			ID: fmt.Sprintf("workflow_mixed_%d", calls), WorkflowID: id, Attempt: 1, Trigger: "manual", Status: "succeeded",
		})
		data.WorkflowRuns = data.WorkflowRuns[len(data.WorkflowRuns)-500:]
		return nil
	})
	if err != nil || histories != 2 || definitions != 2 || calls != 2 || len(events) != 1 || events[0].Type != "workflow_run.executed" ||
		events[0].AggregateID != id || events[0].ID == "" {
		t.Fatalf("history locks=%d definition locks=%d callbacks=%d events=%d err=%v", histories, definitions, calls, len(events), err)
	}
	var total, matching int
	err = f.db.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(CASE WHEN id=? THEN 1 END) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='workflow_run.executed'",
		events[0].ID, f.data.Workspace.ID, id).Scan(&total, &matching)
	if err != nil || total != 1 || matching != 1 {
		t.Fatalf("persisted events=%d matching=%d err=%v", total, matching, err)
	}
	fresh := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws)
	if !slices.ContainsFunc(fresh.WorkflowDefinitions, func(d domain.WorkflowDefinition) bool {
		return d.ID == id && d.LastRunAt != nil && d.LastRunAt.Equal(now.Add(2*time.Second)) && d.LastRunStatus == "succeeded"
	}) {
		t.Fatal("retried definition was not persisted")
	}
	if len(fresh.WorkflowRuns) != 500 || fresh.WorkflowRuns[499].ID != "workflow_mixed_2" {
		t.Fatalf("expected 500 rows ending in the retry, got %d", len(fresh.WorkflowRuns))
	}
	for i, row := range fresh.WorkflowRuns[:499] {
		if row.ID != oldID(count-499+i) {
			t.Fatalf("history index %d got %s", i, row.ID)
		}
	}
}
