package store

import (
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A workflow run locks its issue before the projects whose counts moved. An
// issue edit locks them in the other order. The edit must neither fail nor
// wait until the database finds the cycle.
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
		var data []byte
		if err := tx.QueryRowContext(t.Context(), rewriteSQL(`SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=? FOR SHARE`, f.dialect), workspace, project).Scan(&data); err != nil {
			t.Error(err)
			_ = tx.Rollback()
			return
		}
		go func() {
			begin := time.Now()
			err := tx.QueryRowContext(t.Context(), rewriteSQL(`SELECT data FROM issue_records WHERE workspace_key=? AND id=? FOR UPDATE`, f.dialect), workspace, issue).Scan(&data)
			waited := time.Since(begin)
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
			edited <- outcome{err, waited}
		}()
		time.Sleep(50 * time.Millisecond)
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
	if f.dialect == "postgres" && (edit.err != nil || edit.waited > 700*time.Millisecond) {
		t.Fatalf("the edit waited %v: %v", edit.waited, edit.err)
	}
	if edit.err != nil && !databaseDeadlock(edit.err) {
		t.Fatal(edit.err)
	}
	var runs int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='workflowRuns' AND record_key='lock-order-run'`, workspace).Scan(&runs); err != nil || runs != 1 {
		t.Fatalf("stored runs: %d, %v", runs, err)
	}
}
