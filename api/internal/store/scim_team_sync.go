package store

import (
	"context"
	"database/sql"
	"slices"
)

// Read both lists in one statement. The first read plans the account locks.
// The second, under the group lock, must agree before any membership changes.
func scimTeamSelection(ctx context.Context, db metadataReader, ws, team, group string) (map[string]bool, map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT user_id,-1 FROM scim_group_memberships WHERE workspace_id=? AND group_id=? UNION ALL SELECT user_id,managed FROM scim_team_memberships WHERE workspace_id=? AND team_id=? AND group_id=?", ws, group, ws, team, group)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	next, previous := map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var user string
		var managed int
		if err := rows.Scan(&user, &managed); err != nil {
			return nil, nil, err
		}
		if managed < 0 {
			next[user] = true
		} else {
			previous[user] = managed == 1
		}
	}
	return next, previous, rows.Err()
}

// Other mappings matter when deciding whether an existing membership is
// managed, and whether this is the last group to release it.
func otherSCIMTeamGroups(ctx context.Context, tx *sqlTx, ws, team, group string, users []string) (map[string]bool, error) {
	others := map[string]bool{}
	for batch := range slices.Chunk(users, 500) {
		clause, args := bindList("user_id", batch)
		rows, err := tx.QueryContext(ctx, "SELECT user_id,MAX(managed) FROM scim_team_memberships WHERE workspace_id=? AND team_id=? AND group_id<>? AND "+clause+" GROUP BY user_id", append([]any{ws, team, group}, args...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var managed int
			if err := rows.Scan(&id, &managed); err != nil {
				rows.Close()
				return nil, err
			}
			others[id] = managed == 1
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return others, nil
}

func checkSCIMTeamPage(result sql.Result, err error, want int) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != int64(want) {
		return ErrConcurrentWrite
	}
	return nil
}

// Only changed mappings are written. Retained parents keep their existing
// mapping even when the person is no longer in the linked group.
func writeSCIMTeamMappings(ctx context.Context, tx *sqlTx, ws, team, group, stamp string, users []string, previous, desired map[string]bool) error {
	var remove, add, release []string
	for _, id := range users {
		old, had := previous[id]
		managed, keep := desired[id]
		if had == keep && old == managed {
			continue
		}
		if had && keep && !managed {
			release = append(release, id)
			continue
		}
		if had {
			remove = append(remove, id)
		}
		if keep {
			add = append(add, id)
		}
	}
	for batch := range slices.Chunk(release, 500) {
		clause, args := bindList("user_id", batch)
		result, err := tx.ExecContext(ctx, "UPDATE scim_team_memberships SET managed=0,updated_at=? WHERE workspace_id=? AND team_id=? AND group_id=? AND managed=1 AND "+clause, append([]any{stamp, ws, team, group}, args...)...)
		if err := checkSCIMTeamPage(result, err, len(batch)); err != nil {
			return err
		}
	}
	for batch := range slices.Chunk(remove, 500) {
		clause, args := bindList("user_id", batch)
		result, err := tx.ExecContext(ctx, "DELETE FROM scim_team_memberships WHERE workspace_id=? AND team_id=? AND group_id=? AND "+clause, append([]any{ws, team, group}, args...)...)
		if err := checkSCIMTeamPage(result, err, len(batch)); err != nil {
			return err
		}
	}
	for batch := range slices.Chunk(add, 500) {
		// Bind the smaller set for a mixed page, so the rows still arrive
		// in primary key order and the parameter count stays below 1,000.
		var byManaged [2][]string
		for _, id := range batch {
			i := boolInt(desired[id])
			byManaged[i] = append(byManaged[i], id)
		}
		minority := 0
		if len(byManaged[1]) < len(byManaged[0]) {
			minority = 1
		}
		match, marked := bindList("user_id", byManaged[minority])
		clause, people := bindList("user_id", batch)
		args := append([]any{team}, marked...)
		args = append(args, stamp, ws, group)
		values := " THEN 0 ELSE 1 END"
		if minority == 1 {
			values = " THEN 1 ELSE 0 END"
		}
		query := "INSERT INTO scim_team_memberships(workspace_id,team_id,group_id,user_id,managed,updated_at) SELECT workspace_id,?,group_id,user_id,CASE WHEN " + match + values + ",? FROM scim_group_memberships WHERE workspace_id=? AND group_id=? AND " + clause + " ORDER BY " + rowLockOrder(tx.dialect, "user_id")
		result, err := tx.ExecContext(ctx, query, append(args, people...)...)
		if err := checkSCIMTeamPage(result, err, len(batch)); err != nil {
			return err
		}
	}
	return nil
}
