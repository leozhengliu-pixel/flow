package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// awaitRowLockWait returns once a transaction waits for another one's row
// lock, or when done closes first. The database itself is the barrier.
func awaitRowLockWait(t *testing.T, repo *SQLiteStore, done <-chan struct{}) bool {
	t.Helper()
	return awaitRowLockWaiters(t, repo, 1, done)
}

func awaitRowLockWaiters(t *testing.T, repo *SQLiteStore, count int, done <-chan struct{}) bool {
	t.Helper()
	query := "SELECT COUNT(DISTINCT REQUESTING_ENGINE_TRANSACTION_ID) FROM performance_schema.data_lock_waits"
	if repo.dialect == "postgres" {
		query = "SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'"
	}
	deadline := time.After(20 * time.Second)
	for {
		var waiting int
		if err := repo.db.QueryRowContext(t.Context(), query).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= count {
			return true
		}
		select {
		case <-done:
			return false
		case <-deadline:
			t.Fatal("no transaction reached the row lock")
		default:
		}
	}
}

// crossRowLocks runs two transactions that each take a first and a second
// lock. The second one starts while the first holds only its first lock, and
// the first one goes on when the second has either finished its first step or
// waits. Transactions that follow one order always both finish.
func crossRowLocks(t *testing.T, repo *SQLiteStore, first, second [2]func(*sqlTx) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	begin := func() *sqlTx {
		tx, err := repo.db.BeginTx(ctx, repo.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	a, b := begin(), begin()
	defer a.Rollback()
	defer b.Rollback()
	if err := first[0](a); err != nil {
		t.Fatalf("first step: %v", err)
	}
	entered, result := make(chan struct{}), make(chan error, 1)
	go func() {
		err := second[0](b)
		close(entered)
		if err == nil {
			err = second[1](b)
		}
		if err == nil {
			err = b.Commit()
		} else {
			_ = b.Rollback()
		}
		result <- err
	}()
	waiting := awaitRowLockWait(t, repo, entered)
	if !waiting {
		// Its first lock was free. Let it reach the one the first holds.
		finished := make(chan struct{})
		go func() {
			err := <-result
			result <- err
			close(finished)
		}()
		awaitRowLockWait(t, repo, finished)
	}
	err := first[1](a)
	if err == nil {
		err = a.Commit()
	} else {
		_ = a.Rollback()
	}
	if err = errors.Join(err, <-result); err != nil {
		t.Fatalf("the two lock orders form a cycle: %v", err)
	}
}

type rowLock struct {
	query string
	args  []any
}

// requireLockOrder holds one row while write runs. Once write waits for it,
// a row that comes later in the global order must still be free: the holder
// of the first row may be about to take it.
func requireLockOrder(t *testing.T, f scaleFixture, held, later rowLock, write func() error) {
	t.Helper()
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	peer := beginFenceTx(t, f.SQLiteStore)
	if err := lockRows(t.Context(), peer, held.query+" FOR UPDATE", held.args...); err != nil {
		t.Fatal(err)
	}
	done, result := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(done)
		result <- write()
	}()
	if !awaitRowLockWait(t, f.SQLiteStore, done) {
		t.Fatalf("the write did not wait for the held row: %v", <-result)
	}
	order := lockRows(t.Context(), peer, later.query+" FOR UPDATE NOWAIT", later.args...)
	if err := peer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(order, <-result); err != nil {
		t.Fatal(err)
	}
}

func epochRow(f scaleFixture) rowLock {
	return rowLock{"SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", []any{f.data.Workspace.ID}}
}

// Materialize the epoch: NOWAIT cannot probe a row that does not exist.
func lockOrderFixture(t *testing.T) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	f, view, workspace := coldIncrementalFixture(t)
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT(workspace_id) DO NOTHING", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	return f, view, workspace
}

func TestLockReferencedRecords(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	a, b := RecordKey{"projects", "ci-project-00"}, RecordKey{"projects", "ci-project-01"}
	state, gone := RecordKey{"states", "ci-state-0"}, RecordKey{"labels", "ci-label-gone"}
	tx := beginFenceTx(t, f.SQLiteStore)
	missing, err := lockReferencedRecords(t.Context(), tx, workspace, []RecordKey{state, b, gone, a, b, gone})
	if err != nil || !slices.Equal(missing, []RecordKey{gone}) {
		t.Fatalf("missing %v: %v", missing, err)
	}
	if _, err := lockReferencedRecords(t.Context(), tx, workspace, []RecordKey{{"states", ""}, {"", "x"}}); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("invalid key: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "sqlite" {
		return
	}
	// The caller's order does not matter: each transaction starts with the
	// smallest key it needs.
	lock := func(update bool, keys ...RecordKey) func(*sqlTx) error {
		return func(tx *sqlTx) error {
			_, err := lockRecordRows(t.Context(), tx, workspace, keys, update)
			return err
		}
	}
	crossRowLocks(t, f.SQLiteStore,
		[2]func(*sqlTx) error{lock(false, a), lock(false, state, b)},
		[2]func(*sqlTx) error{lock(true, state, b, a), lock(true, a)})
}
