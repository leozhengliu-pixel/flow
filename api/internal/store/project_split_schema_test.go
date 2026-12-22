package store

import "testing"

// Keep this regression probe independent of the state helpers so it can run
// against an older checkout.
func TestProjectSplitSchema(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	if applied, err := f.migrationApplied(ctx, 57); err != nil || !applied {
		t.Fatalf("project split migration applied=%v err=%v", applied, err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO project_split_state(workspace_id) VALUES(?) ON CONFLICT(workspace_id) DO NOTHING`, id); err != nil {
		t.Fatal(err)
	}
	var phase int
	var checkpoint string
	if err := f.db.QueryRowContext(ctx, `SELECT phase,checkpoint FROM project_split_state WHERE workspace_id=?`, id).Scan(&phase, &checkpoint); err != nil {
		t.Fatal(err)
	}
	if phase != 0 || checkpoint != "" {
		t.Fatalf("initial state = (%d,%q)", phase, checkpoint)
	}
	for _, update := range []string{
		"phase=-1", "phase=6", "phase=1,checkpoint='a'", "phase=3,checkpoint='a'",
		"phase=5,checkpoint='a'", "phase=NULL", "checkpoint=NULL",
	} {
		if _, err := f.db.ExecContext(ctx, `UPDATE project_split_state SET `+update+` WHERE workspace_id=?`, id); err == nil {
			t.Errorf("schema accepted %s", update)
		}
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO project_split_state(workspace_id) VALUES(?)`, id); err == nil {
		t.Error("schema accepted a duplicate state row")
	}
}
