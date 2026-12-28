package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestStatusHistoryCost(t *testing.T) {
	f, view := historyCostStore(t)
	q := IssueRecordQuery{Workspace: f.data.Workspace.URLKey}
	issues := make([]domain.Issue, historyPageSize)
	for _, payload := range []string{"ordinary", "long"} {
		states := seedIssueHistory(t, f, payload == "long")
		for i := range issues {
			issues[i] = domain.Issue{ID: historyIssueID(i), Team: f.data.Teams[0], State: states[1], CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		}
		read := func(ctx context.Context, old bool) (map[string][]IssueStatusInterval, error) {
			if old {
				return view.joinedInsightIntervals(ctx, q, issues, nil)
			}
			return view.IssueInsightIntervals(ctx, q, issues, nil)
		}
		compareHistoryCost(t, view, "status/"+payload, [2][]string{{"joined"}, {"transitions", "states"}}, read, func(old, current map[string][]IssueStatusInterval) {
			if len(old) != len(issues) || !reflect.DeepEqual(old, current) {
				t.Fatal("intervals differ from joined history")
			}
			for _, issue := range issues {
				rows := current[issue.ID]
				if len(rows) != 4 {
					t.Fatalf("%s: %d intervals", issue.ID, len(rows))
				}
				for i, row := range rows {
					if row.StateID != states[i%2].ID || row.StateType != states[i%2].Type {
						t.Fatalf("unexpected interval %+v", row)
					}
				}
			}
		})
	}
}

func TestStatusHistoryDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0]
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	issues := []domain.Issue{{ID: "history", Team: team, CreatedAt: base, State: domain.WorkflowState{ID: "current", Type: "completed"}}, {ID: "quiet", Team: team, CreatedAt: base, StatusChangedAt: &base}}
	states := []domain.WorkflowState{{ID: "named", Name: "Review", Type: "started"}, {ID: "global", Name: "New name", Type: "backlog"}}
	tx := beginFenceTx(t, f.SQLiteStore)
	for _, state := range []domain.WorkflowState{
		{ID: "named", Name: "Review", Type: "completed"}, {ID: "global", Name: "Renamed", Type: "started"},
		{ID: "local", TeamID: team.ID, Type: "unstarted"}, {ID: "foreign", TeamID: "different", Type: "completed"},
		{ID: "current", Type: "started"},
	} {
		journalScalePut(t, tx, ws, "states", state.ID, state)
	}
	for i, meta := range []domain.ActivityMetadata{
		{"stateBeforeId": "local", "stateId": "global", "state": "Old name"},
		{"stateId": "global", "stateType": "duplicate"},
		{"stateBeforeId": "global", "stateBeforeType": "canceled", "stateId": "deleted"},
		{"stateId": "foreign", "stateBeforeId": "deleted", "stateBeforeType": "started"},
		{"state": "Review"},
		{"state": "Removed"},
		{"stateId": "named", "stateType": "duplicate"},
		{"stateId": "local", "stateType": "started"},
		{"stateId": "deleted-again", "stateBeforeId": "local", "stateBeforeType": "completed"},
		{"stateId": "named"},
		{"stateId": "current"},
	} {
		event := domain.ActivityEvent{ID: fmt.Sprintf("history-%02d", i), Type: "issue.updated", CreatedAt: base.Add(time.Duration(i/2+1) * time.Hour), Metadata: meta}
		if err := writeContentRecord(t.Context(), tx, ws, "activity", issues[0].ID, event); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, access := range []*IssueRecordAccess{nil, {Admin: true}, {VisibleTeamIDs: []string{team.ID}}, {UserID: "guest"}} {
		q := IssueRecordQuery{Workspace: ws, Access: access}
		for _, given := range [][]domain.WorkflowState{nil, states, {{ID: "named", Name: "Review"}}} {
			want, err := f.joinedInsightIntervals(t.Context(), q, issues, given)
			if err != nil {
				t.Fatal(err)
			}
			var sql []string
			ctx := WithSQLStatementObserver(t.Context(), func(q string) { sql = append(sql, q) })
			got, err := f.IssueInsightIntervals(ctx, q, issues, given)
			if err != nil {
				t.Fatal(err)
			}
			before, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatalf("access %+v states %+v: want %s, got %s", access, given, before, after)
			}
			if len(given) == 0 && (len(sql) != 2 || strings.Contains(sql[0], "workspace_metadata_records") || !strings.Contains(sql[1], "record_key IN")) {
				t.Fatalf("expected transitions and one workflow lookup, got %v", sql)
			}
		}
	}

	// Commit a retype after draining the transitions. The fallback must
	// still see the previous type, with or without an enclosing read.
	for _, held := range []bool{false, true} {
		ctx := t.Context()
		var starts atomic.Int64
		q := IssueRecordQuery{Workspace: ws}
		want, err := f.joinedInsightIntervals(ctx, q, issues, nil)
		if err != nil {
			t.Fatal(err)
		}
		if held {
			read, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
			if err != nil {
				t.Fatal(err)
			}
			defer read.Rollback()
			ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, workspace: ws, reader: read})
		}
		changed := false
		ctx = WithSQLStatementArgsObserverForTesting(WithSQLTransactionCountForTesting(ctx, &starts), func(query string, args []any) {
			if !strings.Contains(query, "FROM workspace_metadata_records") {
				return
			}
			if changed || len(args) != 6 {
				t.Fatalf("expected one lookup for five distinct missing types, got %d arguments", len(args))
			}
			changed = true
			update := beginFenceTx(t, f.SQLiteStore)
			state := domain.WorkflowState{ID: "local", TeamID: team.ID, Type: "completed"}
			if held {
				state.Type = "started"
			}
			journalScalePut(t, update, ws, "states", state.ID, state)
			if err := update.Commit(); err != nil {
				t.Fatal(err)
			}
		})
		got, err := f.IssueInsightIntervals(ctx, q, issues, nil)
		if err != nil || !changed || !reflect.DeepEqual(want, got) || held && starts.Load() != 0 || !held && starts.Load() != 1 {
			t.Fatalf("held=%t, new transactions=%d, changed=%t, same intervals=%t, err=%v", held, starts.Load(), changed, reflect.DeepEqual(want, got), err)
		}
	}
}

