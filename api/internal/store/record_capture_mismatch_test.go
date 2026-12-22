package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRecordCaptureMetadataMismatch(t *testing.T) {
	ctx := WithSQLStatementObserver(t.Context(), func(string) {
		t.Fatal("unexpected SQL after a rejected or empty update")
	})
	tx := &sqlTx{dialect: "mysql", database: &sqlDatabase{}}
	tx.database.appCapture.Store(true)
	for _, name := range []string{"workspace_metadata_records", "workspace_states"} {
		t.Run(name, func(t *testing.T) {
			plan := &capturePlan{table: captureTables[name], st: captureStatement{verb: captureUpdate, table: name, from: name}}
			for _, tc := range []struct {
				name   string
				locked int
				result sql.Result
				want   error
			}{
				{"miss", 0, captureResult(0), nil},
				{"unchanged", 1, captureResult(0), nil},
				{"inserted", 0, captureResult(1), ErrConcurrentWrite},
				{"extra", 1, captureResult(2), ErrConcurrentWrite},
				{"unknown", 0, driver.ResultNoRows, ErrRecordJournalCoverage},
				{"negative", 1, captureResult(-1), ErrRecordJournalCoverage},
			} {
				t.Run(tc.name, func(t *testing.T) {
					plan.preOrder = make([]captureRow, tc.locked)
					if err := tx.captureAfter(ctx, plan, tc.result); !errors.Is(err, tc.want) {
						t.Fatalf("capture error=%v, want %v", err, tc.want)
					}
				})
			}
		})
	}
	// Other tables still follow their own change tracking rules.
	other := &capturePlan{table: captureTables["issue_records"], st: captureStatement{verb: captureUpdate, table: "issue_records", from: "issue_records"}}
	if err := tx.captureAfter(ctx, other, driver.ResultNoRows); err != nil {
		t.Fatal(err)
	}
	// The aggregate count from a multi-table write cannot be attributed
	// to the metadata rows. Keep the existing unanalysable-statement repair.
	plan, err := tx.captureBefore(ctx, `UPDATE workspace_metadata_records m JOIN workspace_states w ON w.workspace_key=m.workspace_key SET m.data=?,w.data=? WHERE m.workspace_key=?`, []any{"{}", "{}", "ws"})
	if err != nil || plan == nil || plan.coarse == "" {
		t.Fatalf("joined update: plan=%+v error=%v", plan, err)
	}
}

// Insert on the second connection after capture's FOR UPDATE has completed
// and before the first connection executes the canonical UPDATE.
func TestRecordCaptureMetadataMismatchPeer(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("requires MySQL application capture")
	}
	config := preparationDatabase(t)
	config.RecordJournalCapture = RecordJournalCaptureApplication
	f := openJournalScaleDatabase(t, config)
	if !f.db.appCapture.Load() || f.db.captureTriggers.Load() {
		t.Fatal("expected isolated application capture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ws := f.data.Workspace.URLKey
	const key = "capture-late-label"
	const original = `{"id":"capture-late-label","name":"peer"}`
	const replacement = `{"id":"capture-late-label","name":"writer"}`
	const update = "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?"
	args := []any{[]byte(replacement), ws, "labels", key}
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var prelocked, inserted bool
	observed := WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, " FROM workspace_metadata_records WHERE ") && strings.HasSuffix(query, " FOR UPDATE") {
			prelocked = true
		}
		if query != update {
			return
		}
		if !prelocked || inserted {
			t.Fatal("unexpected update order")
		}
		peer, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Rollback()
		if _, err = peer.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,0,?)`, ws, "labels", key, []byte(original)); err != nil {
			t.Fatal(err)
		}
		if err := peer.Commit(); err != nil {
			t.Fatal(err)
		}
		inserted = true
	})
	result, err := tx.ExecContext(observed, update, args...)
	if !inserted || !errors.Is(err, ErrConcurrentWrite) || result == nil {
		t.Fatalf("inserted=%t update=%v", inserted, err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("affected=%d err=%v", n, err)
	}
	// Even a caller that ignores the write error must not commit it.
	if err := tx.Commit(); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("commit: %v", err)
	}
	check := func(want string, version int64) {
		t.Helper()
		var raw string
		var v int64
		err := f.db.QueryRowContext(ctx, `SELECT r.data,v.version FROM workspace_metadata_records r JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key WHERE r.workspace_key=? AND r.field=? AND r.record_key=?`, ws, "labels", key).Scan(&raw, &v)
		if err != nil || raw != want || v != version {
			t.Fatalf("stored data matches=%t version=%d want=%d err=%v", raw == want, v, version, err)
		}
	}
	check(original, 1)
	// A fresh transaction locks the committed row and records its update.
	fresh, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Rollback()
	if _, err := fresh.ExecContext(ctx, update, args...); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Commit(); err != nil {
		t.Fatal(err)
	}
	check(replacement, 2)
}
