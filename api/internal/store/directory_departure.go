package store

import "context"

// Only directory-owned accounts are disabled globally. Lock their sessions
// before memberships, but check administrators only in the acting workspace.
func (s *SQLiteStore) lockDirectoryDeparture(ctx context.Context, tx *sqlTx, ws, user string, linked bool) (lockedViewer, error) {
	var v lockedViewer
	var err error
	if linked {
		v, err = s.lockViewerTx(ctx, tx, ws, user)
	} else {
		if err := lockAccountRows(ctx, tx, user); err != nil {
			return v, err
		}
		if tx.dialect != "sqlite" {
			if err := lockWorkspaceMembershipRows(ctx, tx, ws, []string{user}); err != nil {
				return v, err
			}
			if err := lockMemberTeams(ctx, tx, ws, user); err != nil {
				return v, err
			}
		}
		v, err = s.lockViewerAfterMemberships(ctx, tx, ws, user)
	}
	if err != nil {
		return v, err
	}
	return v, v.requireOtherAdmin(ctx, tx)
}

// PostgreSQL's account trigger orders its workspace updates. On
// MySQL take the existing epoch rows in the same order explicitly.
func lockDirectoryAccountEpochs(ctx context.Context, tx *sqlTx, userID string) error {
	if tx.dialect == "mysql" {
		ids, err := txStrings(ctx, tx, "SELECT workspace_id FROM workspace_memberships WHERE user_id=? ORDER BY BINARY workspace_id", userID)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := lockRows(ctx, tx, `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?`+authzEpochLockClause(tx.dialect, authzEpochExclusive), id); err != nil {
				return err
			}
		}
	}
	return nil
}
