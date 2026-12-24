package store

import "context"

// The directory checks the administrators of its own workspace. Account
// erasure separately checks every workspace the account belongs to.
func (s *SQLiteStore) lockDirectoryDeparture(ctx context.Context, tx *sqlTx, ws, user string) (lockedViewer, error) {
	v, err := s.lockViewerTx(ctx, tx, ws, user)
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
