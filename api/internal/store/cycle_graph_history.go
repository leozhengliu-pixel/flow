package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// CycleHistoryIssueIDs lists issues whose recorded activity ever moved them
// into or out of the cycle. Issues removed mid-cycle are no longer found by a
// cycle_id filter, so the scope history has to start from the activity log.
// Callers must still load the returned IDs through an authorized issue query.
func (s *SQLiteStore) CycleHistoryIssueIDs(ctx context.Context, workspace, cycleID string) ([]string, error) {
	query, args := s.cycleHistorySelection(ctx, workspace, cycleID)
	return s.cycleHistoryRows(ctx, query, args...)
}

// FormerCycleIssueIDs spends the remaining graph slots only on readable
// issues that still exist and have left the cycle. Count IDs before loading bodies.
func (s *SQLiteStore) FormerCycleIssueIDs(ctx context.Context, q IssueRecordQuery, cycleID string, remaining int) ([]string, error) {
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
	if from == "issue_records i" && strings.Contains(history, "FROM issue_activity_cycles ") && q.Archived == "all" && issueFilterEmpty(q.Filter) && (s.dialect == "mysql" || s.dialect == "sqlite") {
		plan := issueForestPlan{dialect: s.dialect}
		from = "(" + history + ") former " + map[string]string{"mysql": "STRAIGHT_JOIN", "sqlite": "CROSS JOIN"}[s.dialect] + " " + plan.indexedTable("issue_records", "i", "issue_records_search_visibility_idx") + " ON i.id=former.issue_id"
		query := prefix + "SELECT i.id FROM " + from + " WHERE " + where + " AND NOT EXISTS (SELECT 1 FROM " + plan.indexedTable("issue_records", "c", "issue_records_cycle_idx") + " WHERE c.workspace_key=i.workspace_key AND c.cycle_id=? AND c.id=i.id) ORDER BY i.id LIMIT ?"
		return s.cycleHistoryRows(ctx, query, append(append(append(params, values...), args...), cycleID, remaining)...)
	}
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

func (s *SQLiteStore) cycleHistorySelection(ctx context.Context, workspace, cycleID string) (string, []any) {
	if s.contentActivityCyclesReady(ctx, workspace) {
		return "SELECT DISTINCT issue_id FROM issue_activity_cycles WHERE workspace_key=? AND cycle_id=?", []any{workspace, cycleID}
	}
	// Before the workspace backfill completes, use the original activity records.
	cycle, before, initial := s.jsonText("data", "metadata.cycle"), s.jsonText("data", "metadata.cycleBefore"), s.jsonText("data", "metadata.initialCycle")
	return "SELECT DISTINCT resource_id AS issue_id FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND (" + cycle + "=? OR " + before + "=? OR " + initial + "=?)", []any{workspace, cycleID, cycleID, cycleID}
}

func (s *SQLiteStore) cycleHistoryRows(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *SQLiteStore) contentActivityCyclesReady(ctx context.Context, workspace string) bool {
	var complete int
	return s.db.QueryRowContext(ctx, `SELECT complete FROM issue_activity_cycles_migrations WHERE workspace_key=?`, workspace).Scan(&complete) == nil && complete != 0
}

// IssueHistoryEvents reads the issue.created / issue.updated activity of a
// bounded, already-authorized issue set, oldest first per issue.
func (s *SQLiteStore) IssueHistoryEvents(ctx context.Context, workspace string, issueIDs []string) (map[string][]domain.ActivityEvent, error) {
	result := make(map[string][]domain.ActivityEvent, len(issueIDs))
	eventType := s.jsonText("data", "type")
	for chunk := range slices.Chunk(issueIDs, 500) {
		args := []any{workspace}
		marks := make([]string, len(chunk))
		for i, id := range chunk {
			marks[i] = "?"
			args = append(args, id)
		}
		rows, err := s.db.QueryContext(ctx, "SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND resource_id IN ("+strings.Join(marks, ",")+") AND "+eventType+" IN ('issue.created','issue.updated') ORDER BY resource_id,created_at,id", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			var event domain.ActivityEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				rows.Close()
				return nil, err
			}
			result[id] = append(result[id], event)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}
