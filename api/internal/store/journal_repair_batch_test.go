package store

import (
	"fmt"
	"strings"
	"testing"
)

func TestJournalRepairRemainingAfterRestart(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, ws := t.Context(), f.data.Workspace
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range 129 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,'@core','root','workspace_states')`, fmt.Sprintf("batch-%03d", i), ws.URLKey); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Lose all in-process state between committed batches. A maintenance
	// open leaves the outstanding marks for the caller to resume.
	for batch, want := range []bool{true, false} {
		worker, err := openDatabase(ctx, config, openDatabaseMaintenance)
		if err != nil {
			t.Fatal(err)
		}
		var probes int
		observed := WithSQLStatementObserver(ctx, func(query string) {
			if strings.Contains(query, "FROM record_journal_dirty") && strings.Contains(query, "FROM record_journal_event_pending") && strings.Contains(query, "FROM domain_event_sequencing") {
				probes++
				if strings.Contains(query, "COUNT(") || strings.Count(query, "EXISTS") < 4 {
					t.Errorf("expected existence checks for remaining work: %s", query)
				}
			}
		})
		more, err := worker.RepairRecordJournal(observed, ws.ID)
		if closeErr := worker.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil || more != want || probes != 1 {
			t.Fatalf("batch %d: remaining %t, probes %d, err %v", batch, more, probes, err)
		}
		var left int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?`, ws.URLKey).Scan(&left); err != nil || left != 1-batch {
			t.Fatalf("batch %d: %d marks left: %v", batch, left, err)
		}
	}
}
