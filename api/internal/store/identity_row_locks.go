package store

import (
	"cmp"
	"context"
	"slices"
	"strings"
)

type memberTeamRow struct{ team, user string }

// lockMemberRows locks the identity rows a membership change touches before
// its first write: the accounts, their memberships of the workspace, then
// their team memberships, each by key. Every identity write also moves the
// workspace's authorization epoch, so a second row locked after the first
// write would wait for a transaction that is waiting for that epoch. The
// membership row also keeps two changes of one member's teams apart while the
// team rows do not exist yet. The transaction must use recordTxOptions: at
// MySQL's default isolation a lock on an absent row holds the gap, and two
// such holders block each other's inserts. account says that the change writes
// the account rows; otherwise they are only shared, as the foreign keys do.
func lockMemberRows(ctx context.Context, tx *sqlTx, workspaceID string, account bool, userIDs ...string) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	if err := lockMembershipRows(ctx, tx, workspaceID, account, userIDs...); err != nil {
		return err
	}
	return lockMemberTeams(ctx, tx, workspaceID, userIDs...)
}

// Lock team rows only after all affected workspace memberships.
func lockMemberTeams(ctx context.Context, tx *sqlTx, workspaceID string, userIDs ...string) error {
	var keys []memberTeamRow
	for batch := range slices.Chunk(userIDs, recordFenceBatch) {
		clause, args := bindList("user_id", batch)
		found, err := memberTeamRows(ctx, tx, "workspace_id=? AND "+clause, append([]any{workspaceID}, args...)...)
		if err != nil {
			return err
		}
		keys = append(keys, found...)
	}
	return lockTeamMemberRows(ctx, tx, workspaceID, keys)
}

// lockTeamChangeRows is lockMemberRows for a change of one member's place in
// one team, whose owner checks also read the rest of that team.
func lockTeamChangeRows(ctx context.Context, tx *sqlTx, workspaceID, teamID, userID, actorID string) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	ids := []string{userID}
	if actorID != "" && actorID != userID {
		ids = append(ids, actorID)
	}
	if err := lockMembershipRows(ctx, tx, workspaceID, false, ids...); err != nil {
		return err
	}
	clause, args := bindList("user_id", ids)
	keys, err := memberTeamRows(ctx, tx, "workspace_id=? AND (team_id=? OR "+clause+")", append([]any{workspaceID, teamID}, args...)...)
	if err != nil {
		return err
	}
	return lockTeamMemberRows(ctx, tx, workspaceID, keys)
}

func lockMembershipRows(ctx context.Context, tx *sqlTx, workspaceID string, account bool, userIDs ...string) error {
	userIDs = slices.Compact(slices.Sorted(slices.Values(userIDs)))
	for batch := range slices.Chunk(userIDs, recordFenceBatch) {
		clause, args := bindList("id", batch)
		if err := lockRows(ctx, tx, "SELECT id FROM auth_users WHERE "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "id")+fenceLock(tx, account), args...); err != nil {
			return err
		}
	}
	return lockWorkspaceMembershipRows(ctx, tx, workspaceID, userIDs)
}

// The caller has locked the accounts in userIDs order.
func lockWorkspaceMembershipRows(ctx context.Context, tx *sqlTx, workspaceID string, userIDs []string) error {
	for batch := range slices.Chunk(userIDs, recordFenceBatch) {
		clause, args := bindList("user_id", batch)
		if err := lockRows(ctx, tx, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "user_id")+" FOR UPDATE", append([]any{workspaceID}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

func memberTeamRows(ctx context.Context, tx *sqlTx, where string, args ...any) ([]memberTeamRow, error) {
	rows, err := tx.QueryContext(ctx, "SELECT team_id,user_id FROM team_memberships WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []memberTeamRow
	for rows.Next() {
		var key memberTeamRow
		if err := rows.Scan(&key.team, &key.user); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func lockTeamMemberRows(ctx context.Context, tx *sqlTx, workspaceID string, keys []memberTeamRow) error {
	slices.SortFunc(keys, func(a, b memberTeamRow) int {
		return cmp.Or(cmp.Compare(a.team, b.team), cmp.Compare(a.user, b.user))
	})
	keys = slices.Compact(keys)
	for batch := range slices.Chunk(keys, recordFenceBatch) {
		args := []any{workspaceID}
		for _, key := range batch {
			args = append(args, key.team, key.user)
		}
		pairs := strings.TrimSuffix(strings.Repeat("(?,?),", len(batch)), ",")
		if err := lockRows(ctx, tx, "SELECT user_id FROM team_memberships WHERE workspace_id=? AND (team_id,user_id) IN ("+pairs+") ORDER BY "+rowLockOrder(tx.dialect, "team_id,user_id")+" FOR UPDATE", args...); err != nil {
			return err
		}
	}
	return nil
}

// lockAccountRows locks an account and its sessions for an account-wide
// write, in the order a session's own transaction takes them.
func lockAccountRows(ctx context.Context, tx *sqlTx, userID string) error {
	if tx.dialect == "sqlite" {
		return tx.lockSQLiteOAuthWriter(ctx)
	}
	if err := lockRows(ctx, tx, "SELECT id FROM auth_users WHERE id=? FOR UPDATE", userID); err != nil {
		return err
	}
	_, err := lockSessionRows(ctx, tx, "SELECT token_hash FROM auth_sessions WHERE user_id=?", userID)
	return err
}

// Lock the selected sessions and then their security rows in token order.
func lockSessionRows(ctx context.Context, tx *sqlTx, query string, args ...any) ([]string, error) {
	hashes, err := txStrings(ctx, tx, query+" ORDER BY "+rowLockOrder(tx.dialect, "token_hash")+fenceLock(tx, true), args...)
	if err != nil {
		return nil, err
	}
	if tx.dialect != "sqlite" {
		for batch := range slices.Chunk(hashes, recordFenceBatch) {
			where, args := bindList("token_hash", batch)
			if err := lockRows(ctx, tx, "SELECT token_hash FROM auth_session_security WHERE "+where+" ORDER BY "+rowLockOrder(tx.dialect, "token_hash")+" FOR UPDATE", args...); err != nil {
				return nil, err
			}
		}
	}
	return hashes, nil
}
