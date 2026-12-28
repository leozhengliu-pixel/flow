package store

import (
	"fmt"
	"slices"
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

func TestJournalRepairSelectionDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i, id := range []string{"item", "Item", "item "} {
		journalScalePut(t, tx, ws, "projects", id, map[string]any{"id": id, "name": strings.Repeat("x", 17<<i)})
	}
	journalScalePut(t, tx, ws, "teams", "item", map[string]any{"id": "item", "name": strings.Repeat("y", 33<<10)})
	const metadata = "workspace_metadata_records"
	for _, mark := range [][4]string{
		{"a", "projects", "item", metadata}, {"a", "projects", "Item", metadata},
		{"a", "projects", "item ", metadata}, {"a", "projects", "missing", metadata},
		{"b", "projects", "item", metadata}, {"b", "Projects", "item", metadata},
		{"b", "projects ", "item", metadata}, {"b", "teams", "item", metadata},
		{"c", "teams", "item", "issue_records"}, {"c", "projects", "item", metadata},
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,?,?,?)`, mark[0], ws, mark[1], mark[2], mark[3]); err != nil {
			t.Fatal(err)
		}
	}
	// The workspace is binary in the dirty table. A native metadata
	// comparison can also find the canonical workspace by an alias.
	for _, alias := range []string{strings.ToUpper(ws), ws + " "} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('alias',?,'projects','item',?),('alias',?,'teams','item',?)`, alias, metadata, alias, metadata); err != nil {
			t.Fatal(err)
		}
		tx.maxTransactionBytes = tx.writtenBytes + 2*4096
		keys, err := tx.journalRepairKeys(ctx, alias)
		if err != nil || len(keys) != 2 {
			t.Fatalf("expected two missing rows for workspace alias, got %v: %v", keys, err)
		}
	}
	// Compare every exact prefix boundary and one byte below it with
	// the original join in the same transaction, excluding its own marks.
	rows, err := tx.QueryContext(ctx, `SELECT d.tx_id,d.field,d.record_key,COALESCE(LENGTH(m.data),0) FROM record_journal_dirty d LEFT JOIN workspace_metadata_records m ON d.source='workspace_metadata_records' AND m.workspace_key=d.workspace_key AND m.field=d.field AND m.record_key=d.record_key WHERE d.workspace_key=? AND d.tx_id<>? ORDER BY d.tx_id,d.field,d.record_key LIMIT 128`, ws, tx.journalToken)
	if err != nil {
		t.Fatal(err)
	}
	var want [][3]string
	var costs []int64
	var total int64
	for rows.Next() {
		var key [3]string
		var size int64
		if err := rows.Scan(&key[0], &key[1], &key[2], &size); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		want = append(want, key)
		total += recordJournalRepairKeyCost(size)
		costs = append(costs, total)
	}
	if err := rows.Err(); err != nil || len(want) != 10 {
		t.Fatalf("reference page %v: %v", want, err)
	}
	for i, cost := range costs {
		for _, short := range []int{0, 1} {
			tx.maxTransactionBytes = tx.writtenBytes + 2*(int(cost)-short)
			var lookups int
			observed := WithSQLStatementObserver(ctx, func(q string) {
				if f.dialect == "mysql" && strings.Contains(q, "workspace_metadata_records") && strings.Contains(q, "LENGTH(") {
					if !strings.Contains(q, "workspace_key=? AND field=? AND record_key IN (") || strings.Contains(q, "JOIN") {
						t.Fatalf("expected native key lookup: %s", q)
					}
					lookups++
				}
			})
			keys, err := tx.journalRepairKeys(observed, ws)
			if err != nil {
				t.Fatal(err)
			}
			if f.dialect == "mysql" && lookups != 4 {
				t.Fatalf("length queries %d, want one per distinct field", lookups)
			}
			var got [][3]string
			for _, key := range keys {
				got = append(got, [3]string{key.token, key.field, key.id})
			}
			prefix := want[:max(1, i+1-short)]
			if !slices.Equal(got, prefix) {
				t.Fatalf("budget %d: got %v, want %v", tx.recordJournalRepairBudget(), got, prefix)
			}
		}
	}
}

func TestJournalRepairPeerWrite(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, ws := t.Context(), f.data.Workspace
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	id := f.data.Teams[0].ID
	if _, err := f.db.ExecContext(ctx, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('earlier',?,'teams',?,'workspace_metadata_records')`, ws.URLKey, id); err != nil {
		t.Fatal(err)
	}
	wrote := false
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if f.dialect == "mysql" && strings.Contains(q, "FROM record_journal_dirty d LEFT JOIN workspace_metadata_records") {
			t.Error("repair joined the dirty backlog to metadata")
		}
		// Commit after sizing but before the claim. SQLite has a single
		// writer, so interleave just after commit, before the final probe.
		atClaim := strings.HasPrefix(q, "INSERT INTO record_journal_dirty") && strings.Contains(q, "SELECT ?,workspace_key")
		atProbe := strings.Contains(q, "FROM record_journal_dirty") && strings.Contains(q, "FROM record_journal_event_pending")
		if wrote || (f.dialect == "sqlite" && !atProbe) || (f.dialect != "sqlite" && !atClaim) {
			return
		}
		wrote = true
		peerEdit(t, scaleFixture{SQLiteStore: peer}, ws.URLKey, "teams", id, func(record map[string]any) {
			record["name"] = "Updated during repair"
		})
	})
	if more, err := f.RepairRecordJournal(observed, ws.ID); err != nil || more || !wrote {
		t.Fatalf("peer write %t, remaining %t: %v", wrote, more, err)
	}
	var summary []byte
	if err := f.db.QueryRowContext(ctx, `SELECT summary FROM metadata_catalog WHERE workspace_key=? AND field='teams' AND record_key=?`, ws.URLKey, id).Scan(&summary); err != nil || !strings.Contains(string(summary), "Updated during repair") {
		t.Fatalf("catalog did not retain peer edit: %v", err)
	}
}
