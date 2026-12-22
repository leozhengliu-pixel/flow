package store

import (
	"errors"
	"testing"
)

func TestProjectSplitFirstWrite(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	if _, err := f.db.ExecContext(ctx, "DELETE FROM project_split_state WHERE workspace_id=?", id); err != nil {
		t.Fatal(err)
	}
	for _, commit := range []bool{false, true} {
		tx := projectSplitTx(t, f)
		if state, err := tx.lockProjectSplitState(ctx, id); err != nil || state != (projectSplitState{}) {
			t.Fatalf("first write state %+v error %v", state, err)
		}
		want := 0
		if commit {
			want = 1
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		} else if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if countWhere(t, f.SQLiteStore, "project_split_state", "workspace_id", id) != want {
			t.Fatal("state row not atomic with writer")
		}
	}
	tx := projectSplitTx(t, f)
	if _, err := tx.lockProjectSplitState(ctx, id+"-missing"); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("missing workspace: %v", err)
	}
	if err := tx.Commit(); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("missing workspace commit: %v", err)
	}
}

func TestProjectSplitConcurrentWriters(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f := openJournalScaleDatabase(t, config)
	ctx, id := t.Context(), f.data.Workspace.ID
	seed := projectSplitTx(t, f)
	dual := projectSplitState{phase: projectSplitDualWrite}
	if err := seed.advanceProjectSplitState(ctx, id, projectSplitState{}, dual); err != nil {
		t.Fatal(err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	a, b := projectSplitTx(t, f), projectSplitTx(t, f)
	for _, tx := range []*sqlTx{a, b} {
		if state, err := tx.lockProjectSplitState(ctx, id); err != nil || state != dual {
			t.Fatalf("shared writer state %+v error %v", state, err)
		}
	}
	tryAdvance := func(tx *sqlTx) error {
		var phase int
		return tx.QueryRowContext(ctx, "SELECT phase FROM project_split_state WHERE workspace_id=? FOR UPDATE NOWAIT", id).Scan(&phase)
	}
	for _, writer := range []*sqlTx{a, b} {
		probe := projectSplitTx(t, f)
		if err := tryAdvance(probe); !databaseLockWait(err) && DatabaseErrorCode(err) != "mysql_3572" {
			t.Fatalf("phase could advance during an embedded write: %v", err)
		}
		if err := probe.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	migration := projectSplitTx(t, f)
	if err := tryAdvance(migration); err != nil {
		t.Fatal(err)
	}
	blocked := projectSplitTx(t, f)
	if _, err := blocked.lockProjectSplitState(ctx, id); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("writer during phase change: %v", err)
	}
	if err := blocked.Commit(); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("blocked writer commit: %v", err)
	}
	backfill := projectSplitState{phase: projectSplitBackfill}
	if err := migration.advanceProjectSplitState(ctx, id, dual, backfill); err != nil {
		t.Fatal(err)
	}
	if err := migration.Commit(); err != nil {
		t.Fatal(err)
	}
	retry := projectSplitTx(t, f)
	if state, err := retry.lockProjectSplitState(ctx, id); err != nil || state != backfill {
		t.Fatalf("retried writer state %+v error %v", state, err)
	}
}
