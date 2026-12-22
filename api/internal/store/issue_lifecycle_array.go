package store

import (
	"context"
	"database/sql"
)

// A lifecycle image may contain no surviving record in a nonempty
// collection. Never replace the array or derive the insertion order from
// the last selected record. Trash is prepended, other additions appended.
func lifecycleArray(ctx context.Context, field string) bool {
	grant, _ := ctx.Value(issueLifecycleKey{}).(*issueLifecycleGrant)
	if grant == nil {
		return false
	}
	switch field {
	case "asks", "customerRequests", "documents", "drafts", "favorites", "issueSlas", "issueSuggestions",
		"projectTemplates", "releases", "slaEvents", "subscriptions", "trash", "workflowRuns", "triageAssignments":
		return true
	}
	return false
}

func (p *legacyMetadataWritePlan) writeLifecycleArray(ctx context.Context, field *legacyMetadataWriteField) error {
	name := field.field.name
	writes := legacyArrayWrites{plan: p, field: name}
	defer writes.close()
	var keys []string
	added := 0
	seen := map[string]bool{}
	for _, i := range field.order {
		row := field.rows[i]
		if row.deleted {
			continue
		}
		seen[row.id] = true
		if row.changed {
			keys = append(keys, row.id)
			if row.before.typ == nil {
				added++
			}
		}
	}
	orders, err := p.orders(ctx, name, keys)
	if err != nil {
		return err
	}
	next := 0
	if added > 0 {
		boundary := "MAX(collection_order)"
		if name == "trash" {
			boundary = "MIN(collection_order)"
		}
		var edge sql.NullInt64
		if err := p.tx.QueryRowContext(ctx, "SELECT "+boundary+" FROM workspace_metadata_records WHERE workspace_key=? AND field=?", p.workspace, name).Scan(&edge); err != nil {
			return err
		}
		if edge.Valid {
			next = int(edge.Int64) + 1
			if name == "trash" {
				next = int(edge.Int64) - added
			}
		}
	}
	for _, i := range field.order {
		row := &field.rows[i]
		if row.deleted || !row.changed {
			continue
		}
		stored, exists := orders[row.id]
		if exists != (row.before.typ != nil) {
			return ErrConcurrentWrite
		}
		order := stored
		if !exists {
			order, next = next, next+1
		}
		if err := p.writeArrayReorderRow(ctx, field, &writes, row, stored, exists, order); err != nil {
			return err
		}
	}
	if err := writes.flush(ctx); err != nil {
		return err
	}
	return p.deleteArrayDropped(ctx, field, seen)
}
