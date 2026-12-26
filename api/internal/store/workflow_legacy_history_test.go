package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

// Neither the number of rows nor the version of a known tail can prove
// that the callback's predecessor is still the latest matching attempt.
func TestWorkflowLegacyHistoryReplay(t *testing.T) {
	for _, change := range []string{"rollover", "same-id", "summary"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			f, _, ws := coldIncrementalFixture(t)
			const id = "ci-flow-0"
			before := domain.WorkflowRun{ID: "workflow_previous", WorkflowID: id, Attempt: 1, Trigger: "manual", Status: "succeeded"}
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "scale_p21.workflow_replay", "", nil, func(data *domain.Bootstrap) error {
				data.WorkflowRuns = nil
				if change == "rollover" {
					for i := range 499 {
						data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{
							ID: fmt.Sprintf("workflow_old_%03d", i), WorkflowID: "ci-flow-1", Attempt: i + 1, Status: "succeeded",
						})
					}
				}
				data.WorkflowRuns = append(data.WorkflowRuns, before)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			scaleCompleteWorkspaceCatalog(t, f, ws)
			view := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			execute := func(v *SQLiteStore, runID string) []int {
				t.Helper()
				var attempts []int
				var events []domain.RealtimeEvent
				v.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
				err := v.MutateWorkflowRun(scaleResourceOutputContext(t), ws, id, "", "", map[string]string{"trigger": "manual"}, func(data *domain.Bootstrap) error {
					if len(data.WorkflowRuns) == 0 || data.WorkflowRuns[len(data.WorkflowRuns)-1].WorkflowID != id {
						return errors.New("missing predecessor")
					}
					attempt := data.WorkflowRuns[len(data.WorkflowRuns)-1].Attempt + 1
					attempts = append(attempts, attempt)
					data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{
						ID: runID, WorkflowID: id, Attempt: attempt, Status: "succeeded", Trigger: "manual",
					})
					if n := len(data.WorkflowRuns); n > 500 {
						data.WorkflowRuns = data.WorkflowRuns[n-500:]
					}
					return nil
				})
				if err != nil || len(events) != 1 || events[0].Type != "workflow_run.executed" || events[0].AggregateID != id || events[0].ID == "" {
					t.Fatalf("attempts=%v events=%+v err=%v", attempts, events, err)
				}
				return attempts
			}
			// A predecessor committed before the attempt must be visible on the first callback.
			want, count, events := []int{3}, 2, 1
			switch change {
			case "rollover":
				if got := execute(peer, "workflow_peer"); !slices.Equal(got, []int{2}) {
					t.Fatal(got)
				}
				count, events = 500, 2
			case "same-id":
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				before.Attempt = 2
				journalScalePut(t, tx, ws, "workflowRuns", before.ID, before)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			case "summary":
				if err := editSummary(summaryEditContext(ctx, f.data.Viewer), peer, ws, "unrelated", nil); err != nil {
					t.Fatal(err)
				}
				want = []int{2}
			}
			if got := execute(view, "workflow_local"); !slices.Equal(got, want) {
				t.Fatalf("callback attempts %v want %v", got, want)
			}
			fresh := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws)
			runs := fresh.WorkflowRuns
			if len(runs) != count || runs[count-1].ID != "workflow_local" || runs[count-1].Attempt != want[len(want)-1] {
				t.Fatalf("wrong persisted history, count=%d", len(runs))
			}
			if change == "rollover" && (runs[0].ID != "workflow_old_002" || runs[497].ID != before.ID || runs[498].ID != "workflow_peer") {
				t.Fatal("lost a surviving predecessor or evicted the wrong run")
			}
			var n int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='workflow_run.executed'", f.data.Workspace.ID, id).Scan(&n); err != nil || n != events {
				t.Fatalf("persisted events=%d want=%d err=%v", n, events, err)
			}
		})
	}
}

func TestWorkflowLegacyHistoryMySQLSnapshot(t *testing.T) {
	ctx := t.Context()
	f, view, ws := coldIncrementalFixture(t)
	if view.dialect != "mysql" {
		t.Skip("only the MySQL full-image fallback needs a current read")
	}
	tx, err := view.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := readMetadataStamp(ctx, tx, ws); err != nil {
		t.Fatal(err)
	}
	peer, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Rollback()
	run := domain.WorkflowRun{ID: "workflow_peer", WorkflowID: "ci-flow-1", Attempt: 1, Status: "succeeded"}
	journalScalePut(t, peer, ws, "workflowRuns", run.ID, run)
	if err := peer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := view.lockMySQLFullWorkflowHistory(ctx, tx, ws); !errors.Is(err, errMutationCopyStale) {
		t.Fatalf("repeatable snapshot missed a committed append: %v", err)
	}
}
