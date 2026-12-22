package store

import (
	"reflect"
	"testing"
)

func TestRecordFenceFieldCapture(t *testing.T) {
	f := journalScaleDatabase(t)
	exerciseFieldCapture(t, f.SQLiteStore, f.data.Workspace.URLKey)
}

func TestRecordFenceCaptureDifferential(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("only MySQL supports application capture")
	}
	run := func(mode string) []int64 {
		schema := newCaptureSchema(t, false)
		config := schema.privileged
		if mode == RecordJournalCaptureApplication {
			config = schema.restricted
		}
		repo := openCaptureStore(t, config, mode)
		defer repo.Close()
		return exerciseFieldCapture(t, repo, createCaptureWorkspace(t, repo).key)
	}
	triggers, application := run(RecordJournalCaptureTriggers), run(RecordJournalCaptureApplication)
	if !reflect.DeepEqual(triggers, application) {
		t.Fatalf("triggers %v, application %v", triggers, application)
	}
}

func exerciseFieldCapture(t *testing.T, repo *SQLiteStore, workspace string) []int64 {
	t.Helper()
	ctx := t.Context()
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	version := func() int64 {
		t.Helper()
		var v int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0) FROM metadata_field_versions WHERE workspace_key=? AND field='labels'", workspace).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := version()
	var deltas []int64
	step := func(want int64, q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
		delta := version() - before
		if delta != want {
			t.Fatalf("field version delta %d, want %d", delta, want)
		}
		deltas = append(deltas, delta)
	}
	const insert = "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'labels','fence-one',1,?)"
	step(2, insert+",(?,'labels','fence-two',2,?)", workspace, []byte("{}"), workspace, []byte("{}"))
	const update = "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='labels' AND record_key='fence-one'"
	step(3, update, []byte(`{"name":"new"}`), workspace)
	step(3, update, []byte(`{"name":"new"}`), workspace)
	step(4, "UPDATE workspace_metadata_records SET collection_order=3 WHERE workspace_key=? AND field='labels' AND record_key='fence-one'", workspace)
	step(5, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key='fence-one'", workspace)
	step(6, insert, workspace, []byte("{}"))
	const changeRoot = "UPDATE workspace_states SET data=? WHERE workspace_key=?"
	step(7, changeRoot, []byte(`{"labels":[{"id":"legacy"}]}`), workspace)
	step(7, changeRoot, []byte(`{"labels":[{"id":"legacy"}],"other":1}`), workspace)
	step(8, changeRoot, []byte(`{"labels":[{"id":"legacy"}],"_flowCollections":{"labels":"array"}}`), workspace)
	step(9, changeRoot, []byte(`{"labels":[],"_flowCollections":{"labels":"array"}}`), workspace)
	journalScalePut(t, tx, workspace, "projects", "fence-hot", map[string]string{"id": "fence-hot"})
	var hot int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM metadata_field_versions WHERE workspace_key=? AND field IN ('projects','documents','initiatives','integrationConnections')", workspace).Scan(&hot); err != nil || hot != 0 {
		t.Fatalf("hot counters: %d (%v)", hot, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := repo.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0) FROM metadata_field_versions WHERE workspace_key=? AND field='labels'", workspace).Scan(&after); err != nil || after != before {
		t.Fatalf("rollback left %d, want %d: %v", after, before, err)
	}
	return deltas
}
