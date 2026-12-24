//go:build integration

package store

import (
	"context"
	"database/sql"
	"testing"
)

// A global read lock, as a backup takes it, blocks COMMIT until it times out
// with 1205. The transaction is over then: what it wrote does not appear when
// the lock is gone and the connection runs its next transaction.
// The lock is global: CI runs this test in a step of its own.
func TestMySQLCommitLockWaitEndsTransaction(t *testing.T) {
	f, _ := commitOutcomeStore(t)
	if f.db.dialect != "mysql" {
		t.Skip("needs a MySQL server of its own")
	}
	ctx := t.Context()
	run := func(conn interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}, query string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	run(f.db, `CREATE TABLE commit_wait(id INTEGER PRIMARY KEY)`)
	open := func() *sql.Conn {
		conn, err := f.db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	writer, locker := open(), open()
	run(writer, `SET SESSION lock_wait_timeout=1`)
	raw, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Rollback()
	run(raw, `INSERT INTO commit_wait(id) VALUES(1)`)
	run(locker, `FLUSH TABLES WITH READ LOCK`)
	tx := &sqlTx{Tx: raw, dialect: "mysql", ctx: ctx}
	err = tx.Commit()
	run(locker, `UNLOCK TABLES`)
	// The error alone leaves the outcome open. Check the actual rows below.
	if DatabaseErrorCode(err) != "mysql_1205" || !tx.commitStarted {
		t.Fatalf("COMMIT: %v", err)
	}
	var pending, rows int
	if err := writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.innodb_trx WHERE trx_mysql_thread_id=CONNECTION_ID()`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	next, err := writer.BeginTx(ctx, nil) // Commits a transaction left open.
	if err != nil {
		t.Fatal(err)
	}
	defer next.Rollback()
	run(next, `INSERT INTO commit_wait(id) VALUES(2)`)
	if err := next.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commit_wait WHERE id=1`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || rows != 0 {
		t.Fatalf("after 1205: %d open transactions, %d rows committed later", pending, rows)
	}
}
