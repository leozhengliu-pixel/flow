package store

import (
	"context"
	"slices"
)

// A linked account belongs to its owner. Only accounts created by the
// directory are disabled globally. In that case take the account first,
// memberships by workspace ID, then workspace rows by workspace key.
func (s *SQLiteStore) lockDirectoryDeparture(ctx context.Context, tx *sqlTx, ws, user string, linked bool) (lockedViewer, error) {
	if linked {
		v, err := s.lockViewerTx(ctx, tx, ws, user)
		if err != nil {
			return v, err
		}
		return v, v.requireOtherAdmin(ctx, tx)
	}
	var target lockedViewer
	if err := lockAccountRows(ctx, tx, user); err != nil {
		return target, err
	}
	ids, err := queryStrings(ctx, tx, "SELECT workspace_id FROM workspace_memberships WHERE user_id=?", user)
	if err != nil {
		return target, err
	}
	ids = append(ids, ws)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if tx.dialect != "sqlite" {
		for _, id := range ids {
			if err := lockRows(ctx, tx, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=? FOR UPDATE", id, user); err != nil {
				return target, err
			}
		}
		for _, id := range ids {
			if err := lockMemberTeams(ctx, tx, id, user); err != nil {
				return target, err
			}
		}
	}
	// Role changes and other departures use this same workspace lock.
	ordered, err := queryStrings(ctx, tx, "SELECT w.workspace_id FROM workspace_states w WHERE w.workspace_id=? OR EXISTS (SELECT 1 FROM workspace_memberships m WHERE m.user_id=? AND m.workspace_id=w.workspace_id AND m.status='active' AND m.role IN ('owner','admin')) ORDER BY "+rowLockOrder(tx.dialect, "w.workspace_key"), ws, user)
	if err != nil {
		return target, err
	}
	for _, id := range ordered {
		v, err := s.lockViewerAfterMemberships(ctx, tx, id, user)
		if err != nil {
			return target, err
		}
		if err := v.requireOtherAdmin(ctx, tx); err != nil {
			return target, err
		}
		if id == ws {
			target = v
		}
	}
	return target, nil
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
