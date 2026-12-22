package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/idgen"
)

func projectSplitTx(t *testing.T, f scaleFixture) *sqlTx {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func TestProjectSplitWorkspaceState(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	other, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "S1 other", idgen.New("s1-other-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	deleted := false
	t.Cleanup(func() {
		if !deleted {
			if err := f.DeleteWorkspace(context.Background(), other.Workspace.URLKey); err != nil {
				t.Error(err)
			}
		}
	})
	expect := func(workspaceID string, want projectSplitState) {
		t.Helper()
		if got, err := readProjectSplitState(ctx, f.db, workspaceID); err != nil || got != want {
			t.Fatalf("state for %q = %+v err=%v, want %+v", workspaceID, got, err, want)
		}
	}
	advance := func(old, next projectSplitState) {
		t.Helper()
		tx := projectSplitTx(t, f)
		if err := tx.advanceProjectSplitState(ctx, id, old, next); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		expect(id, next)
	}

	// Emulate an older writer creating a workspace after the migration ran.
	if _, err := f.db.ExecContext(ctx, `DELETE FROM project_split_state WHERE workspace_id IN (?,?)`, id, other.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	embedded := projectSplitState{}
	dual := projectSplitState{phase: projectSplitDualWrite}
	backfill := projectSplitState{phase: projectSplitBackfill}
	first := projectSplitState{phase: projectSplitBackfill, checkpoint: "A"}
	second := projectSplitState{phase: projectSplitBackfill, checkpoint: "a"}
	expect(id, embedded)
	if countWhere(t, f.SQLiteStore, "project_split_state", "workspace_id", id) != 0 {
		t.Fatal("read materialized a state row")
	}
	advance(embedded, dual)
	advance(dual, backfill)
	advance(backfill, first)
	advance(first, second)

	// An interrupted installation may replay the seed. It must fill only
	// missing workspaces and leave a running backfill alone.
	if err := f.createProjectSplitSchema(ctx); err != nil {
		t.Fatal(err)
	}
	expect(id, second)
	expect(other.Workspace.ID, embedded)
	if countWhere(t, f.SQLiteStore, "project_split_state", "workspace_id", other.Workspace.ID) != 1 {
		t.Fatal("migration failed to seed the other workspace")
	}

	// Simulate a stale batch after a peer has moved A to a. Even an attempted
	// commit must roll back earlier statements in the same transaction.
	tx := projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, other.Workspace.ID, embedded, dual); err != nil {
		t.Fatal(err)
	}
	if err := tx.advanceProjectSplitState(ctx, id, first, projectSplitState{projectSplitBackfill, "b"}); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("stale checkpoint error = %v", err)
	}
	if err := tx.Commit(); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("stale batch commit = %v", err)
	}
	expect(other.Workspace.ID, embedded)
	expect(id, second)

	rows := projectSplitState{phase: projectSplitReadRows}
	compact := projectSplitState{phase: projectSplitCompact}
	completedBatch := projectSplitState{projectSplitCompact, "A"}
	advance(second, rows)
	advance(rows, compact)
	tx = projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, id, backfill, first); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("stale phase with matching empty cursor = %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx = projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, id, compact, completedBatch); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	expect(id, compact)
	advance(compact, completedBatch)
	complete := projectSplitState{phase: projectSplitComplete}
	advance(completedBatch, complete)

	if err := f.DeleteWorkspace(ctx, other.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	deleted = true
	if countWhere(t, f.SQLiteStore, "project_split_state", "workspace_id", other.Workspace.ID) != 0 {
		t.Fatal("deleted workspace still has a state row")
	}
	tx = projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, other.Workspace.ID, embedded, dual); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("advance deleted workspace = %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	expect(id, complete)
}

func TestProjectSplitRejectsInvalidTransitions(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	if _, err := readProjectSplitState(ctx, f.db, id+"\x00"); err == nil {
		t.Fatal("accepted ambiguous workspace ID")
	}
	for _, tc := range []struct {
		old, next projectSplitState
	}{
		{projectSplitState{}, projectSplitState{phase: projectSplitBackfill}},
		{projectSplitState{phase: projectSplitDualWrite}, projectSplitState{}},
		{projectSplitState{phase: projectSplitDualWrite}, projectSplitState{projectSplitBackfill, "a"}},
		{projectSplitState{projectSplitBackfill, "b"}, projectSplitState{projectSplitBackfill, "a"}},
		{projectSplitState{projectSplitBackfill, "b"}, projectSplitState{projectSplitBackfill, "b"}},
		{projectSplitState{projectSplitBackfill, "b"}, projectSplitState{projectSplitReadRows, "b"}},
		{projectSplitState{phase: projectSplitComplete}, projectSplitState{phase: projectSplitComplete + 1}},
		{projectSplitState{phase: projectSplitCompact}, projectSplitState{projectSplitCompact, strings.Repeat("é", 96)}},
		{projectSplitState{phase: projectSplitBackfill}, projectSplitState{projectSplitBackfill, "a\x00"}},
		{projectSplitState{phase: projectSplitBackfill}, projectSplitState{projectSplitBackfill, "\xff"}},
	} {
		tx := projectSplitTx(t, f)
		if err := tx.advanceProjectSplitState(ctx, id, tc.old, tc.next); err == nil || errors.Is(err, ErrConcurrentWrite) {
			t.Errorf("invalid transition %+v -> %+v returned %v", tc.old, tc.next, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}
