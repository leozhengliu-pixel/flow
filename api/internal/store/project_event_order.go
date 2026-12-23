package store

import (
	"context"

	"flow/api/internal/domain"
)

// ProjectEventOrderMatches verifies a proposed delivery order against the
// current workspace in one statement. A reused workspace key can have a
// different log with the same sequence numbers. Only read indexed headers.
func (s *SQLiteStore) ProjectEventOrderMatches(ctx context.Context, workspace string, batch []domain.RealtimeEvent, order []int) bool {
	if len(order) < 2 || len(order) > 64 || len(batch) != len(order) || workspaceReadPinned(ctx) {
		return false
	}
	for _, i := range order {
		if i < 0 || i >= len(batch) {
			return false
		}
	}
	first, last := batch[order[0]].Seq, batch[order[len(order)-1]].Seq
	if first <= 0 || last < first || last-first != int64(len(order)-1) {
		return false
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e.seq,e.id,e.event_type,e.aggregate_id
		FROM workspace_states w JOIN domain_events e ON e.workspace_id=w.workspace_id
		WHERE w.workspace_key=? AND e.seq BETWEEN ? AND ? ORDER BY e.seq`, workspace, first, last)
	if err != nil {
		return false
	}
	defer rows.Close()
	for offset, i := range order {
		var seq int64
		var id, kind, project string
		if !rows.Next() || rows.Scan(&seq, &id, &kind, &project) != nil {
			return false
		}
		e := batch[i]
		if seq != first+int64(offset) || seq != e.Seq || id != e.ID || kind != "project.updated" || kind != e.Type || project != e.AggregateID {
			return false
		}
	}
	return !rows.Next() && rows.Err() == nil && ctx.Err() == nil
}
