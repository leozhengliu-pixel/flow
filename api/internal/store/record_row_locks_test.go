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
	query := "SELECT COUNT(*) FROM performance_schema.data_lock_waits"
	if repo.dialect == "postgres" {
		query = "SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'"
	}
	deadline := time.After(20 * time.Second)
	for {
		var waiting int
		if err := repo.db.QueryRowContext(t.Context(), query).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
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
