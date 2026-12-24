package store

import (
	"context"
	"encoding/json"
	"reflect"

	"flow/api/internal/domain"
)

type serverViewerKey struct{}

// ContextWithServerViewer identifies the server's own edits without sign-in.
// A signed-in person can have the same ID as the server's default viewer.
func ContextWithServerViewer(ctx context.Context, viewer domain.User) context.Context {
	return context.WithValue(ContextWithActor(ctx, viewer), serverViewerKey{}, viewer.ID)
}

// The callback sees its actor. Only a current human member may fill a
// vacant viewer slot. Screen candidates in an existing read. A takeover
// needs a current decision under the same workspace lock as departures.
const eligibleViewer = `SELECT 1 FROM workspace_memberships v JOIN auth_users a ON a.id=v.user_id
 WHERE v.status='active' AND v.role NOT IN ('guest','app') AND a.active=1 AND a.deleted_at IS NULL`

// A writer with a cached image uses the ID it already holds. Only consult
// the root when that ID is ineligible: a peer may have replaced it already.
func (s *SQLiteStore) viewerRoleColumn(ctx context.Context, storedID string, args []any) (string, []any) {
	if actor, ok := actorFromContext(ctx); ok && ctx.Value(serverViewerKey{}) == actor.ID {
		return `,CASE WHEN role NOT IN ('guest','app') AND status='active' AND EXISTS
        (SELECT 1 FROM auth_users a WHERE a.id=workspace_memberships.user_id AND a.active=1 AND a.deleted_at IS NULL) THEN 1 ELSE 0 END`, args
	}
	return `,CASE WHEN role IN ('guest','app') OR status<>'active'
 OR EXISTS (` + eligibleViewer + ` AND v.workspace_id=workspace_memberships.workspace_id AND v.user_id=?)
 THEN 0 WHEN EXISTS (SELECT 1 FROM auth_users a WHERE a.id=workspace_memberships.user_id AND a.active=1 AND a.deleted_at IS NULL)
 AND EXISTS (SELECT 1 FROM workspace_states w WHERE w.workspace_id=workspace_memberships.workspace_id AND COALESCE(` + s.jsonText("w.data", "viewer.id") + `,'')=?)
 THEN 1 ELSE 0 END`, append(args, storedID, storedID)
}

// Writers reading the root use the row from that same statement.
func (s *SQLiteStore) viewerRootColumn(ctx context.Context) string {
	return s.viewerRootColumnWithLock(ctx, "")
}

func (s *SQLiteStore) viewerRootColumnWithLock(ctx context.Context, lock string) string {
	if actor, ok := actorFromContext(ctx); ok && ctx.Value(serverViewerKey{}) == actor.ID {
		return `,CASE WHEN EXISTS (` + eligibleViewer + ` AND v.workspace_id=workspace_states.workspace_id AND v.user_id=?` + lock + `) THEN 1 ELSE 0 END`
	}
	return `,CASE WHEN EXISTS (` + eligibleViewer + ` AND v.workspace_id=workspace_states.workspace_id AND v.user_id=` + s.jsonText("workspace_states.data", "viewer.id") + lock + `)
 THEN 0 WHEN EXISTS (` + eligibleViewer + ` AND v.workspace_id=workspace_states.workspace_id AND v.user_id=?` + lock + `) THEN 1 ELSE 0 END`
}

func (s *SQLiteStore) viewerStamp(ctx context.Context, tx *sqlTx, workspace string) (copyStamp, bool, error) {
	actor, ok := actorFromContext(ctx)
	if !ok || actor.App || !actor.Active || actor.Deleted {
		stamp, err := readMetadataStamp(ctx, tx, workspace)
		return stamp, false, err
	}
	var stamp copyStamp
	var take bool
	err := tx.QueryRowContext(ctx, `SELECT `+metadataStampColumns+s.viewerRootColumn(ctx)+` FROM workspace_states WHERE workspace_key=?`, workspace, cacheKindMetadata, actor.ID, workspace).Scan(&stamp.workspaceID, &stamp.revision, &take)
	return stamp, take, err
}

// Some callbacks already hold record locks. Never wait for an earlier
// lock here. Roll back and plan again if a departure is in progress.
// SQLite serializes the snapshot with the write or refuses the write.
func (s *SQLiteStore) recheckViewer(ctx context.Context, tx *sqlTx, workspace string, stored domain.User, written *domain.User, locked bool) error {
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID != written.ID || stored.ID == written.ID {
		return nil
	}
	var rootLock, memberLock string
	if !locked {
		switch tx.dialect {
		case "postgres":
			// Read membership in a new statement after acquiring the root.
			if err := lockRows(ctx, tx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=? FOR UPDATE NOWAIT`, workspace); err != nil {
				if databaseLockWait(err) {
					return ErrConcurrentWrite
				}
				return err
			}
		case "mysql":
			// A legacy writer can already have a repeatable-read snapshot.
			// Each query block needs a locking read to see current rows.
			rootLock, memberLock = " FOR UPDATE NOWAIT", " FOR SHARE NOWAIT"
		}
	}
	var raw []byte
	var take bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(`+s.jsonText("data", "viewer")+`, '{}')`+s.viewerRootColumnWithLock(ctx, memberLock)+` FROM workspace_states WHERE workspace_key=?`+rootLock, actor.ID, workspace).Scan(&raw, &take)
	if err != nil {
		if DatabaseErrorCode(err) == "mysql_3572" {
			return ErrConcurrentWrite
		}
		return err
	}
	var current domain.User
	if err := json.Unmarshal(raw, &current); err != nil {
		return err
	}
	if current.ID != stored.ID {
		*written = current
		return nil
	}
	restoreStoredViewer(ctx, take, stored, written)
	return nil
}

func restoreStoredViewer(ctx context.Context, take bool, stored domain.User, written *domain.User) {
	actor, ok := actorFromContext(ctx)
	if !ok || written.ID != actor.ID || stored.ID == actor.ID {
		return
	}
	if !take || actor.App || !actor.Active || actor.Deleted {
		*written = stored
	}
}

// keepStoredViewerImage applies restoreStoredViewer for a write's logical images. The
// caller owns the returned source.
func (s *SQLiteStore) keepStoredViewerImage(ctx context.Context, tx *sqlTx, workspace string, take bool, work *ResourceRead, before, target *metadataLogicalSource) (*metadataLogicalSource, error) {
	index, _, _ := metadataLogicalField("viewer")
	var replacement metadataAggregateNode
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
		restoreStoredViewer(ctx, take, viewers[0], &viewers[1])
		if err := s.recheckViewer(ctx, tx, workspace, viewers[0], &viewers[1], false); err != nil {
			return nil, err
		}
		if viewers[1].ID != viewers[0].ID && viewers[1].ID != id {
			replacement = metadataAggregateNativeNode{value: reflect.ValueOf(viewers[1])}
		} else if id != viewers[1].ID {
			replacement = metadataAggregateStoredNode{before.fields[index]}
		}
	}
	if replacement == nil {
		return target, target.Retain()
	}
	return target.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "viewer" {
			return replacement, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
}
