package store

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"
)

// The group row serializes comparisons, including an empty replacement.
// Only group edits lock this row. Profile writes read roles without a group
// lock after taking the same membership and workspace locks as this writer.
func (s *SQLiteStore) writeSCIMGroup(ctx context.Context, ws, id string, add, remove []string, update *SCIMGroup, replace, drop bool) error {
	var changed []string
	var replaced string
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		changed, replaced = nil, ""
		if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
			return err
		}
		lock := ""
		if tx.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		var oldRole string
		if err := tx.QueryRowContext(ctx, "SELECT role FROM scim_groups WHERE workspace_id=? AND id=?"+lock, ws, id).Scan(&oldRole); err != nil {
			return err
		}
		members, err := queryStrings(ctx, tx, "SELECT user_id FROM scim_group_memberships WHERE workspace_id=? AND group_id=? ORDER BY user_id", ws, id)
		if err != nil {
			return err
		}
		current := map[string]bool{}
		for _, user := range members {
			current[user] = true
		}
		desired := map[string]bool{}
		if !replace {
			maps.Copy(desired, current)
		}
		for _, user := range remove {
			delete(desired, user)
		}
		for _, user := range add {
			desired[user] = true
		}
		affected := map[string]bool{}
		for user := range current {
			if !desired[user] || update != nil || replace {
				affected[user] = true
			}
		}
		for user := range desired {
			if !current[user] || update != nil || replace {
				affected[user] = true
			}
		}
		ids := slices.Sorted(maps.Keys(affected))
		roles := oldRole != "" || update != nil && update.Role != ""
		var viewer lockedViewer
		var targets []string
		if roles {
			admins, err := scimAdministrators(ctx, tx, ws)
			if err != nil {
				return err
			}
			targets = append(slices.Clone(ids), admins...)
			slices.Sort(targets)
			targets = slices.Compact(targets)
			// Only the workspace role changes. Lock these rows together before
			// checking the viewer or choosing the administrator to retain.
			if tx.dialect != "sqlite" {
				for chunk := range slices.Chunk(targets, 500) {
					clause, args := bindList("user_id", chunk)
					if err := lockRows(ctx, tx, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "user_id")+" FOR UPDATE", append([]any{ws}, args...)...); err != nil {
						return err
					}
				}
			}
			viewer, err = s.lockViewerAfterMemberships(ctx, tx, ws, "")
			if err != nil {
				return err
			}
		}
		stamp := formatStoredTime(time.Now())
		modified := false
		for _, user := range ids {
			if desired[user] == current[user] {
				continue
			}
			modified = true
			if desired[user] {
				_, err = tx.ExecContext(ctx, "INSERT INTO scim_group_memberships(workspace_id,group_id,user_id,updated_at) VALUES(?,?,?,?) ON CONFLICT(group_id,user_id) DO NOTHING", ws, id, user, stamp)
			} else {
				_, err = tx.ExecContext(ctx, "DELETE FROM scim_group_memberships WHERE workspace_id=? AND group_id=? AND user_id=?", ws, id, user)
			}
			if err != nil {
				return err
			}
		}
		switch {
		case drop:
			if _, err = tx.ExecContext(ctx, "DELETE FROM scim_team_memberships WHERE workspace_id=? AND group_id=?", ws, id); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "DELETE FROM scim_groups WHERE workspace_id=? AND id=?", ws, id)
		case update != nil:
			_, err = tx.ExecContext(ctx, "UPDATE scim_groups SET external_id=?,display_name=?,role=?,updated_at=? WHERE workspace_id=? AND id=?", update.ExternalID, update.DisplayName, update.Role, stamp, ws, id)
		case modified:
			_, err = tx.ExecContext(ctx, "UPDATE scim_groups SET updated_at=? WHERE workspace_id=? AND id=?", stamp, ws, id)
		}
		if err != nil || !roles {
			return err
		}
		changed, replaced, err = s.applySCIMRoles(ctx, tx, viewer, targets)
		return err
	})
	if err != nil {
		return err
	}
	s.reloadReplacedViewer(ctx, replaced)
	for _, user := range changed {
		s.accountAccessChanged(user)
	}
	return nil
}

func (s *SQLiteStore) applySCIMRoles(ctx context.Context, tx *sqlTx, v lockedViewer, ids []string) ([]string, string, error) {
	ws := v.workspaceID
	states, roles, err := scimRoleChanges(ctx, tx, ws, ids)
	if err != nil {
		return nil, "", err
	}
	var changed []string
	replaceViewer := false
	// Apply all promotions before checking departures against the new list.
	for _, admin := range []bool{true, false} {
		for _, id := range ids {
			role := roles[id]
			if role == "" || isWorkspaceAdminRole(role) != admin {
				continue
			}
			v.userID = id
			if !admin && isWorkspaceAdminRole(states[id].Role) {
				if err := v.requireOtherAdmin(ctx, tx); err != nil {
					if errors.Is(err, ErrLastAdmin) {
						continue
					}
					return nil, "", err
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_memberships SET role=? WHERE workspace_id=? AND user_id=?", role, ws, id); err != nil {
				return nil, "", err
			}
			changed = append(changed, id)
			if role == "guest" && v.viewer.String == id {
				replaceViewer = true
			}
		}
	}
	if replaceViewer {
		v.userID = v.viewer.String
		replaced, err := s.replaceLockedViewer(ctx, tx, v)
		return changed, replaced, err
	}
	return changed, "", nil
}

// The first row for a person uses the same precedence as a profile
// update. Without a group assignment their direct role applies.
func scimRoleChanges(ctx context.Context, tx *sqlTx, ws string, ids []string) (map[string]SCIMMemberState, map[string]string, error) {
	states := map[string]SCIMMemberState{}
	roles := map[string]string{}
	for batch := range slices.Chunk(ids, 500) {
		filter, args := bindList("w.user_id", batch)
		rows, err := tx.QueryContext(ctx, "SELECT w.user_id,w.role,w.status,COALESCE(("+scimGroupRoleSQL+"m.workspace_id=w.workspace_id AND m.user_id=w.user_id"+scimGroupRoleOrder+"),d.role,'') FROM workspace_memberships w LEFT JOIN scim_user_roles d ON d.workspace_id=w.workspace_id AND d.user_id=w.user_id WHERE w.workspace_id=? AND "+filter, append([]any{ws}, args...)...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var id, role string
			var state SCIMMemberState
			if err := rows.Scan(&id, &state.Role, &state.Status, &role); err != nil {
				rows.Close()
				return nil, nil, err
			}
			if role != "" && state.Role != role {
				states[id] = state
				roles[id] = role
			}
		}
		if err := rows.Close(); err != nil {
			return nil, nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	return states, roles, nil
}
