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
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errCommitOutcomeOpen = errors.New("commit outcome unknown")

// commitAttempts writes the way the writers do: an open outcome ends the
// attempts, and every known failure goes to the shared retry.
func commitAttempts(ctx context.Context, begin func(context.Context) (*sqlTx, error), write func(context.Context, *sqlTx) error) (int, error) {
	calls := 0
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		calls++
		tx, err := begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := write(ctx, tx); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			if tx.commitStarted {
				return fmt.Errorf("%w: %v", errCommitOutcomeOpen, err)
			}
			return err
		}
		return nil
	}, nil)
	return calls, err
}

func commitOutcomeStore(t *testing.T) (scaleFixture, func(context.Context) (*sqlTx, error)) {
	t.Helper()
	f, _, _ := coldIncrementalFixture(t)
	return f, func(ctx context.Context) (*sqlTx, error) { return f.db.BeginTx(ctx, f.recordTxOptions()) }
}

// PostgreSQL refuses the first COMMIT as a serialization conflict or a
// deadlock. The write runs again and is stored once.
func TestCommitConflictRetried(t *testing.T) {
	f, begin := commitOutcomeStore(t)
	if f.db.dialect != "postgres" {
		t.Skip("needs a trigger that runs at COMMIT")
	}
	for _, code := range []string{"40001", "40P01"} {
		t.Run(code, func(t *testing.T) {
			name := "commit_conflict_" + code
			for _, statement := range []string{
				`CREATE TABLE ` + name + `(id INTEGER)`,
				`CREATE SEQUENCE ` + name + `_runs`, // Not rolled back.
				`CREATE FUNCTION ` + name + `_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
					IF nextval('` + name + `_runs')=1 THEN RAISE EXCEPTION 'refused' USING ERRCODE='` + code + `'; END IF;
					RETURN NULL; END $$`,
				`CREATE CONSTRAINT TRIGGER ` + name + ` AFTER INSERT ON ` + name + ` DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ` + name + `_refuse()`,
			} {
				if _, err := f.db.ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			calls, err := commitAttempts(t.Context(), begin, func(ctx context.Context, tx *sqlTx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO `+name+`(id) VALUES(1)`)
				return err
			})
			var rows int
			if scanErr := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+name).Scan(&rows); scanErr != nil {
				t.Fatal(scanErr)
			}
			if err != nil || calls != 2 || rows != 1 {
				t.Fatalf("attempts=%d rows=%d: %v", calls, rows, err)
			}
		})
	}
}

// A deferred constraint fails at COMMIT. Nothing was written, and that is
// known.
func TestCommitConstraintIsKnownFailure(t *testing.T) {
	f, begin := commitOutcomeStore(t)
	if f.db.dialect == "mysql" {
		t.Skip("needs a constraint that is checked at COMMIT")
	}
	for _, statement := range []string{`CREATE TABLE commit_parent(id INTEGER PRIMARY KEY)`,
		`CREATE TABLE commit_child(id INTEGER REFERENCES commit_parent(id) DEFERRABLE INITIALLY DEFERRED)`} {
		if _, err := f.db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	calls, err := commitAttempts(t.Context(), begin, func(ctx context.Context, tx *sqlTx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO commit_child(id) VALUES(1)`)
		return err
	})
	if err == nil || errors.Is(err, errCommitOutcomeOpen) || calls != 1 {
		t.Fatalf("attempts=%d: %v", calls, err)
	}
	var rows int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commit_child`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows=%d: %v", rows, err)
	}
}

// The connection is lost at COMMIT, which may have written: no second run.
func TestCommitOnLostConnectionNotRetried(t *testing.T) {
	f, begin := commitOutcomeStore(t)
	backend, kill := `SELECT CONNECTION_ID()`, `KILL CONNECTION %d`
	switch f.db.dialect {
	case "sqlite":
		t.Skip("needs a database server")
	case "postgres":
		backend, kill = `SELECT pg_backend_pid()`, `SELECT pg_terminate_backend(%d, 5000)`
	}
	calls, err := commitAttempts(t.Context(), begin, func(ctx context.Context, tx *sqlTx) error {
		var id int64
		if err := tx.QueryRowContext(ctx, backend).Scan(&id); err != nil {
			return err
		}
		_, err := f.db.ExecContext(ctx, fmt.Sprintf(kill, id))
		return err
	})
	if !errors.Is(err, errCommitOutcomeOpen) || calls != 1 {
		t.Fatalf("attempts=%d: %v", calls, err)
	}
}

func TestSQLiteBusyWriteAttempts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if _, err := s.db.DB.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	peer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	lock, err := peer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.ExecContext(ctx, "UPDATE file_uploads SET status=status WHERE 0"); err != nil {
		t.Fatal(err)
	}
	begin := func(ctx context.Context) (*sqlTx, error) { return s.db.BeginTx(ctx, nil) }
	calls, busy := commitAttempts(ctx, begin, func(ctx context.Context, tx *sqlTx) error {
		return tx.lockSQLiteOAuthWriter(ctx)
	})
	if calls != 1 || DatabaseErrorCode(busy) != "sqlite_5" || !errors.Is(busy, ErrDatabaseWriteBusy) || MayHaveCommitted(busy) {
		t.Fatalf("writer reservation: attempts=%d err=%v", calls, busy)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}

	// A committed peer write invalidates the read snapshot. A fresh
	// transaction can promote its own snapshot on the next attempt.
	changed := false
	calls, err = commitAttempts(ctx, begin, func(ctx context.Context, tx *sqlTx) error {
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM record_journal_context").Scan(new(int)); err != nil {
			return err
		}
		if !changed {
			changed = true
			if _, err := peer.ExecContext(ctx, "UPDATE record_journal_context SET tx_id='peer' WHERE id=1"); err != nil {
				return err
			}
			err := tx.beginRecordJournal(ctx)
			if DatabaseErrorCode(err) != "sqlite_517" || !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("stale snapshot: %v", err)
			}
			return err
		}
		return tx.beginRecordJournal(ctx)
	})
	if calls != 2 || err != nil {
		t.Fatalf("snapshot: attempts=%d err=%v", calls, err)
	}
}

func TestSQLiteBusyCommitWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writers.db")
	f := seedKeptIndexFixture(t, openJournalScaleDatabase(t, DatabaseConfig{Driver: "sqlite", Path: path, MaxOpenConns: 4}))
	peer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	for _, name := range []string{"small record", "editor"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			f.view.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
				calls++
				// Use the peer's typed lock refusal as the COMMIT reply.
				_, busy := peer.ExecContext(t.Context(), "BEGIN IMMEDIATE")
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				return busy
			}, false)
			var err error
			if name == "editor" {
				err = f.trySave(t, t.Context(), f.view, "ci-doc-2", 1, false, nil, nil)
			} else {
				err = f.view.smallRecordWrite(t.Context(), f.ws, false, func(ctx context.Context, a *smallRecordAttempt) error {
					if _, err := a.tx.ExecContext(ctx, "UPDATE file_uploads SET status=status WHERE 0"); err != nil {
						return err
					}
					return a.tx.Commit()
				})
			}
			if calls != 1 || DatabaseErrorCode(err) != "sqlite_5" || !errors.Is(err, ErrDatabaseWriteBusy) || MayHaveCommitted(err) {
				t.Fatalf("commits=%d err=%v", calls, err)
			}
		})
	}
}

// A refused COMMIT must leave the lock free and the next writer on a
// connection with no pending changes.
func TestSQLiteRefusedCommitEndsTransaction(t *testing.T) {
	for _, mode := range []string{"background", "interactive", "coordinated", "checkpoint"} {
		t.Run(mode, func(t *testing.T) {
			checkSQLiteRefusedCommit(t, mode)
		})
	}
}

func checkSQLiteRefusedCommit(t *testing.T, mode string) {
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
	db := &sqlDatabase{DB: writer, dialect: "sqlite"}
	db.sqliteCoordinated.Store(mode == "coordinated")
	ctx := t.Context()
	if mode == "interactive" {
		ctx, _ = WithInteractiveWrite(ctx, time.Time{})
	}
	refused := func(insert string, code int) {
		t.Helper()
		var tx *sqlTx
		var err error
		if mode == "checkpoint" {
			var release func()
			tx, release, err = db.beginDurableCheckpointTx(ctx, nil)
			if err == nil {
				defer release()
			}
		} else {
			tx, err = db.BeginTx(ctx, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Tx.ExecContext(t.Context(), insert); err != nil {
			t.Fatal(err)
		}
		err = tx.Commit()
		if DatabaseErrorCode(err) != fmt.Sprintf("sqlite_%d", code) || tx.commitStarted {
			t.Fatalf("COMMIT: started=%t: %v", tx.commitStarted, err)
		}
		if MayHaveCommitted(err) || errors.Is(err, ErrDatabaseWriteBusy) != (code == 5) {
			t.Fatalf("COMMIT: unexpected refusal for SQLite code %d: %v", code, err)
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
	if stats := writer.Stats(); stats.OpenConnections != 0 {
		t.Fatalf("busy COMMIT retained writer connection: %+v", stats)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	refused(`INSERT INTO entry(id,parent) VALUES(3,99)`, 787)
	// Both pools can write again immediately.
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

func TestCommitRetryRequiresConfirmedRollback(t *testing.T) {
	for _, tc := range []struct {
		failure error
		want    int
	}{
		{&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "40001"}, 2},
		{&pgconn.PgError{SeverityUnlocalized: "FATAL", Code: "40001"}, 1},
		{&mysql.MySQLError{Number: 1213, SQLState: [5]byte{'4', '0', '0', '0', '1'}}, 2},
		{&mysql.MySQLError{Number: 1213}, 1},
		{&mysql.MySQLError{Number: 1205}, 1},
	} {
		db := sql.OpenDB(commitErrorConnector{failure: tc.failure})
		calls := 0
		err := mutationAttempts(t.Context(), 2, func(ctx context.Context) error {
			calls++
			if calls > 1 {
				return nil
			}
			raw, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			return (&sqlTx{Tx: raw, ctx: ctx}).Commit()
		}, nil)
		db.Close()
		if calls != tc.want || tc.want == 2 && err != nil || tc.want == 1 && (!errors.Is(err, tc.failure) || errors.Is(err, ErrDatabaseWriteBusy)) {
			t.Errorf("%v: attempts=%d, want %d, err=%v", tc.failure, calls, tc.want, err)
		}
	}
}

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
	if attempts != 1 || !errors.Is(err, ErrCommitOutcomeUnknown) || !errors.Is(err, failure) {
		t.Fatalf("unconfirmed commit: %d attempts, %v", attempts, err)
	}
}

func TestCommitMatcherErrorRollsBack(t *testing.T) {
	f := journalScaleDatabase(t)
	failure := errors.New("match failed")
	f.PauseAfterCommitForTesting(t, func(*sql.Tx) (bool, error) {
		return false, failure
	}, func() { t.Fatal("paused on failed match") })
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(t.Context(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	// Check the hook before the wrapper returns the reserved connection.
	if err := tx.hooks().commitSQL(tx); !errors.Is(err, failure) {
		t.Fatalf("matcher error = %v", err)
	}
	if err := tx.Tx.Rollback(); !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("transaction still open after matcher failure: %v", err)
	}
}
