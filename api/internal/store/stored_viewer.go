package store

import (
	"context"

	"flow/api/internal/domain"
)

type serverViewerKey struct{}

// ContextWithServerViewer identifies the server's own edits without sign-in.
// A signed-in person can have the same ID as the server's default viewer.
func ContextWithServerViewer(ctx context.Context, viewer domain.User) context.Context {
	return context.WithValue(ContextWithActor(ctx, viewer), serverViewerKey{}, viewer.ID)
}

// restoreStoredViewer separates callback attribution from the workspace root.
// Keep explicit selections and profile updates. Only a current human member
// can take over from a missing or departed viewer. Read both memberships in
// the writer's snapshot, without sharing a decision across writes.
func restoreStoredViewer(ctx context.Context, q metadataRowReader, workspaceID string, stored domain.User, written *domain.User) error {
	actor, ok := actorFromContext(ctx)
	if !ok || written.ID != actor.ID || stored.ID == actor.ID || ctx.Value(serverViewerKey{}) == actor.ID {
		return nil
	}
	if !actor.App && actor.Active && !actor.Deleted {
		var successor int
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
  WHERE m.workspace_id=? AND m.user_id=? AND m.status='active' AND m.role NOT IN ('guest','app') AND u.active=1 AND u.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM workspace_memberships v JOIN auth_users a ON a.id=v.user_id
  WHERE v.workspace_id=m.workspace_id AND v.user_id=? AND v.status='active' AND v.role NOT IN ('guest','app') AND a.active=1 AND a.deleted_at IS NULL)`,
			workspaceID, actor.ID, stored.ID).Scan(&successor)
		if err != nil {
			return PreWriteDatabaseError(err)
		}
		if successor != 0 {
			return nil
		}
	}
	*written = stored
	return nil
}

// keepStoredViewerImage applies restoreStoredViewer for a write's logical images. The
// caller owns the returned source.
func (s *SQLiteStore) keepStoredViewerImage(ctx context.Context, tx *sqlTx, work *ResourceRead, before, target *metadataLogicalSource) (*metadataLogicalSource, error) {
	index, _, _ := metadataLogicalField("viewer")
	keep := false
	if _, ok := actorFromContext(ctx); ok && before.fields[index] != target.fields[index] {
		if err := work.reserve(ctx, before.fields[index].cost+target.fields[index].cost); err != nil {
			return nil, err
		}
		var viewers [2]domain.User
		for i, source := range []*metadataLogicalSource{before, target} {
			value, err := source.fields[index].Value(ctx, MetadataRecordPageMaxBytes)
			if err != nil {
				return nil, err
			}
			viewers[i] = value.Interface().(domain.User)
		}
		id := viewers[1].ID
		if err := restoreStoredViewer(ctx, tx, before.Stamp().workspaceID, viewers[0], &viewers[1]); err != nil {
			return nil, err
		}
		keep = id != viewers[1].ID
	}
	if !keep {
		return target, target.Retain()
	}
	return target.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "viewer" {
			return metadataAggregateStoredNode{before.fields[index]}, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
}
