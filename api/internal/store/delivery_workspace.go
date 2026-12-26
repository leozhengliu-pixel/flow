package store

import "context"

type deliveryWorkspaceKey struct{}

// WithDeliveryWorkspace keeps the identity captured before dispatch across
// retries and independent write transactions.
func WithDeliveryWorkspace(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, deliveryWorkspaceKey{}, id)
}

// DeliveryWorkspaceID returns the workspace captured for this delivery.
func DeliveryWorkspaceID(ctx context.Context) string {
	id, _ := ctx.Value(deliveryWorkspaceKey{}).(string)
	return id
}

func deliveryWorkspaceChanged(ctx context.Context, current string) bool {
	expected := DeliveryWorkspaceID(ctx)
	return expected != "" && expected != current
}

// Include the workspace check in the statement that reads or changes the row.
func (s *SQLiteStore) deliveryOwnerFilter(ctx context.Context, workspace string, args []any) (string, []any) {
	id := DeliveryWorkspaceID(ctx)
	if id == "" {
		return "", args
	}
	return " AND EXISTS (SELECT 1 FROM workspace_states WHERE workspace_key=? AND " + s.metadataRecordKeyEquals("workspace_id", "?") + ")", append(args, workspace, id)
}
