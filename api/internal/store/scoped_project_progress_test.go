package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestScopedProjectProgressDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := utcDay(time.Now())
	start := now.AddDate(0, 0, -21)
	states := progressStates(f.data)
	project := domain.ProjectSummary{ID: "selected", Name: "Selected"}
	issues := make([]domain.Issue, 1002)
	for i := range issues {
		id := fmt.Sprintf("progress-%04d", len(issues)-i)
		issues[i] = domain.Issue{ID: id, Number: i + 1, Identifier: id, Version: 1, Title: id, Team: f.data.Teams[0],
			State: states["state_done"], Creator: f.data.Viewer, Project: &project, Estimate: new(2.0), CreatedAt: start, UpdatedAt: now}
	}
	issues[0].ArchivedAt = &now
	issues[1001].Project = &domain.ProjectSummary{ID: "other", Name: "Other"}
	for batch := range slices.Chunk(issues, 1000) {
		if err := f.importIssueRecordBatch(ctx, tx, ws, batch); err != nil {
			t.Fatal(err)
		}
	}
	// Insert ties in reverse order on two issues. The first transition
	// in ID order determines the estimate for earlier weekly samples.
	for _, i := range []int{0, 1000} {
		id := issues[i].ID
		for _, n := range []int{7, 3} {
			event := domain.ActivityEvent{ID: fmt.Sprintf("%s-%d", id, n), Type: "issue.updated", CreatedAt: now.AddDate(0, 0, -5),
				Metadata: domain.ActivityMetadata{"estimateBefore": fmt.Sprint(n), "stateBeforeId": "state_todo"}}
			if err := writeContentRecord(ctx, tx, ws, "activity", id, event); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Neither a creation-day activity nor another project's activity
	// should reach the decoder.
	const insert = `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,'activity',?,?,?,?)`
	for _, row := range []struct {
		id string
		at time.Time
	}{{issues[0].ID, start}, {issues[1001].ID, now}} {
		if _, err := tx.ExecContext(ctx, insert, ws, row.id, row.id+"-ignored", row.at.Format(issueRecordTimestamp), []byte("{")); err != nil {
			t.Fatal(err)
		}
	}

	rebuild := func(scoped bool, wantReads int) domain.Project {
		t.Helper()
		read := ctx
		if scoped {
			read = WithMutationScope(ctx, MutationScope{IssueIDs: []string{issues[0].ID}})
		}
		reads := 0
		read = WithSQLStatementObserver(read, func(q string) {
			if strings.HasPrefix(q, "SELECT a.resource_id,a.data ") {
				reads++
				if scoped && reads == 1 {
					// Model a move committed after the issue read. Replay still
					// needs the transitions for the original set of issue IDs.
					if _, err := tx.ExecContext(ctx, `UPDATE issue_records SET project_id='other' WHERE workspace_key=? AND id=?`, ws, issues[0].ID); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
		p := domain.Project{ID: project.ID}
		changed, err := rebuildProjectProgress(read, tx, ws, &f.data, &p, states, now)
		if err != nil || !changed || len(p.ProgressHistory) < 2 {
			t.Fatalf("scoped=%t changed=%t points=%d err=%v", scoped, changed, len(p.ProgressHistory), err)
		}
		if reads != wantReads {
			t.Errorf("scoped=%t activity reads=%d want %d", scoped, reads, wantReads)
		}
		return p
	}
	want := rebuild(false, 3)
	if first := want.ProgressHistory[0]; first.ScopeCount != 1001 || first.CompletedIssueCount != 999 || first.ScopeEstimate != 2004 {
		t.Fatalf("unexpected reference point %+v", first)
	}
	if got := rebuild(true, 1); !sameProjectProgressHistories(got, want) {
		t.Fatalf("scoped history %v differs from batched history %v", got.ProgressHistory, want.ProgressHistory)
	}
	if f.dialect == "sqlite" {
		// Restore the moved issue and include a legacy key in the selection.
		// Its bytes must survive the activity lookup.
		id := "legacy\x00key"
		for _, q := range []string{
			"UPDATE issue_records SET project_id='selected',id=? WHERE workspace_key=? AND id=?",
			"UPDATE workspace_content_records SET resource_id=? WHERE workspace_key=? AND resource_id=?",
		} {
			if _, err := tx.ExecContext(ctx, q, id, ws, issues[0].ID); err != nil {
				t.Fatal(err)
			}
		}
		issues[0].ID = id
		want := rebuild(false, 3)
		if got := rebuild(true, 3); !sameProjectProgressHistories(got, want) {
			t.Fatal("scoped history differs for a legacy SQLite issue key")
		}
	}
}
