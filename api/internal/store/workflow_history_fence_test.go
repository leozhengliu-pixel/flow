package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"flow/api/internal/domain"
)

func TestWorkflowHistoryFence(t *testing.T) {
	ctx := t.Context()
	f, _, ws := coldIncrementalFixture(t)
	run := func(i int) domain.WorkflowRun {
		return domain.WorkflowRun{ID: fmt.Sprintf("workflow_run_history_%03d", i), WorkflowID: "ci-flow-0", Status: "succeeded", Attempt: i + 1}
	}
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "scale_p21.workflow_history", "", nil, func(data *domain.Bootstrap) error {
		data.WorkflowRuns = make([]domain.WorkflowRun, 499)
		for i := range data.WorkflowRuns {
			data.WorkflowRuns[i] = run(i)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
	view := coldIncrementalReloadedView(t, f, ws)
	base := copyStamp{workspaceID: f.data.Workspace.ID}
	begin := func(options *sql.TxOptions) *sqlTx {
		t.Helper()
		tx, err := view.db.BeginTx(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	owner := &ResourceRead{store: view}
	defer owner.Close()
	attempt := func(tx *sqlTx) *smallRecordAttempt {
		return newSmallRecordAttempt(view, tx, owner, ws, base, nil)
	}
	read := func(count int) *workflowHistoryFence {
		t.Helper()
		tx := begin(metadataReadOptions(view.dialect))
		defer tx.Rollback()
		h, err := attempt(tx).beginWorkflowHistoryFence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(h.rows) != count {
			t.Fatalf("snapshot has %d rows, want %d", len(h.rows), count)
		}
		return h
	}
	check := func(h *workflowHistoryFence, want error) {
		t.Helper()
		tx := begin(view.recordTxOptions())
		defer tx.Rollback()
		if err := h.lock(ctx, attempt(tx)); !errors.Is(err, want) {
			t.Fatalf("lock returned %v, want %v", err, want)
		}
	}
	commit := func(h *workflowHistoryFence, write func(*sqlTx)) {
		t.Helper()
		tx := begin(view.recordTxOptions())
		defer tx.Rollback()
		if err := h.lock(ctx, attempt(tx)); err != nil {
			t.Fatal(err)
		}
		write(tx)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(tx *sqlTx, i int, workflow string, order int64) {
		t.Helper()
		r := run(i)
		r.WorkflowID = workflow
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'workflowRuns',?,?,?)", ws, r.ID, order, raw); err != nil {
			t.Fatal(err)
		}
	}

	// Independent preparation snapshots. A project-only commit does not
	// invalidate either, but the first append invalidates the other's plan.
	budget := view.MetadataWorkUsedForTesting()
	first, second := read(499), read(499)
	peer := coldIncrementalReloadedView(t, f, ws)
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), peer, ws, "unrelated summary", nil); err != nil {
		t.Fatal(err)
	}
	check(second, nil)
	commit(first, func(tx *sqlTx) {
		if tx.dialect != "sqlite" {
			// An independent SQL writer cannot claim the same checkpoint
			// between successful validation and the business write.
			other := begin(view.recordTxOptions())
			defer other.Rollback()
			var one int
			err := other.QueryRowContext(ctx, "SELECT 1 FROM metadata_catalog_collections WHERE workspace_key=? AND field='workflowRuns' FOR UPDATE NOWAIT", ws).Scan(&one)
			if code := DatabaseErrorCode(err); code != "mysql_3572" && code != "postgres_55P03" {
				t.Fatalf("checkpoint not held through commit: %v", err)
			}
		}
		insert(tx, 499, "ci-flow-1", first.rows[498].order+1)
	})
	check(second, ErrConcurrentWrite)
	full := read(500)
	if full.rows[0].id != run(0).ID || full.rows[499].id != run(499).ID {
		t.Fatal("missing eviction candidate or peer append")
	}
	commit(full, func(tx *sqlTx) {
		if err := deleteMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"workflowRuns", full.rows[0].id}); err != nil {
			t.Fatal(err)
		}
		insert(tx, 500, "ci-flow-2", full.rows[499].order+1)
	})
	check(full, ErrConcurrentWrite)
	after := read(500)
	for i, row := range after.rows {
		if row.id != run(i+1).ID {
			t.Fatalf("wrong survivor at %d: %+v", i, row)
		}
	}

	// Same IDs, same count, same order. A changed occurrence still matters.
	commit(after, func(tx *sqlTx) {
		update := run(100)
		update.Attempt++
		journalScalePut(t, tx, ws, "workflowRuns", update.ID, update)
	})
	check(after, ErrConcurrentWrite)
	updated := read(500)
	if updated.rows[99].order != after.rows[99].order || updated.rows[99].version <= after.rows[99].version {
		t.Fatal("expected a version-only change")
	}
	commit(updated, func(tx *sqlTx) {
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET collection_order=? WHERE workspace_key=? AND field='workflowRuns' AND record_key=?", updated.rows[0].order-1, ws, updated.rows[99].id); err != nil {
			t.Fatal(err)
		}
	})
	check(updated, ErrConcurrentWrite)
	moved := read(500)
	if moved.rows[0].id != updated.rows[99].id {
		t.Fatal("missed reorder")
	}

	// Both missing journal coverage and an incomplete checkpoint must stop
	// a prepared write. Roll back the fixture change before the next case.
	for _, query := range []string{
		"INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')",
		"UPDATE metadata_catalog_collections SET phase=0 WHERE workspace_key=? AND field='workflowRuns'",
		"DELETE FROM record_versions WHERE workspace_key=? AND field='workflowRuns' AND record_key='workflow_run_history_100'",
	} {
		func() {
			tx := begin(view.recordTxOptions())
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, query, ws); err != nil {
				t.Fatal(err)
			}
			if _, err := attempt(tx).beginWorkflowHistoryFence(ctx); !errors.Is(err, ErrRecordJournalCoverage) {
				t.Fatalf("read accepted incomplete coverage: %v", err)
			}
			if err := moved.lock(ctx, attempt(tx)); !errors.Is(err, ErrRecordJournalCoverage) {
				t.Fatalf("commit accepted incomplete coverage: %v", err)
			}
		}()
	}
	// Keep the completed checkpoint and split layout while emptying history.
	commit(moved, func(tx *sqlTx) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='workflowRuns'", ws); err != nil {
			t.Fatal(err)
		}
	})
	empty := read(0)
	commit(empty, func(tx *sqlTx) { insert(tx, 501, "ci-flow-3", 0) })
	check(empty, ErrConcurrentWrite)
	if read(1).rows[0].id != run(501).ID {
		t.Fatal("first append lost")
	}
	owner.Close()
	if used := view.MetadataWorkUsedForTesting(); used != budget {
		t.Fatalf("retained history work before=%d after=%d", budget, used)
	}
}
