package store

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"unicode/utf8"
)

type insightCell struct {
	Row     string `json:"row"`
	Segment string `json:"segment"`
	Count   int64  `json:"count"`
}
type insightMargin struct {
	Key   string `json:"key"`
	Count int64  `json:"count"`
}
type insightState struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Color string `json:"color"`
}

// QueryInsightCounts returns nil when the caller should use list pages.
func (s *SQLiteStore) QueryInsightCounts(ctx context.Context, q IssueRecordQuery, slice, segment string, hideRow, hideColumn bool) (json.RawMessage, error) {
	owner := DeliveryWorkspaceID(ctx)
	if owner == "" || q.Access != nil && q.Access.WorkspaceID != "" && q.Access.WorkspaceID != owner ||
		issueRecordSQLSnapshot(ctx) && !s.pinnedIssueViewer(ctx, q.Workspace, owner) {
		return nil, ErrAuthForbidden
	}
	// Use the page planner even on a declined read. A selective label
	// can supply the row source before the predicate budget is applied.
	fallback := func() (json.RawMessage, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_, _, _, _, _, err := s.issueRecordSelection(ctx, q)
		return nil, err
	}
	if len(q.ReleaseIDs) > 0 {
		return fallback()
	}
	ctx, release, err := s.tryMetadataWork(ctx, 8<<20, true)
	if err != nil {
		return fallback()
	}
	defer release()
	// Share the same reader for the label probe, counts and state names.
	// The request owns a pinned reader. Otherwise this call owns the snapshot.
	if tx, held := heldWorkspaceReader(ctx, s, q.Workspace); held {
		if tx.dialect != "sqlite" && !tx.repeatableRead {
			return fallback()
		}
	} else {
		tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: q.Workspace, reader: tx})
	}
	if id, err := s.WorkspaceIDForKey(ctx, q.Workspace); err != nil || id != owner {
		return nil, cmp.Or(err, ErrAuthForbidden)
	}
	if err := s.applyIssueRecordScope(ctx, &q); err != nil {
		return nil, err
	}
	prefix, bindings, from, where, args, err := s.issueRecordSelection(ctx, q)
	if err != nil {
		return nil, err
	}
	// Group by exact state IDs. Names and workflow order belong to the viewer.
	state, priority := "''", "0"
	if slice != "priority" {
		state = map[string]string{
			"mysql":    "CAST(i.state_id AS BINARY)",
			"postgres": `i.state_id COLLATE "C"`,
			"sqlite":   "CASE WHEN LENGTH(CAST(i.state_id AS BLOB))<=191 THEN i.state_id ELSE '' END",
		}[s.dialect]
	}
	if segment == "priority" || slice == "priority" {
		priority = "CASE WHEN i.priority<0 THEN 0 WHEN i.priority>4 THEN 4 ELSE i.priority END"
	}
	stmt := prefix + "SELECT m.sid,m.p,COUNT(*) FROM (SELECT " + state + " AS sid," + priority + " AS p FROM " + from + " WHERE " + where + ") m GROUP BY m.sid,m.p LIMIT 4097"
	rows, err := s.db.QueryContext(ctx, stmt, append(bindings, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	totals, columns := map[string]int64{}, map[string]int64{}
	cells := []insightCell{}
	var total int64
	raw, budget := 0, (1<<20)-1024
	for rows.Next() {
		var id string
		var p int
		var n int64
		if err := rows.Scan(&id, &p, &n); err != nil {
			return nil, err
		}
		raw++
		if raw > 4096 || len(id) > 191 || !utf8.ValidString(id) || slice != "priority" && id == "" {
			return nil, nil
		}
		if p == 0 && (slice == "priority" && hideRow || segment == "priority" && hideColumn) {
			continue
		}
		col := "all"
		if segment == "priority" {
			col = strconv.Itoa(p)
		}
		if slice == "priority" {
			id = strconv.Itoa(p)
		}
		if n <= 0 || n > 1<<53-1-total {
			return nil, nil
		}
		total += n
		totals[id] += n
		columns[col] += n
		// Allow for both copies of the key (cell and row), including JSON escaping.
		encoded, _ := json.Marshal(id)
		budget -= 2*len(encoded) + 112
		if len(totals) > 512 || budget < 0 {
			return nil, nil
		}
		cells = append(cells, insightCell{id, col, n})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := rows.Close(); err != nil {
		return nil, err
	}
	states := []insightState{}
	if slice != "priority" {
		for ids := range slices.Chunk(sortedKeys(totals), MetadataRecordBatchMaxKeys) {
			batch, err := s.insightStates(ctx, q.Workspace, ids)
			if err != nil || len(batch) != len(ids) {
				return nil, err
			}
			encoded, _ := json.Marshal(batch)
			budget -= len(encoded)
			if budget < 0 {
				return nil, nil
			}
			states = append(states, batch...)
		}
	}
	margins := func(counts map[string]int64) []insightMargin {
		result := make([]insightMargin, 0, len(counts))
		for key, n := range counts {
			result = append(result, insightMargin{key, n})
		}
		return result
	}
	return json.Marshal(map[string]any{"kind": "insightCountsV1", "complete": true, "slice": slice, "segment": segment, "issueCount": total, "rows": margins(totals), "segments": margins(columns), "cells": cells, "states": states})
}

// Only resolve the fields carried by a list status. Missing or large records
// need the embedded issue state, which is available on the page path.
func (s *SQLiteStore) insightStates(ctx context.Context, workspace string, ids []string) ([]insightState, error) {
	clause, args := bindList("record_key", ids)
	owner, args := s.deliveryOwnerFilter(ctx, workspace, append([]any{workspace}, args...))
	rows, err := s.db.QueryContext(ctx, "SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='states' AND "+clause+owner+" AND "+metadataByteLength(s.dialect, "data")+"<=1024", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var states []insightState
	for rows.Next() {
		var key string
		var data []byte
		var state insightState
		if err := rows.Scan(&key, &data); err != nil {
			return nil, err
		}
		if json.Unmarshal(data, &state) != nil || key != state.ID || state.Name == "" || state.Type == "" || !slices.Contains(ids, key) {
			return nil, nil
		}
		states = append(states, state)
	}
	return states, rows.Err()
}
