package store

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRecordFenceFieldCapture(t *testing.T) {
	f := journalScaleDatabase(t)
	exerciseFieldCapture(t, f.SQLiteStore, f.data.Workspace.URLKey)
}

// An older PostgreSQL replica replaces the journal triggers it knows with its
// own bodies on every start, which do not count field versions.
func TestRecordFenceFieldCaptureSurvivesOlderReplica(t *testing.T) {
	f := openPostgresCaptureFixture(t)
	specs := recordJournalTriggerSpecs("postgres")
	for _, second := range specs {
		name, split := strings.CutPrefix(second.name, "flow_rjf_")
		if !split {
			continue
		}
		field := metadataRootVersionTrigger("postgres", second.event)
		if second.table == "workspace_metadata_records" {
			row := "NEW"
			if second.event == "DELETE" {
				row = "OLD"
			}
			field = metadataFieldVersionTrigger("postgres", second.event, row)
		}
		rest, counted := strings.CutPrefix(second.body, field)
		index := slices.IndexFunc(specs, func(spec recordJournalTrigger) bool { return spec.name == "flow_rj_"+name })
		if !counted || index < 0 {
			t.Fatalf("%s does not start with the field versions of a known trigger", second.name)
		}
		older := specs[index]
		older.body += rest
		if err := f.installRecordJournalTrigger(t.Context(), older); err != nil {
			t.Fatal(err)
		}
	}
	exerciseFieldCapture(t, f.SQLiteStore, f.data.Workspace.URLKey)
	before := readPolicyCounters(t, f)
	if _, err := f.db.DB.ExecContext(t.Context(), privateTeamSQL, f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	if after := readPolicyCounters(t, f); after[0] <= before[0] || after[1] <= before[1] {
		t.Fatalf("field version and epoch before=%v after=%v", before, after)
	}
}

const privateTeamSQL = `UPDATE workspace_metadata_records SET data=convert_to(jsonb_set(convert_from(data,'UTF8')::jsonb,'{private}','true')::text,'UTF8')
	WHERE workspace_key=$1 AND field='teams' AND record_key=(SELECT MIN(record_key) FROM workspace_metadata_records WHERE workspace_key=$1 AND field='teams')`

func openPostgresCaptureFixture(t *testing.T) scaleFixture {
	t.Helper()
	config := preparationDatabase(t)
	if config.Driver != "postgres" {
		t.Skip("only PostgreSQL splits these triggers")
	}
	return openJournalScaleDatabase(t, config)
}

// readPolicyCounters returns the version of the teams field and the epoch.
func readPolicyCounters(t *testing.T, f scaleFixture) [2]int64 {
	t.Helper()
	var counters [2]int64
	if err := f.db.DB.QueryRowContext(t.Context(), `SELECT
		COALESCE((SELECT version FROM metadata_field_versions WHERE workspace_key=$1 AND field='teams'),0),
		COALESCE((SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=$2),0)`,
		f.data.Workspace.URLKey, f.data.Workspace.ID).Scan(&counters[0], &counters[1]); err != nil {
		t.Fatal(err)
	}
	return counters
}

// A policy change locks the field version before the epoch, like every writer
// that checks both. In the other order the two wait for each other.
func TestPolicyChangeLocksFieldVersionBeforeEpoch(t *testing.T) {
	for name, change := range map[string]string{
		"record": privateTeamSQL,
		"root": `UPDATE workspace_states SET data=convert_to(jsonb_set(convert_from(data,'UTF8')::jsonb,'{teams}','[{"id":"inline-team","private":true}]')::text,'UTF8')
			WHERE workspace_key=$1`,
	} {
		t.Run(name, func(t *testing.T) {
			f := openPostgresCaptureFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
			if _, err := f.db.DB.ExecContext(ctx, `INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES($1,'teams',1) ON CONFLICT DO NOTHING`, workspace); err != nil {
				t.Fatal(err)
			}
			before := readPolicyCounters(t, f)
			writer, err := f.db.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			var pid int
			if err := writer.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM metadata_field_versions WHERE workspace_key=$1 AND field='teams' FOR UPDATE`, workspace).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			changed := make(chan error, 1)
			go func() {
				_, err := f.db.DB.ExecContext(ctx, change, workspace)
				changed <- err
			}()
			for blocked := false; !blocked; {
				select {
				case err := <-changed:
					t.Fatalf("policy change did not wait for the field version: %v", err)
				case <-time.After(5 * time.Millisecond):
				}
				if err := f.db.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
			}
			var epoch int64
			if err := writer.QueryRowContext(ctx, `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=$1 FOR UPDATE NOWAIT`, id).Scan(&epoch); err != nil {
				t.Fatalf("the waiting policy change already holds the epoch: %v", err)
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-changed; err != nil {
				t.Fatal(err)
			}
			if after := readPolicyCounters(t, f); after != [2]int64{before[0] + 1, before[1] + 1} {
				t.Fatalf("field version and epoch before=%v after=%v, want one step each", before, after)
			}
		})
	}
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