func TestStatusHistoryLookupBound(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	q := IssueRecordQuery{Workspace: ws}
	issues := []domain.Issue{perfIssue(f.data, 0)}
	var rows []contentRecordRow
	for i := 0; i < 501; i++ {
		id := fmt.Sprintf("past-%03d", i)
		event := domain.ActivityEvent{ID: id, Type: "issue.updated", CreatedAt: issues[0].CreatedAt.Add(time.Duration(i) * time.Minute), Metadata: domain.ActivityMetadata{"stateId": id}}
		row, err := contentRecordRowFor(ws, "activity", issues[0].ID, event)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	writeHistoryBatch(t, f, nil, rows, false)
	want, err := f.joinedInsightIntervals(t.Context(), q, issues, nil)
	if err != nil {
		t.Fatal(err)
	}
	var statements []string
	ctx := WithSQLStatementObserver(t.Context(), func(q string) { statements = append(statements, q) })
	got, err := f.IssueInsightIntervals(ctx, q, issues, nil)
	if err != nil || len(got[issues[0].ID]) != 501 || !reflect.DeepEqual(got, want) || len(statements) != 2 || !strings.Contains(statements[1], "JOIN workspace_metadata_records") {
		t.Fatalf("large workflow: %d statements, %d intervals, err %v", len(statements), len(got[issues[0].ID]), err)
	}
}

// Reference query and interval precedence before batching workflow IDs.
func (s *SQLiteStore) joinedInsightIntervals(ctx context.Context, query IssueRecordQuery, issues []domain.Issue, states []domain.WorkflowState) (map[string][]IssueStatusInterval, error) {
	result := make(map[string][]IssueStatusInterval, len(issues))
	if len(issues) == 0 {
		return result, nil
	}
	byID := make(map[string]domain.Issue, len(issues))
	stateByID := make(map[string]domain.WorkflowState, len(states))
	for _, state := range states {
		stateByID[state.ID] = state
	}
	resolve := func(id, name, team string) string {
		if id != "" || name == "" {
			return id
		}
		for _, state := range states {
			if state.Name == name && (state.TeamID == "" || state.TeamID == team) {
				return state.ID
			}
		}
		return ""
	}
	args := []any{query.Workspace}
	marks := make([]string, len(issues))
	for i, issue := range issues {
		// Resolve team workflow types only with team access.
		if access := query.Access; access != nil && !access.Admin && !slices.Contains(access.VisibleTeamIDs, issue.Team.ID) {
			issue.Team.ID = ""
		}
		byID[issue.ID] = issue
		marks[i] = "?"
		args = append(args, issue.ID)
	}
	fields := []string{"metadata.stateId", "metadata.state", "metadata.stateBeforeId", "metadata.stateBefore", "metadata.stateType", "metadata.stateBeforeType"}
	columns := []string{"resource_id", "created_at"}
	for _, field := range fields {
		columns = append(columns, "COALESCE("+s.jsonText("a.data", field)+",'')")
	}
	// Older transitions may only carry IDs. Defer the workflow fallback
	// until exit so a recorded exit type still takes precedence.
	from := "workspace_content_records a"
	for i, alias := range []string{"wf_enter", "wf_before"} {
		from += " LEFT JOIN workspace_metadata_records " + alias + " ON " + alias + ".workspace_key=a.workspace_key AND " + alias + ".field='states' AND " +
			s.metadataRecordKeyEquals(alias+".record_key", s.jsonText("a.data", fields[2*i]))
		for _, field := range []string{"teamId", "type"} {
			columns = append(columns, "COALESCE("+s.jsonText(alias+".data", field)+",'')")
		}
	}
	fallback := make(map[string]string, len(issues))
	rows, err := s.db.QueryContext(ctx, "SELECT "+strings.Join(columns, ",")+" FROM "+from+" WHERE a.workspace_key=? AND a.kind='activity' AND resource_id IN ("+strings.Join(marks, ",")+") AND ("+s.jsonText("a.data", "metadata.stateId")+" IS NOT NULL OR "+s.jsonText("a.data", "metadata.state")+" IS NOT NULL) ORDER BY resource_id,created_at,a.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var team, current, priorTeam, prior, issueID, date, id, name, beforeID, beforeName, stateType, beforeType string
		if err := rows.Scan(&issueID, &date, &id, &name, &beforeID, &beforeName, &stateType, &beforeType, &team, &current, &priorTeam, &prior); err != nil {
			return nil, err
		}
		at, err := time.Parse(time.RFC3339Nano, date)
		if err != nil {
			return nil, err
		}
		issue := byID[issueID]
		id = resolve(id, name, issue.Team.ID)
		if id == "" {
			continue
		}
		if team != "" && team != issue.Team.ID {
			current = ""
		}
		if priorTeam != "" && priorTeam != issue.Team.ID {
			prior = ""
		}
		previous := resolve(beforeID, beforeName, issue.Team.ID)
		intervals := result[issueID]
		if len(intervals) == 0 {
			if previous != "" {
				intervals = append(intervals, IssueStatusInterval{StateID: previous, StateType: cmp.Or(beforeType, stateByID[previous].Type, prior), EnteredAt: issue.CreatedAt, ExitedAt: &at})
			}
		} else {
			last := &intervals[len(intervals)-1]
			if last.StateID == id {
				continue
			}
			if last.StateID == previous {
				last.StateType = cmp.Or(last.StateType, beforeType)
			}
			last.StateType = cmp.Or(last.StateType, stateByID[last.StateID].Type, fallback[issue.ID])
			last.ExitedAt = &at
		}
		fallback[issueID] = current
		result[issueID] = append(intervals, IssueStatusInterval{StateID: id, StateType: stateType, EnteredAt: at})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, issue := range issues {
		if intervals := result[issue.ID]; len(intervals) == 0 {
			at := issue.CreatedAt
			if issue.StatusChangedAt != nil {
				at = *issue.StatusChangedAt
			}
			result[issue.ID] = []IssueStatusInterval{{StateID: issue.State.ID, StateType: issue.State.Type, EnteredAt: at}}
		} else {
			last := &intervals[len(intervals)-1]
			if last.StateID == issue.State.ID {
				last.StateType = cmp.Or(last.StateType, issue.State.Type)
			}
			last.StateType = cmp.Or(last.StateType, stateByID[last.StateID].Type, fallback[issue.ID])
		}
	}
	return result, nil
}
