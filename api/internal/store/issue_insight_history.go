package store

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

type IssueStatusInterval struct {
	StateID   string     `json:"stateId"`
	StateType string     `json:"stateType,omitempty"`
	EnteredAt time.Time  `json:"enteredAt"`
	ExitedAt  *time.Time `json:"exitedAt,omitempty"`
}

// Read transitions and missing workflow types on one snapshot of an authorized page.
func (s *SQLiteStore) IssueInsightIntervals(ctx context.Context, query IssueRecordQuery, issues []domain.Issue, states []domain.WorkflowState) (map[string][]IssueStatusInterval, error) {
	result := make(map[string][]IssueStatusInterval, len(issues))
	if len(issues) == 0 {
		return result, nil
	}
	tx, held := heldWorkspaceReader(ctx, s, query.Workspace)
	if !held {
		var err error
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}
	type origin struct {
		ID        string
		Team      domain.Team
		CreatedAt time.Time
	}
	byID := make(map[string]origin, len(issues))
	// Untyped name matches need the original join on the recorded ID.
	joined := false
	stateByID := make(map[string]domain.WorkflowState, len(states))
	for _, state := range states {
		stateByID[state.ID] = state
		joined = joined || state.Type == ""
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
		byID[issue.ID] = origin{issue.ID, issue.Team, issue.CreatedAt}
		marks[i] = "?"
		args = append(args, issue.ID)
	}
	fields := []string{"metadata.stateId", "metadata.state", "metadata.stateBeforeId", "metadata.stateBefore", "metadata.stateType", "metadata.stateBeforeType"}
retry:
	columns := []string{"resource_id", "created_at"}
	for _, field := range fields {
		columns = append(columns, "COALESCE("+s.jsonText("a.data", field)+",'')")
	}
	// Older transitions may only carry IDs. Defer the workflow fallback
	// until exit so a recorded exit type still takes precedence.
	from := "workspace_content_records a"
	for i, alias := range []string{"wf_enter", "wf_before"} {
		if !joined {
			break
		}
		from += " LEFT JOIN workspace_metadata_records " + alias + " ON " + alias + ".workspace_key=a.workspace_key AND " + alias + ".field='states' AND " +
			s.metadataRecordKeyEquals(alias+".record_key", s.jsonText("a.data", fields[2*i]))
		for _, field := range []string{"teamId", "type"} {
			columns = append(columns, "COALESCE("+s.jsonText(alias+".data", field)+",'')")
		}
	}
	fallback := make(map[string]string, len(issues))
	type workflow struct{ team, kind string }
	missing := map[string]workflow{}
	rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(columns, ",")+" FROM "+from+" WHERE a.workspace_key=? AND a.kind='activity' AND resource_id IN ("+strings.Join(marks, ",")+") AND ("+s.jsonText("a.data", "metadata.stateId")+" IS NOT NULL OR "+s.jsonText("a.data", "metadata.state")+" IS NOT NULL) ORDER BY resource_id,created_at,a.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var team, current, priorTeam, prior, issueID, date, id, name, beforeID, beforeName, stateType, beforeType string
		dest := [...]any{&issueID, &date, &id, &name, &beforeID, &beforeName, &stateType, &beforeType, &team, &current, &priorTeam, &prior}
		if err := rows.Scan(dest[:len(columns)]...); err != nil {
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
	for _, intervals := range result {
		for _, in := range intervals {
			if !joined && in.StateType == "" && stateByID[in.StateID].Type == "" {
				missing[in.StateID] = workflow{}
			}
			if len(missing) > 500 {
				clear(result)
				joined = true
				goto retry
			}
		}
	}
	if len(missing) > 0 {
		clause, ids := bindList("record_key", sortedKeys(missing))
		rows, err := tx.QueryContext(ctx, "SELECT record_key,COALESCE("+s.jsonText("data", "teamId")+",''),COALESCE("+s.jsonText("data", "type")+",'') FROM workspace_metadata_records WHERE workspace_key=? AND field='states' AND "+clause, append([]any{query.Workspace}, ids...)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var key, team, kind string
			if err := rows.Scan(&key, &team, &kind); err != nil {
				return nil, err
			}
			missing[key] = workflow{team, kind}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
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
			for i, interval := range intervals {
				if state := missing[interval.StateID]; state.team == "" || state.team == byID[issue.ID].Team.ID {
					intervals[i].StateType = cmp.Or(interval.StateType, state.kind)
				}
			}
		}
	}
	return result, nil
}
