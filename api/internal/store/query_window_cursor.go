package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// ScaleWindowCursor binds a cursor to a principal and credential without
// granting access to the workspace's other collections.
type ScaleWindowCursor struct {
	access   AccessContext
	validate func(context.Context) error
}

func (s *SQLiteStore) ScaleWindowCursor(access AccessContext) ScaleWindowCursor {
	return ScaleWindowCursor{access, func(ctx context.Context) error { return s.ValidateAccess(ctx, access) }}
}

// Initiative windows open and seal in the policy transaction. The final
// validation runs after the handler releases that transaction.
func (r *IssueReadSnapshot) InitiativeWindowCursor(access AccessContext) ScaleWindowCursor {
	return ScaleWindowCursor{access, func(ctx context.Context) error {
		if r.tx == nil || access.checkBinding(r.store) != nil {
			return r.store.ValidateAccess(r.live, access)
		}
		stamp, epoch, ok := r.store.pinnedSnapshotStamp(ctx, r.tx, access.policy.workspace)
		if !ok || epoch != access.AuthzEpoch || stamp != access.policy.stamp {
			return ErrPeerSnapshotRequired
		}
		return nil
	}}
}

func (r *PointAuthorization) ScaleWindowCursor() (ScaleWindowCursor, bool) {
	if r.policy.epoch == "" {
		return ScaleWindowCursor{}, false
	}
	raw, err := json.Marshal(r.policy.key)
	if err != nil {
		return ScaleWindowCursor{}, false
	}
	access := AccessContext{WorkspaceID: r.Workspace.ID, PrincipalID: r.policy.principal, AuthzEpoch: r.policy.epoch, CredentialScope: fmt.Sprintf("%x", sha256.Sum256(raw))}
	return ScaleWindowCursor{access, r.Validate}, true
}

func (c ScaleWindowCursor) WorkspaceID() string { return c.access.WorkspaceID }

func (c ScaleWindowCursor) Epoch() string { return c.access.AuthzEpoch }

func (c ScaleWindowCursor) Validate(ctx context.Context) error { return c.validate(ctx) }

func (c ScaleWindowCursor) Seal(ctx context.Context, kind, query, position string) (string, error) {
	if err := c.Validate(ctx); err != nil {
		return "", err
	}
	return sealRecordCursor(c.access, PageRequest{Kind: kind, Filter: query, Order: "scale-p19-v1"}, position)
}

func (c ScaleWindowCursor) Open(ctx context.Context, kind, query, cursor string) (string, error) {
	if err := c.Validate(ctx); err != nil {
		return "", err
	}
	return openRecordCursor(c.access, PageRequest{Kind: kind, Filter: query, Order: "scale-p19-v1", Cursor: cursor})
}

// Query window cursors use the shared encryption key and principal/epoch
// binding of record pages. The caller includes the query schema and collection head.
func (s *SQLiteStore) SealScaleCursor(ctx context.Context, access AccessContext, kind, query, position string) (string, error) {
	return s.ScaleWindowCursor(access).Seal(ctx, kind, query, position)
}

func (s *SQLiteStore) OpenScaleCursor(ctx context.Context, access AccessContext, kind, query, cursor string) (string, error) {
	return s.ScaleWindowCursor(access).Open(ctx, kind, query, cursor)
}
