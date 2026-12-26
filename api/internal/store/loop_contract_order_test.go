package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Simulate a legacy writer that left a coverage gap after the first check
// without advancing the revision. Inject the marker in the test transaction
// so SQLite can exercise the same transition with its single writer.
func TestLoopContractCoverageAfterRowLocks(t *testing.T) {
	_, view, workspace := coldIncrementalFixture(t)
	ctx := WithColdWork(t.Context(), "loop-output-contract")
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	owner := &ResourceRead{store: view, source: source}
	defer owner.Close()
	tx, err := view.db.BeginTx(ctx, view.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, workspace); err != nil {
		t.Fatal(err)
	}
	if stamp, err := readMetadataStamp(ctx, tx, workspace); err != nil || stamp != source.Stamp() {
		t.Fatalf("expected unchanged revision, stamp=%v err=%v", stamp, err)
	}
	history, checked := false, false
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "field='loopVersions'") {
			history = true
		}
		if history && strings.Contains(query, "record_journal_coverage") {
			checked = true
		}
	})
	a := newSmallRecordAttempt(view, tx, owner, workspace, source.Stamp(), source)
	callbacks := 0
	err = view.writeLoopContractRows(ctx, tx, workspace, domain.Workspace{ID: source.Stamp().workspaceID}, "ci-loop-0", nil, func(*domain.Bootstrap) (string, error) {
		callbacks++
		return "", ErrNoMutation
	}, false, a, &loopContractWrite{})
	if !checked || callbacks != 0 || !errors.Is(err, ErrRecordJournalCoverage) || !errors.Is(err, errMutationCopyStale) || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("checked after history=%t callbacks=%d err=%v", checked, callbacks, err)
	}
}

// The other transaction owns the parent and needs the history. Hold the
// parent until the contract writer has rolled back its first attempt. At
// that point the publisher must be able to lock the history immediately.
func TestLoopContractParentContention(t *testing.T) {
	for _, mode := range []string{"no-coordinator", "coordinated", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, workspace := coldIncrementalFixture(t)
			if view.dialect == "sqlite" {
				t.Skip("requires independent row locks")
			}
			const id = "ci-loop-0"
			ctx, cancel := context.WithCancel(WithColdWork(t.Context(), "loop-output-contract"))
			defer cancel()
			view.SetWorkspaceCoordinator(nil)
			coordinated := false
			if mode != "no-coordinator" {
				view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
					coordinated = true
					defer func() { coordinated = false }()
					return apply()
				}))
			}
			holder, err := peer.db.BeginTx(t.Context(), peer.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback()
			historyOrder := "ORDER BY record_key FOR UPDATE"
			if view.dialect == "postgres" {
				historyOrder = `ORDER BY record_key COLLATE "C" FOR UPDATE`
			}
			var history, parents, waits, callbacks, emitted int
			view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { emitted++ })
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				switch {
				case strings.Contains(query, "field='loopVersions'") && strings.HasSuffix(query, historyOrder):
					history++
				case strings.HasSuffix(query, "field='loops' AND record_key=? FOR UPDATE NOWAIT"):
					parents++
					if history != parents {
						t.Fatalf("history=%d parents=%d, wrong lock order", history, parents)
					}
					if parents == 1 {
						// Inject only once the history is locked. On the old
						// parent-first path we never inject, and the counts fail.
						var present int
						if err := holder.QueryRowContext(t.Context(), `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='loops' AND record_key=? FOR UPDATE NOWAIT`, workspace, id).Scan(&present); err != nil {
							t.Fatal("holder could not acquire parent", err)
						}
					}
				case strings.HasPrefix(query, "SELECT 1 FROM workspace_metadata_records") && strings.HasSuffix(query, "field='loops' AND record_key=? FOR UPDATE"):
					waits++
					if coordinated || waits != 1 || parents != 1 || callbacks != 0 {
						t.Fatalf("coordinated=%v waits=%d parents=%d callbacks=%d", coordinated, waits, parents, callbacks)
					}
					if !view.writeMu.TryLock() {
						t.Fatal("parent wait holds writeMu")
					}
					view.writeMu.Unlock()
					var present int
					if err := holder.QueryRowContext(t.Context(), `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='loopVersions' AND record_key=? FOR UPDATE NOWAIT`, workspace, id+"-v1").Scan(&present); err != nil {
						t.Fatal("retry retained the history lock", err)
					}
					if mode == "cancel" {
						cancel()
					}
					if err := holder.Rollback(); err != nil {
						t.Fatal(err)
					}
				}
			})
			err = view.MutateWorkspace(ctx, workspace, "loop.output_contract", id, nil, func(data *domain.Bootstrap) error {
				callbacks++
				if !view.writeMu.TryLock() {
					t.Fatal("callback holds writeMu")
				}
				view.writeMu.Unlock()
				if len(data.Loops) != 1 || len(data.LoopVersions) != 1 {
					t.Fatal("wrong scope on retry")
				}
				data.Loops[0].OutputContract = &domain.LoopOutputContract{Source: "model"}
				data.LoopVersions[0].OutputContract = data.Loops[0].OutputContract
				return nil
			})
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) || history != 1 || parents != 1 || waits != 1 || callbacks != 0 || emitted != 0 {
					t.Fatalf("cancel err=%v history=%d parents=%d waits=%d callbacks=%d emitted=%d", err, history, parents, waits, callbacks, emitted)
				}
			} else if err != nil || history != 2 || parents != 2 || waits != 1 || callbacks != 1 || emitted != 1 {
				t.Fatalf("retry err=%v history=%d parents=%d waits=%d callbacks=%d emitted=%d", err, history, parents, waits, callbacks, emitted)
			}
			if len(view.metadataResidency.coldSlot) != 0 || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("contract attempt retained work")
			}
			coldIncrementalAssertExact(t, peer, view, workspace, "parent contention")
		})
	}
}
