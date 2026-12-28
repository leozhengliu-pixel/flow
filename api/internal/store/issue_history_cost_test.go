package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

const (
	historyIssueCount = 20_000
	historyPageSize   = 500
	historyCycle      = "history-cycle"
)

func historyIssueID(i int) string { return fmt.Sprintf("history-%05d", i) }

// Two transitions per issue plus a third on the first 10,000. Widen just
// the first insight page in place for the second run. The cycle scan then
// sees those same 1,500 long activities among 48,500 ordinary ones.
func seedIssueHistory(t *testing.T, f scaleFixture, wide bool) []domain.WorkflowState {
	t.Helper()
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	team := f.data.Teams[0]
	states := []domain.WorkflowState{
		{ID: "history-ready", TeamID: team.ID, Name: "Ready", Type: "unstarted"},
		{ID: "history-started", TeamID: team.ID, Name: "Started", Type: "started"},
	}
	count, description := historyIssueCount, "Changed the issue description."
	if wide {
		count, description = historyPageSize, strings.Repeat("Long issue body.", 1024)
		for i := range states {
			states[i].Description = strings.Repeat("Workflow", 1024)
		}
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	for i := range states {
		journalScalePut(t, tx, ws, "states", states[i].ID, states[i])
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	batchSize := historyPageSize
	if wide {
		batchSize = 100
	}
	for start := 0; start < count; start += batchSize {
		var issues []domain.Issue
		var rows []contentRecordRow
		for i := start; i < start+batchSize; i++ {
			id := historyIssueID(i)
			steps := 2
			if i < 10_000 {
				steps++
			}
			issue := domain.Issue{ID: id, Number: i + 1, Identifier: fmt.Sprintf("HIST-%d", i+1), Title: id,
				Team: team, State: states[steps%2], Creator: f.data.Viewer, Version: 1, CreatedAt: base, UpdatedAt: base.Add(time.Duration(steps) * time.Hour)}
			cycle := historyCycle
			switch {
			case i >= 16_000:
				cycle = "another-cycle"
			case i >= 6000 && i < 10_000:
				issue.Team = domain.Team{ID: "other-team", Key: "OTHER", Private: true}
			case i >= 2000 && i < 6000:
				issue.CycleID = &cycle
			}
			if !wide {
				issues = append(issues, issue)
			}
			for step := 0; step < steps; step++ {
				before, next := states[step%2], states[(step+1)%2]
				meta := domain.ActivityMetadata{"stateId": next.ID, "state": next.Name, "stateBeforeId": before.ID, "stateBefore": before.Name, "description": description}
				if i%2 == 0 {
					meta["stateType"], meta["stateBeforeType"] = next.Type, before.Type
				}
				if step == 0 {
					meta["initialCycle"] = cycle
				} else if step == 1 {
					if issue.CycleID != nil {
						meta["cycle"] = cycle
					} else {
						meta["cycleBefore"] = cycle
					}
				}
				event := domain.ActivityEvent{ID: fmt.Sprintf("%s-%d", id, step), Type: "issue.updated", Actor: f.data.Viewer,
					CreatedAt: base.Add(time.Duration(step+1) * time.Hour), Metadata: meta}
				row, err := contentRecordRowFor(ws, "activity", id, event)
				if err != nil {
					t.Fatal(err)
				}
				row.insertOnly = !wide
				rows = append(rows, row)
			}
		}
		writeHistoryBatch(t, f, issues, rows, wide)
	}

	for query, want := range map[string]int{
		"SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id LIKE 'history-%'":                                          historyIssueCount,
		"SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND resource_id LIKE 'history-%'": 50_000,
	} {
		var n int
		if err := f.db.QueryRowContext(ctx, query, ws).Scan(&n); err != nil || n != want {
			t.Fatalf("history fixture: got %d, want %d: %v", n, want, err)
		}
	}
	analyzeHistory(t, f, "workspace_metadata_records", "issue_records", "workspace_content_records", "issue_activity_cycles")
	return states
}

func writeHistoryBatch(t *testing.T, f scaleFixture, issues []domain.Issue, rows []contentRecordRow, wide bool) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.batchIssueJournal = true
	for batch := range slices.Chunk(issues, 100) {
		var args []any
		for _, issue := range batch {
			values, err := issueRecordValues(f.data.Workspace.URLKey, issue)
			if err != nil {
				t.Fatal(err)
			}
			args = append(args, values...)
		}
		tuples := strings.Repeat(issueRecordValuesSQL+",", len(batch)-1) + issueRecordValuesSQL
		if _, err := tx.ExecContext(ctx, issueRecordInsert+tuples, args...); err != nil {
			t.Fatal(err)
		}
	}
	size := contentRecordWriteBatchSize
	if wide {
		size = 32
	}
	for batch := range slices.Chunk(rows, size) {
		if err := writeContentRecordRows(ctx, tx, batch); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
