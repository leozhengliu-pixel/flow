package store

import (
	"context"

	"flow/api/internal/domain"
)

type workflowRunManualKey struct{}
type workflowRunMetadataOnlyKey struct{}

func workflowRunMetadataOnly(ctx context.Context) bool {
	selected, _ := ctx.Value(workflowRunMetadataOnlyKey{}).(bool)
	return selected
}

// MutateLegacyWorkflowRun runs the workflow callback with bounded metadata off.
func (s *SQLiteStore) MutateLegacyWorkflowRun(ctx context.Context, workspace, workflowID, resourceType, resourceID string, payload map[string]string, mutate func(*domain.Bootstrap) error) error {
	if s.BoundedMetadataEnabled() || mutate == nil {
		return ErrBoundedMetadataCoverage
	}
	if resourceFreeManualWorkflow(payload, resourceType, resourceID) {
		ctx = context.WithValue(ctx, workflowRunManualKey{}, true)
	}
	return s.MutateWorkspace(ctx, workspace, "workflow_run.executed", workflowID, payload, mutate)
}

// A resource-free run without createIssue can only append notifications and
// edit workflow metadata. Inspect the definition under the write lock so a
// concurrent action edit cannot invalidate the selected inputs.
func (s *SQLiteStore) legacyWorkflowRunMetadataOnly(ctx context.Context, workspace string, stored domain.Bootstrap) (bool, error) {
	manual, _ := ctx.Value(workflowRunManualKey{}).(bool)
	if !manual || fullMutationsForced.Load() || stored.Issues != nil || stored.Comments != nil ||
		stored.Activities != nil || stored.Notifications != nil || stored.NotificationDeliveries != nil {
		return false, nil
	}
	id := mutationAggregateID(ctx)
	for _, definition := range stored.WorkflowDefinitions {
		if definition.ID != id {
			continue
		}
		if workflowMayCreateIssue(definition) {
			return false, nil
		}
		// Imported IDs can collide with records that precede workflows in
		// the event's aggregate lookup. Use the full writer for those IDs.
		collides, err := workflowRunRecordIDExists(ctx, s.db, workspace, id)
		return !collides, err
	}
	// The callback returns not found for a missing definition.
	return true, nil
}
