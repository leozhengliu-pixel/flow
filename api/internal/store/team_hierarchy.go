package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"flow/api/internal/domain"
)

func descendantTeamIDs(data *domain.Bootstrap, root string) []string {
	return domain.TeamDescendantIDs(data, root)
}

// teamWriteMembers selects the members whose team rows a write changes: a
// deleted team's, or, for a team below a new parent, those of the team and
// everything below it. ok is false for every other write. SQLite needs no
// selection.
func teamWriteMembers(ctx context.Context, tx *sqlTx, data *domain.Bootstrap, eventType, teamID string, payload []byte) (users []string, ok bool, err error) {
	teams := []string{teamID}
	switch eventType {
	case "team.deleted":
	case "team.settings_updated":
		var change map[string]json.RawMessage
		if json.Unmarshal(payload, &change) != nil || change["parentTeamId"] == nil {
			return nil, false, nil
		}
		teams = append(teams, descendantTeamIDs(data, teamID)...)
	default:
		return nil, false, nil
	}
	if tx.dialect == "sqlite" {
		return nil, true, nil
	}
	clause, args := bindList("team_id", teams)
	rows, err := memberTeamRows(ctx, tx, "workspace_id=? AND "+clause, append([]any{data.Workspace.ID}, args...)...)
	for _, row := range rows {
		users = append(users, row.user)
	}
	slices.Sort(users)
	return slices.Compact(users), true, err
}

// lockTeamWriteMembers locks those members' rows, and the actor's, which the
// transaction may lock next. It precedes every lock on the workspace and its
// records, as in the writers of a membership. The transaction must use
// recordTxOptions.
func lockTeamWriteMembers(ctx context.Context, tx *sqlTx, data *domain.Bootstrap, eventType, teamID string, payload []byte, actors ...string) error {
	if tx.dialect == "sqlite" || tx.teamMembers != nil {
		return nil
	}
	users, ok, err := teamWriteMembers(ctx, tx, data, eventType, teamID, payload)
	if err != nil || !ok {
		return err
	}
	if err := lockMemberRows(ctx, tx, data.Workspace.ID, false, append(slices.Clone(users), actors...)...); err != nil {
		return err
	}
	tx.teamMembers = map[string]bool{}
	for _, user := range users {
		tx.teamMembers[user] = true
	}
	return nil
}

// teamMemberRounds bounds how often one attempt looks for members who joined.
// The first change to a membership holds the workspace's authorization epoch,
// which every join also changes, so later rounds normally find nobody.
const teamMemberRounds = 3

// writeTeamMembers writes the team rows of a team's move or deletion. It
// touches only members whose rows are locked, and takes those who joined since
// lockTeamWriteMembers. If it cannot, the write runs again, and the last
// attempt answers that the server is busy.
func writeTeamMembers(ctx context.Context, tx *sqlTx, data domain.Bootstrap, eventType, teamID string, payload []byte) error {
	if tx.dialect == "sqlite" {
		// One transaction writes at a time: one statement for all members.
		_, ok, err := teamWriteMembers(ctx, tx, &data, eventType, teamID, payload)
		if err != nil || !ok {
			return err
		}
		return writeTeamMemberRows(ctx, tx, data, eventType, teamID)
	}
	written := map[string]bool{}
	for range teamMemberRounds {
		users, ok, err := teamWriteMembers(ctx, tx, &data, eventType, teamID, payload)
		if err != nil || !ok {
			return err
		}
		users = slices.DeleteFunc(users, func(user string) bool { return written[user] })
		if len(users) == 0 {
			return nil
		}
		late := slices.DeleteFunc(slices.Clone(users), func(user string) bool { return tx.teamMembers[user] })
		if err := lockLateMemberRows(ctx, tx, data.Workspace.ID, late); err != nil {
			if code := DatabaseErrorCode(err); code == "mysql_3572" || code == "postgres_55P03" {
				return errors.Join(ErrDatabaseWriteBusy, ErrConcurrentWrite)
			}
			return err
		}
		for batch := range slices.Chunk(users, recordFenceBatch) {
			if err := writeTeamMemberRows(ctx, tx, data, eventType, teamID, batch...); err != nil {
				return err
			}
		}
		for _, user := range users {
			written[user] = true
		}
	}
	return errors.Join(ErrDatabaseWriteBusy, ErrConcurrentWrite)
}

// lockLateMemberRows locks members out of the global order, after the
// workspace's records. It never waits, so it cannot close a lock cycle.
func lockLateMemberRows(ctx context.Context, tx *sqlTx, workspaceID string, users []string) error {
	for batch := range slices.Chunk(users, recordFenceBatch) {
		accounts, ids := bindList("id", batch)
		if err := lockRows(ctx, tx, "SELECT id FROM auth_users WHERE "+accounts+" ORDER BY id"+fenceLock(tx, false)+" NOWAIT", ids...); err != nil {
			return err
		}
		members, args := bindList("user_id", batch)
		args = append([]any{workspaceID}, args...)
		if err := lockRows(ctx, tx, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND "+members+" ORDER BY user_id FOR UPDATE NOWAIT", args...); err != nil {
			return err
		}
		if err := lockRows(ctx, tx, "SELECT user_id FROM team_memberships WHERE workspace_id=? AND "+members+" ORDER BY team_id,user_id FOR UPDATE NOWAIT", args...); err != nil {
			return err
		}
	}
	return nil
}

func writeTeamMemberRows(ctx context.Context, tx *sqlTx, data domain.Bootstrap, eventType, teamID string, users ...string) error {
	if eventType != "team.deleted" {
		return syncTeamAncestorMembers(ctx, tx, data, teamID, users...)
	}
	clause, args := "", []any{data.Workspace.ID, teamID}
	if len(users) > 0 {
		members, values := bindList("user_id", users)
		clause, args = " AND "+members, append(args, values...)
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM team_memberships WHERE workspace_id=? AND team_id=?`+clause, args...)
	return err
}

// Memberships propagate upward as ordinary members. Existing owner roles are
// retained, and detaching a subtree does not silently remove memberships.
func syncTeamAncestorMembers(ctx context.Context, tx *sqlTx, data domain.Bootstrap, teamID string, userIDs ...string) error {
	ids := append([]string{teamID}, descendantTeamIDs(&data, teamID)...)
	clause, values := bindList("team_id", ids)
	if len(userIDs) > 0 {
		userClause, userValues := bindList("user_id", userIDs)
		clause += " AND " + userClause
		values = append(values, userValues...)
	}
	seen := map[string]bool{teamID: true}
	for parent := data.TeamSettings[teamID].ParentTeamID; parent != "" && !seen[parent]; parent = data.TeamSettings[parent].ParentTeamID {
		seen[parent] = true
		args := append([]any{parent, data.Workspace.ID}, values...)
		_, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) SELECT workspace_id,?,user_id,'member',MIN(joined_at) FROM team_memberships WHERE workspace_id=? AND `+clause+` AND user_id IN (SELECT user_id FROM workspace_memberships WHERE workspace_id=team_memberships.workspace_id AND role<>'guest' AND status='active') GROUP BY workspace_id,user_id ON CONFLICT(workspace_id,team_id,user_id) DO NOTHING`, args...)
		if err != nil {
			return err
		}
	}
	return nil
}
