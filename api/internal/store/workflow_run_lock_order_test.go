package store

import (
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A workflow holds the target issue while an edit holds a project row.
// Unrelated project drift must not delay the edit.
func TestWorkflowRunGivesWayToAnIssueEdit(t *testing.T) {
	f, view, workspace := coldDecodeFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	const project = "cd-project-000"
	seed := issueRowCopyFixture{scaleFixture: f, workspace: workspace, member: f.data.Viewer, teamA: f.data.Teams[0], stateA1: f.data.States[0]}
	issue := seed.seedIssue(t, "lock-order-target", 9700, nil).ID
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	// An issue that only SQL knows moves the project's count.
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,priority,assignee_id,project_id,creator_id,cycle_id,parent_id,sort_order,title,archived,version,created_at,updated_at,collection_order,data) VALUES(?,'lock-order-issue','LO-1','','','',0,'',?,'','','',0,'',0,0,'','',1,'{}')`, workspace, project); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		err    error
		waited time.Duration
	}
	edited, started := make(chan outcome, 1), false
	ctx, trace := newMutationTrace(t.Context(), time.Now())
	ctx = WithSQLStatementObserver(ctx, func(string) {
		if started || !strings.Contains(string(debug.Stack()), ").workflowRunCommit(") {
			return
		}
		started = true
		tx, err := f.db.DB.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var data []byte
		if err := tx.QueryRowContext(t.Context(), rewriteSQL(`SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=? FOR SHARE`, f.dialect), workspace, project).Scan(&data); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			query := `SELECT data FROM issue_records WHERE workspace_key=? AND id=? FOR UPDATE`
			var waited time.Duration
			dest := []any{&data}
			if f.dialect == "postgres" {
				// Read the server clock after locking the row. Client scheduling
				// and the return trip are outside the edit's lock wait.
				query = `WITH locked_issue AS MATERIALIZED (` + query + `)
					SELECT data, (EXTRACT(EPOCH FROM (clock_timestamp() - statement_timestamp())) * 1000000000)::bigint
					FROM locked_issue`
				dest = append(dest, &waited)
			}
			begin := time.Now()
			err := tx.QueryRowContext(t.Context(), rewriteSQL(query, f.dialect), workspace, issue).Scan(dest...)
			if f.dialect != "postgres" {
				waited = time.Since(begin)
			}
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
			edited <- outcome{err, waited}
		}()
		if !awaitRowLockWait(t, f.SQLiteStore, done) {
			t.Error("the edit finished before waiting for the workflow issue lock")
		}
	})
	var closes []func()
	output := WithMetadataOutputOwner(ctx, func(close func()) bool {
		closes = append(closes, close)
		return true
	})
	defer func() {
		for _, close := range closes {
			close()
		}
	}()
	err := view.MutateWorkflowRun(output, workspace, "ci-flow-0", "issue", issue, nil, func(data *domain.Bootstrap) error {
		data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{ID: "lock-order-run", WorkflowID: "ci-flow-0", Trigger: "manual", Status: "succeeded", Attempt: 1})
		return nil
	})
	if err != nil || !started {
		t.Fatalf("run: %v; edit started: %t", err, started)
	}
	edit := <-edited
	t.Logf("the edit waited %v", edit.waited)
	if f.dialect == "postgres" {
		// The observed lock cycle must end with the workflow giving way
		// and then committing a retry, even on a slow database.
		yielded, committed := false, false
		for _, stage := range trace.stages {
			switch stage.name {
			case "lock-order-retry":
				yielded = true
			case "commit":
				committed = yielded
			}
		}
		if edit.err != nil || !committed || (measureStoreLatency(t) && edit.waited > 700*time.Millisecond) {
			t.Fatalf("edit waited %v: %v, workflow committed after yielding=%t", edit.waited, edit.err, committed)
		}
	}
	if edit.err != nil && !databaseDeadlock(edit.err) {
		t.Fatal(edit.err)
	}
	var runs int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='workflowRuns' AND record_key='lock-order-run'`, workspace).Scan(&runs); err != nil || runs != 1 {
		t.Fatalf("stored runs: %d, %v", runs, err)
	}
}

// The short wait covers only the locks that an edit takes in the other
// order. A longer wait at the commit must not make the run do its work again.
func TestWorkflowRunWaitsAtTheCommit(t *testing.T) {
	f, view, workspace := coldDecodeFixture(t)
	if f.dialect != "postgres" {
		t.Skip("only PostgreSQL gives way after a short wait")
	}
	for shard := range cacheRevisionShards {
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,?,0) ON CONFLICT(workspace_key,kind,shard) DO NOTHING`, workspace, cacheKindMetadata, shard); err != nil {
			t.Fatal(err)
		}
	}
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	released, started := make(chan error, 1), false
	ctx := WithSQLStatementObserver(t.Context(), func(string) {
		if started || !strings.Contains(string(debug.Stack()), ").workflowRunCommit(") {
			return
		}
		started = true
		tx, err := f.db.DB.BeginTx(t.Context(), nil)
		if err != nil {
			t.Error(err)
			return
		}
		held, err := tx.ExecContext(t.Context(), rewriteSQL(`UPDATE workspace_cache_revisions SET revision=revision WHERE workspace_key=? AND kind=?`, f.dialect), workspace, cacheKindMetadata)
		if err != nil {
			t.Error(err)
			_ = tx.Rollback()
			return
		}
		if n, err := held.RowsAffected(); err != nil || n != cacheRevisionShards {
			t.Errorf("held %d revisions: %v", n, err)
		}
		go func() {
			time.Sleep(time.Second)
			released <- tx.Rollback()
		}()
	})
	var closes []func()
	output := WithMetadataOutputOwner(ctx, func(close func()) bool {
		closes = append(closes, close)
		return true
	})
	defer func() {
		for _, close := range closes {
			close()
		}
	}()
	calls, begin := 0, time.Now()
	err := view.MutateWorkflowRun(output, workspace, "ci-flow-0", "", "", nil, func(data *domain.Bootstrap) error {
		calls++
		data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{ID: "commit-wait-run", WorkflowID: "ci-flow-0", Trigger: "manual", Status: "succeeded", Attempt: 1})
		return nil
	})
	if err != nil || !started {
		t.Fatalf("run: %v; revisions held: %t", err, started)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(begin); calls != 1 || waited < time.Second {
		t.Fatalf("the run did its work %d times in %v", calls, waited)
	}
}
