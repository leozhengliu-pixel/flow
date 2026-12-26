package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestSQLiteRefusedCommitEndsTransaction(t *testing.T) {
	path := "file:" + filepath.Join(t.TempDir(), "commit.db") + "?_pragma=busy_timeout(0)&_pragma=journal_mode(DELETE)&_pragma=foreign_keys(1)"
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		db.SetMaxOpenConns(1)
		return db
	}
	writer, other := open(), open()
	for _, statement := range []string{`CREATE TABLE entry(id INTEGER PRIMARY KEY, parent INTEGER REFERENCES entry(id) DEFERRABLE INITIALLY DEFERRED)`,
		`INSERT INTO entry(id) VALUES(1)`} {
		if _, err := writer.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(insert string, code int) {
		t.Helper()
		raw, err := writer.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		tx := &sqlTx{Tx: raw, dialect: "sqlite", ctx: t.Context()}
		if _, err := tx.Tx.ExecContext(t.Context(), insert); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); DatabaseErrorCode(err) != fmt.Sprintf("sqlite_%d", code) || tx.commitStarted {
			t.Fatalf("COMMIT: started=%t: %v", tx.commitStarted, err)
		}
	}
	// A reader's shared lock blocks COMMIT, but not the statement before it.
	reader, err := other.QueryContext(t.Context(), `SELECT id FROM entry`)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if !reader.Next() {
		t.Fatal(reader.Err())
	}
	refused(`INSERT INTO entry(id) VALUES(2)`, 5)
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	refused(`INSERT INTO entry(id,parent) VALUES(3,99)`, 787)
	// Another connection can write at once, and so can the same one.
	for id, db := range map[int]*sql.DB{4: other, 5: writer} {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO entry(id) VALUES(?)`, id); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var ids string
	if err := other.QueryRowContext(t.Context(), `SELECT group_concat(id) FROM (SELECT id FROM entry ORDER BY id)`).Scan(&ids); err != nil || ids != "1,4,5" {
		t.Fatalf("rows %s: %v", ids, err)
	}
}

// Send each driver error through database/sql and the store's actual
// Commit path without interrupting a database connection.
type commitErrorConnector struct{ failure error }

func (c commitErrorConnector) Driver() driver.Driver { return c }
func (c commitErrorConnector) Open(string) (driver.Conn, error) {
	return c.Connect(context.Background())
}
func (c commitErrorConnector) Connect(context.Context) (driver.Conn, error) {
	return commitErrorConn{failure: c.failure}, nil
}

type commitErrorConn struct{ failure error }

func (c commitErrorConn) Close() error { return nil }
func (c commitErrorConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected statement")
}
func (c commitErrorConn) Begin() (driver.Tx, error) { return c, nil }
func (c commitErrorConn) Commit() error             { return c.failure }
func (c commitErrorConn) Rollback() error           { return nil }

func TestCommitRolledBack(t *testing.T) {
	rolledBack := []error{
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "40001"}, &pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "40P01"},
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "23503"}, &pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "25P02"},
		pgx.ErrTxCommitRollback,
		&mysql.MySQLError{Number: 1213, SQLState: [5]byte{'4', '0', '0', '0', '1'}},
	}
	wait := &mysql.MySQLError{Number: 1205, SQLState: [5]byte{'H', 'Y', '0', '0', '0'}}
	open := []error{
		wait,
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "P0001"},
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "57014"},
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "53100"},
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "58000"},
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "XX000"},
		&pgconn.PgError{SeverityUnlocalized: "FATAL", Code: "40001"},
		&pgconn.PgError{SeverityUnlocalized: "FATAL", Code: "57P01"}, &pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "08006"},
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "40003"},
		&mysql.MySQLError{SQLState: [5]byte{'4', '0', '0', '0', '3'}},
		&mysql.MySQLError{Number: 1180, SQLState: [5]byte{'H', 'Y', '0', '0', '0'}},
		&mysql.MySQLError{Number: 1053, SQLState: [5]byte{'0', '8', 'S', '0', '1'}},
		&mysql.MySQLError{Number: 1927}, mysql.ErrInvalidConn, driver.ErrBadConn, io.ErrUnexpectedEOF,
		context.Canceled, context.DeadlineExceeded,
	}
	for known, cases := range map[bool][]error{true: rolledBack, false: open} {
		for _, failure := range cases {
			db := sql.OpenDB(commitErrorConnector{failure: fmt.Errorf("commit: %w", failure)})
			raw, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			tx := &sqlTx{Tx: raw, ctx: t.Context()}
			err = tx.Commit()
			// A plain server error does not discard a healthy connection.
			// Its return to the pool tells us nothing about the outcome.
			if failure == wait && db.Stats().Idle != 1 {
				t.Error("expected the connection back in the pool")
			}
			db.Close()
			if !errors.Is(err, failure) || tx.commitStarted == known || errors.Is(err, ErrCommitOutcomeUnknown) == known || MayHaveCommitted(err) == known {
				t.Errorf("%v: unknown=%t, want %t", err, tx.commitStarted, !known)
			}
		}
	}
}

func TestMembershipWriteUnconfirmedCommit(t *testing.T) {
	failure := &pgconn.PgError{SeverityUnlocalized: "FATAL", Code: "40001"}
	db := sql.OpenDB(commitErrorConnector{failure: failure})
	defer db.Close()
	repo := &SQLiteStore{db: &sqlDatabase{DB: db}}
	attempts := 0
	err := repo.membershipWrite(t.Context(), func(context.Context, *sqlTx) error {
		attempts++
		return nil
	})
	if attempts != 1 || !errors.Is(err, failure) {
		t.Fatalf("unconfirmed commit: %d attempts, %v", attempts, err)
	}
}
