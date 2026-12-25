package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

// A writer outside the transaction wrapper can leave journal markers
// either before preflight or while waiting for workspace coordination.
func TestLoopContractRepairsJournalBeforeCallback(t *testing.T) {
	for _, mode := range []string{"no-coordinator", "after-preflight"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			repo := f.SQLiteStore
			ctx := WithColdWork(t.Context(), "loop-output-contract")
			workspace := f.data.Workspace.URLKey
			loop := domain.Loop{ID: "loop_journal", Instructions: "before"}
			if err := repo.MutateWorkspace(ctx, workspace, "loop.created", loop.ID, nil, func(data *domain.Bootstrap) error {
				data.Loops = append(data.Loops, loop)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			peerEdit := func() {
				t.Helper()
				loop.Instructions = "after"
				raw, err := json.Marshal(loop)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.db.DB.ExecContext(ctx, rewriteSQL("UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='loops' AND record_key=?", f.dialect), raw, workspace, loop.ID); err != nil {
					t.Fatal(err)
				}
				if repo.RecordJournalCapture() == RecordJournalCaptureApplication {
					if count, err := repo.ScheduleRecordJournalResync(ctx, workspace); err != nil || count != 1 {
						t.Fatalf("schedule resync: %d %v", count, err)
					}
				}
				if err := checkRecordJournalCoverage(ctx, repo.db, workspace); !errors.Is(err, ErrRecordJournalCoverage) {
					t.Fatalf("expected uncovered edit, got %v", err)
				}
			}
			var locks, callbacks int
			if mode == "no-coordinator" {
				peerEdit()
			} else {
				repo.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
					locks++
					if locks == 1 {
						peerEdit()
					}
					return apply()
				}))
			}
			err := repo.MutateWorkspace(ctx, workspace, "loop.output_contract", loop.ID, nil, func(data *domain.Bootstrap) error {
				callbacks++
				if len(data.Loops) != 1 || data.Loops[0].Instructions != "after" {
					t.Fatal("stale loop reached callback")
				}
				data.Loops[0].OutputContract = &domain.LoopOutputContract{Source: "model"}
				return nil
			})
			if err != nil || callbacks != 1 || mode == "after-preflight" && locks != 2 {
				t.Fatalf("err=%v callbacks=%d locks=%d", err, callbacks, locks)
			}
			if err := checkRecordJournalCoverage(ctx, repo.db, workspace); err != nil {
				t.Fatal(err)
			}
			if err := repo.checkResidentMutationCopy(ctx, workspace); err != nil {
				t.Fatal(err)
			}
			var events int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='loop.output_contract' AND aggregate_id=?`, f.data.Workspace.ID, loop.ID).Scan(&events); err != nil || events != 1 {
				t.Fatalf("events=%d err=%v", events, err)
			}
		})
	}
}
