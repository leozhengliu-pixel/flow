package store

import "context"

// Directory writes require a live catalog row. Erasure can still finish
// cleaning up a workspace after it leaves the catalog.
func (s *SQLiteStore) lockDirectoryViewer(ctx context.Context, tx *sqlTx, ws, user string) (lockedViewer, error) {
	v, err := s.lockViewerAfterMemberships(ctx, tx, ws, user)
	if err == nil && v.workspace == "" {
		return v, ErrAuthForbidden
	}
	return v, err
}

// The directory checks the administrators of its own workspace. Account
// erasure separately checks every workspace the account belongs to.
func (s *SQLiteStore) lockDirectoryDeparture(ctx context.Context, tx *sqlTx, ws, user string) (lockedViewer, error) {
	if err := s.lockMembershipsOf(ctx, tx, ws, user); err != nil {
		return lockedViewer{}, err
	}
	v, err := s.lockDirectoryViewer(ctx, tx, ws, user)
	if err != nil {
		return v, err
	}
	return v, v.requireOtherAdmin(ctx, tx)
}

// Invitation acceptance holds a shared lock on the same account until
// the membership commits. SQLite takes its writer before any reads.
func lockAccountForErasure(ctx context.Context, tx *sqlTx, user string) error {
	if tx.dialect == "sqlite" {
		return tx.lockSQLiteOAuthWriter(ctx)
	}
	return lockRows(ctx, tx, "SELECT id FROM auth_users WHERE id=? FOR UPDATE", user)
}
