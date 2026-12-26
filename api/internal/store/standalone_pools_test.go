package store

import (
	"context"
	"testing"
	"time"
)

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
	hold := func() {
		tx, err := db.BeginTx(ctx, metadataReadOptions("sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_states").Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	for readers := 0; readers <= 2; readers++ {
		if readers > 0 {
			hold()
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
