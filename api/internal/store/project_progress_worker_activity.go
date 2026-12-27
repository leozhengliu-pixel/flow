package store

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// The worker reads the same activity selection as progressActivities. Keep
// the original issue order for floating-point additions, and the original
// created_at,id order within an issue for same-day and imported edits.
func (w *issueProgressWork) addQueuedActivityBatch(ctx context.Context, tx *sqlTx, workspace string, issues []progressIssue, h *queuedHistory) error {
	ids := make([]string, len(issues))
	for i := range issues {
		ids[i] = issues[i].id
	}
	clause, args := bindList("a.resource_id", ids)
	args = append([]any{workspace}, args...)
	from := progressActivityRows + clause
	if tx.dialect == "mysql" {
		// Keep the indexed match and require the same spelling as the
		// issue key before sizing or streaming the activity.
		from += " AND " + w.inputs.store.metadataRecordKeyEquals("a.resource_id", "i.id")
	}
	// Both reads are on the worker's repeatable snapshot. The decoder, raw
	// row and driver buffer are charged for the widest row, never the sum.
	var width int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX("+w.bytes("a.resource_id")+"+"+w.bytes("a.data")+"),-1) "+from, args...).Scan(&width); err != nil {
		return err
	}
	if width == -1 {
		for _, issue := range issues {
			if err := h.add(ctx, issue); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if width < 0 || width > (int64(metadataWorkBytes())-6144)/8 {
		return ErrMetadataWorkBudget
	}
	_, release, err := w.inputs.store.tryAdmitAdditionalMetadataWork(ctx, 6144+int(width)*8)
	if err != nil {
		return err
	}
	defer release()
	var order strings.Builder
	order.WriteString(" ORDER BY CASE a.resource_id")
	for i, id := range ids {
		order.WriteString(" WHEN ? THEN ")
		order.WriteString(strconv.Itoa(i))
		args = append(args, id)
	}
	order.WriteString(" END,a.created_at,a.id")
	rows, err := tx.QueryContext(ctx, "SELECT a.resource_id,a.data "+from+order.String(), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var resource string
		var raw []byte
		if err := rows.Scan(&resource, &raw); err != nil {
			return err
		}
		for len(issues) > 0 && issues[0].id != resource {
			if err := h.add(ctx, issues[0]); err != nil {
				return err
			}
			issues = issues[1:]
		}
		if len(issues) == 0 {
			return ErrBoundedMetadataCoverage
		}
		// Preserve ActivityMetadata's validation even when the row is unrelated
		// or every date already has a transition. Never keep the raw payload.
		var event struct {
			Type      string                  `json:"type"`
			CreatedAt time.Time               `json:"createdAt"`
			Metadata  domain.ActivityMetadata `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			return err
		}
		if event.Type != "issue.updated" {
			continue
		}
		id := strings.TrimSpace(event.Metadata["stateBeforeId"])
		if id != "" && !w.seen[id] && !h.indexed {
			if err := w.indexHistoricalStateTypes(ctx); err != nil {
				return err
			}
			h.indexed = true
		}
		if err := h.transition(ctx, event.CreatedAt, event.Metadata, issues[0].teamID); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, issue := range issues {
		if err := h.add(ctx, issue); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Resolve historical IDs once from the already pinned directory. Never
// retain missing IDs from an unbounded stream of old activities. As in
// progressStates, the last definition of a duplicate ID wins.
func (w *issueProgressWork) indexHistoricalStateTypes(ctx context.Context) error {
	index, _, _ := metadataLogicalField("states")
	return w.inputs.source.fields[index].Children(ctx, func(_ reflect.Value, row metadataLogicalNode) error {
		_, err := w.inputs.withHeader(ctx, row, []string{"ID", "Type"}, func(v reflect.Value) (bool, error) {
			state := v.Interface().(domain.WorkflowState)
			if w.seen[state.ID] {
				return false, nil
			}
			if err := w.inputs.reserve(ctx, 512+uint64(len(state.ID))); err != nil {
				return false, err
			}
			w.states[state.ID] = domain.WorkflowState{Type: queuedStateType(state.Type)}
			return false, nil
		})
		return err
	})
}
