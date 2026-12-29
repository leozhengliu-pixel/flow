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

// Call only with a bounded, authorized query page. Read transition metadata in
// one query, without loading comments, actors, descriptions or workspace state.
func (s *SQLiteStore) IssueInsightIntervals(ctx context.Context, query IssueRecordQuery, issues []domain.Issue, states []domain.WorkflowState) (map[string][]IssueStatusInterval, error) {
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
