package store

import (
	"context"
	"reflect"
	"time"

	"flow/api/internal/domain"
)

// WorkflowScheduleItem is one call the scheduler makes, in native
// definition order followed by native retry order. It is borrowed until visit
// returns; callers must not retain its strings after that point.
type WorkflowScheduleItem struct {
	WorkflowID, Trigger, ResourceType, ResourceID, OccurrenceID string
}

type WorkflowScheduleRead struct {
	store  *SQLiteStore
	source *InstalledMetadataRead
}

func (r *WorkflowScheduleRead) Close() {
	if r != nil && r.source != nil {
		r.source.Close()
		r.source = nil
	}
}

// BeginWorkflowScheduleRead retains the same generation for both scheduler
// loops, including while earlier calls advance the workspace's live source.
func (s *SQLiteStore) BeginWorkflowScheduleRead(ctx context.Context, workspace string) (*WorkflowScheduleRead, bool, error) {
	if !s.BoundedMetadataEnabled() {
		return nil, false, ErrBoundedMetadataCoverage
	}
	source, found, err := s.BeginInstalledMetadataRead(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil || !found {
		return nil, found, err
	}
	return &WorkflowScheduleRead{store: s, source: source}, true, nil
}

func (r *WorkflowScheduleRead) VisitDue(ctx context.Context, now time.Time, visit func(WorkflowScheduleItem) error) error {
	if r == nil || r.source == nil || r.source.source == nil || visit == nil {
		return ErrBoundedMetadataCoverage
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	keys := &ResourceRead{store: r.store}
	defer keys.Close()
	latest := map[string]int64{} // Each workflow's newest run, the only one a retry without an occurrence can continue.
	for _, field := range []string{"workflowDefinitions", "workflowRuns"} {
		index, _, _ := metadataLogicalField(field)
		err := r.source.source.fields[index].Children(ctx, func(ordinal reflect.Value, node metadataLogicalNode) error {
			scratch := &ResourceRead{store: r.store}
			defer scratch.Close()
			if field == "workflowDefinitions" {
				// Exclude IDs and actions until the tiny due predicate matches.
				value, err := scratch.projectNode(ctx, node, "Enabled", "Trigger", "NextRunAt")
				if err != nil {
					return err
				}
				header := value.Interface().(domain.WorkflowDefinition)
				if !header.Enabled || header.Trigger != "schedule" || header.NextRunAt == nil || header.NextRunAt.After(now) {
					return nil
				}
				value, err = scratch.projectNode(ctx, node, "ID")
				if err != nil {
					return err
				}
				header = value.Interface().(domain.WorkflowDefinition)
				return visit(WorkflowScheduleItem{WorkflowID: header.ID, Trigger: "schedule"})
			}
			value, err := scratch.projectNode(ctx, node, "Status", "NextRetryAt")
			if err != nil {
				return err
			}
			header := value.Interface().(domain.WorkflowRun)
			if header.Status != "failed" || header.NextRetryAt == nil || header.NextRetryAt.After(now) {
				return nil
			}
			value, err = scratch.projectNode(ctx, node, "WorkflowID", "ResourceType", "ResourceID")
			if err != nil {
				return err
			}
			header = value.Interface().(domain.WorkflowRun)
			item := WorkflowScheduleItem{WorkflowID: header.WorkflowID, Trigger: "retry", ResourceType: header.ResourceType, ResourceID: header.ResourceID}
			receipt, err := workflowRunReceipt(ctx, node)
			if err != nil {
				return err
			}
			if receipt == nil && len(latest) == 0 {
				if err := r.source.source.fields[index].Children(ctx, func(i reflect.Value, candidate metadataLogicalNode) error {
					return keys.withHeader(ctx, candidate, []string{"WorkflowID"}, func(value reflect.Value) error {
						id := value.Interface().(domain.WorkflowRun).WorkflowID
						if _, seen := latest[id]; !seen {
							if err := keys.reserve(ctx, uint64(len(id))*2+128); err != nil {
								return err
							}
						}
						latest[id] = i.Int()
						return nil
					})
				}); err != nil {
					return err
				}
			}
			if receipt != nil {
				stored, ok := receipt.(metadataAggregateStoredNode)
				if !ok {
					return ErrBoundedMetadataCoverage
				}
				id, err := scratch.node(ctx, stored.value, false)
				if err != nil {
					return err
				}
				item.OccurrenceID = id.String()
			} else if latest[item.WorkflowID] != ordinal.Int() {
				return nil
			}
			return visit(item)
		})
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}
