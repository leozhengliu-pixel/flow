package store

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestFormerCycleCost(t *testing.T) {
	f, view := historyCostStore(t)
	ws := f.data.Workspace.URLKey
	query := IssueRecordQuery{Workspace: ws, Archived: "all", AllowedTeamIDs: []string{f.data.Teams[0].ID}}
	// The graph has 4,000 current issues. Ask for one extra former ID to
	// tell whether the remaining 6,000 slots cover all the former issues.
	const limit = 10_000 - 4000 + 1
	read := func(ctx context.Context, old bool) ([]string, error) {
		if old {
			return view.joinedFormerCycleIDs(ctx, query, historyCycle, limit)
		}
		return view.FormerCycleIssueIDs(ctx, query, historyCycle, limit)
	}
	all := make([]string, 16_000)
	for i := range all {
		all[i] = historyIssueID(i)
	}
	// Both readers must filter current members and other teams before LIMIT.
	former := slices.Delete(all, 2000, 10_000)[:limit]
	check := func(old, current []string) {
		if !slices.Equal(old, former) || !slices.Equal(current, former) {
			t.Fatalf("former issue order or membership differs: old %d, current %d, want %d", len(old), len(current), len(former))
		}
	}
	for _, payload := range []string{"ordinary", "long"} {
		seedIssueHistory(t, f, payload == "long")
		for _, path := range []string{"indexed", "incomplete"} {
			ready := path == "indexed"
			complete := 0
			if ready {
				complete = 1
			}
			if _, err := f.db.ExecContext(t.Context(), "UPDATE issue_activity_cycles_migrations SET complete=? WHERE workspace_key=?", complete, ws); err != nil {
				t.Fatal(err)
			}
			if f.contentActivityCyclesReady(t.Context(), ws) != ready {
				t.Fatalf("expected %s cycle history", path)
			}
			analyzeHistory(t, f, "issue_activity_cycles_migrations")
			if ready && payload == "ordinary" {
				// Inspect the exact statements outside the timed runs.
				for _, old := range []bool{true, false} {
					var sql string
					var params []any
					ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
						sql, params = q, slices.Clone(args)
					})
					reader := f.FormerCycleIssueIDs
					if old {
						reader = f.joinedFormerCycleIDs
					}
					if _, err := reader(ctx, query, historyCycle, limit); err != nil {
						t.Fatal(err)
					}
					explain := map[string]string{"sqlite": "EXPLAIN QUERY PLAN ", "mysql": "EXPLAIN ANALYZE ", "postgres": "EXPLAIN (ANALYZE, FORMAT JSON) "}[f.dialect]
					lines, err := sharedLookupRows(t.Context(), f.SQLiteStore, explain+sql, params)
					if err != nil {
						t.Fatal(err)
					}
					plan := strings.Join(lines, " ")
					t.Logf("%s indexed former old=%t %s", f.dialect, old, plan)
					if f.dialect == "sqlite" && !old && (!strings.Contains(plan, "COVERING INDEX issue_records_search_visibility_idx") || !strings.Contains(plan, "COVERING INDEX issue_records_cycle_idx")) {
						t.Fatal("expected covered visibility and membership checks")
					}
				}
			}
			compareHistoryCost(t, view, "former/"+payload+"/"+path, [2][]string{{"marker", "ids"}, {"marker", "ids"}}, read, check)
		}
	}
}

func TestFormerCycleDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team, cycle := f.data.Workspace.URLKey, f.data.Teams[0].ID, historyCycle
	var issues []domain.Issue
	var rows []contentRecordRow
	for i := range 8 {
		issue := perfIssue(f.data, i)
		issue.ID = historyIssueID(i)
		switch i {
		case 1:
			issue.CycleID = &cycle
		case 2, 3:
			issue.Team.ID = "hidden"
		case 4:
			issue.ArchivedAt = &issue.CreatedAt
		case 5:
			other := "different"
			issue.CycleID = &other
		}
		if i != 0 {
			issues = append(issues, issue)
		}
		if i == 7 {
			continue
		}
		for j, field := range []string{"initialCycle", "cycleBefore"} {
			event := domain.ActivityEvent{ID: fmt.Sprintf("moved-%d-%d", i, j), Type: "issue.updated", CreatedAt: issue.CreatedAt, Metadata: domain.ActivityMetadata{field: cycle}}
			row, err := contentRecordRowFor(ws, "activity", issue.ID, event)
			if err != nil {
				t.Fatal(err)
			}
			rows = append(rows, row)
		}
	}
	writeHistoryBatch(t, f, issues, rows, false)
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role) VALUES(?,?,'user',?,'viewer')", ws, historyIssueID(3), f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	data := f.data
	data.Releases = []domain.Release{{ID: "release", SlugID: "release-slug", IssueIDs: []string{historyIssueID(1), historyIssueID(2), historyIssueID(5), historyIssueID(7)}}}
	access := &IssueRecordAccess{UserID: data.Viewer.ID, WorkspaceID: data.Workspace.ID, VisibleTeamIDs: []string{team}}
	for _, indexed := range []bool{true, false} {
		if !indexed {
			if _, err := f.db.ExecContext(t.Context(), "DELETE FROM issue_activity_cycles_migrations WHERE workspace_key=?", ws); err != nil {
				t.Fatal(err)
			}
		}
		read, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer read.Rollback()
		ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: ws, reader: read, metadata: data})
		for _, tc := range []struct {
			q   IssueRecordQuery
			ids []int
		}{
			{IssueRecordQuery{Archived: "all", AllowedTeamIDs: []string{team}}, []int{4, 5, 6}},
			{IssueRecordQuery{Archived: "all", AllowedTeamIDs: []string{}}, nil},
			{IssueRecordQuery{Archived: "all", Access: access}, []int{3, 4, 5, 6}},
			{IssueRecordQuery{Archived: "all", Access: access, ReleaseIDs: []string{"release-slug"}}, []int{5}},
			{IssueRecordQuery{Archived: "all", Access: &IssueRecordAccess{Admin: true}}, []int{2, 3, 4, 5, 6}},
			{IssueRecordQuery{Archived: "false", AllowedTeamIDs: []string{team}}, []int{5, 6}},
			{IssueRecordQuery{Archived: "all", Filter: IssueFilter{Field: "id", Operator: "in", Values: []string{historyIssueID(1), historyIssueID(6)}}}, []int{6}},
		} {
			tc.q.Workspace = ws
			for _, limit := range []int{0, 1, 2, 10} {
				want, err := f.joinedFormerCycleIDs(ctx, tc.q, cycle, limit)
				if err != nil {
					t.Fatal(err)
				}
				var sql []string
				observed := WithSQLStatementObserver(ctx, func(q string) { sql = append(sql, q) })
				got, err := f.FormerCycleIssueIDs(observed, tc.q, cycle, limit)
				var expected []string
				for _, id := range tc.ids[:min(limit, len(tc.ids))] {
					expected = append(expected, historyIssueID(id))
				}
				if err != nil || !reflect.DeepEqual(got, want) || !slices.Equal(got, expected) {
					t.Fatalf("indexed=%t limit=%d: want %v, old %v, got %v, err=%v", indexed, limit, expected, want, got, err)
				}
				if limit == 0 && len(sql) != 0 || limit > 0 && len(sql) != 2 {
					t.Fatalf("limit %d: %d statements", limit, len(sql))
				}
				if limit > 0 {
					if strings.Contains(sql[1], "FROM issue_activity_cycles ") != indexed {
						t.Fatal("wrong cycle history source")
					}
					covered := indexed && tc.q.Archived == "all" && issueFilterEmpty(tc.q.Filter) && f.dialect != "postgres"
					if strings.Contains(sql[1], "issue_records_cycle_idx") != covered {
						t.Errorf("indexed=%t, expected indexed membership=%t: %s", indexed, covered, sql[1])
					}
				}
			}
		}
		if err := read.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

// Reference selection before checking current membership through the cycle index.
func (s *SQLiteStore) joinedFormerCycleIDs(ctx context.Context, q IssueRecordQuery, cycleID string, remaining int) ([]string, error) {
	if remaining <= 0 {
		return nil, nil
	}
	if err := s.applyIssueRecordScope(ctx, &q); err != nil {
		return nil, err
	}
	prefix, params, from, where, args, err := s.issueRecordSelection(ctx, q)
	if err != nil {
		return nil, err
	}
	history, values := s.cycleHistorySelection(ctx, q.Workspace, cycleID)
	// Drive ordinary lookups from the cycle index, including on a newly imported workspace.
	if from == "issue_records i" && s.dialect == "mysql" {
		from = "(" + history + ") former STRAIGHT_JOIN issue_records i ON i.id=former.issue_id"
	} else if from == "issue_records i" && s.dialect == "sqlite" {
		from = "(" + history + ") former CROSS JOIN issue_records i ON i.id=former.issue_id"
	} else {
		from += " JOIN (" + history + ") former ON former.issue_id=i.id"
	}
	params = append(params, values...)
	query := prefix + "SELECT i.id FROM " + from + " WHERE " + where + " AND (i.cycle_id IS NULL OR i.cycle_id<>?) ORDER BY i.id LIMIT ?"
	return s.cycleHistoryRows(ctx, query, append(append(params, args...), cycleID, remaining)...)
}
