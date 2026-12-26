package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func (f standaloneFixture) holdSnapshot(t *testing.T, ctx context.Context) {
	t.Helper()
	tx, err := f.db.BeginTx(ctx, metadataReadOptions("sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_states").Scan(&n); err != nil {
		t.Fatal(err)
	}
}

func TestStandalonePreparationPools(t *testing.T) {
	f := newStandaloneFixture(t)
	db := f.db
	if f.dialect != "sqlite" {
		if f.view.preparationOptions() == sqlitePreparation {
			t.Fatal("unexpected SQLite preparation")
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for readers := 0; readers <= 2; readers++ {
		if readers > 0 {
			f.holdSnapshot(t, ctx)
		}
		waits := db.snapshots.Stats().WaitCount
		tx, err := db.BeginTx(ctx, f.view.preparationOptions())
		if err != nil {
			t.Fatal(err)
		}
		if !tx.readOnly || db.Stats().InUse != 0 || db.snapshots.Stats().WaitCount != waits || db.snapshots.Stats().InUse != min(readers+1, 2) || db.sqliteReads.Stats().InUse != max(0, readers-1) {
			t.Errorf("unexpected routing with %d long readers", readers)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	if err := editSummary(WithProjectResourceSession(summaryEditContext(ctx, f.data.Viewer), f.token, allowProjectFixtureMethod), f.view, f.ws, "while reading", nil); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(2)
	if f.view.preparationOptions() != sqliteWriteSnapshot {
		t.Error("wide writer routing changed")
	}
	db.SetMaxOpenConns(1)
	db.snapshots.SetMaxOpenConns(3)
	if f.view.preparationOptions() != sqliteWriteSnapshot {
		t.Error("wide snapshot routing changed")
	}
	db.snapshots.SetMaxOpenConns(2)
	f.view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	defer f.view.SetWorkspaceCoordinator(nil)
	if opts := f.view.preparationOptions(); opts == sqliteWriteSnapshot || opts == sqlitePreparation || !opts.ReadOnly {
		t.Error("coordinated routing changed")
	}
}

func TestStandalonePreparationRetry(t *testing.T) {
	for _, change := range []string{"widen", "coordinate"} {
		t.Run(change, func(t *testing.T) {
			f := newStandaloneFixture(t)
			if f.dialect != "sqlite" {
				return
			}
			defer f.view.SetWorkspaceCoordinator(nil)
			defer f.db.SetMaxOpenConns(1)
			f.db.SetMaxIdleConns(0)
			defer f.db.SetMaxIdleConns(1)
			before := f.db.Stats().MaxIdleClosed
			calls := 0
			err := editSummary(summaryEditContext(f.actor(t), f.data.Viewer), f.view, f.ws, "retry", func(*domain.Bootstrap) error {
				calls++
				if calls == 1 {
					if change == "widen" {
						f.db.SetMaxOpenConns(2)
					} else {
						f.view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
					}
					return ErrConcurrentWrite
				}
				if turns := f.db.Stats().MaxIdleClosed - before; turns != 1 {
					t.Fatalf("retry preparation writer checkouts=%d want 1", turns)
				}
				return nil
			})
			if err != nil || calls != 2 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}
