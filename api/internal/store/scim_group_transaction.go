package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"flow/api/internal/domain"
)

// SCIMGroupChanges describes one committed edit. The group headers omit
// the member lists. Added and Removed hold the IDs actually written.
type SCIMGroupChanges struct {
	ParentChanges           []domain.TeamMemberChange
	Before, After           SCIMGroup
	Added, Removed          []string
	MembersBefore           int
	RolesBefore, RolesAfter map[string]SCIMMemberState
}

// The group row serializes comparisons, including an empty replacement.
// Only group edits lock this row. Profile writes read roles without a group
// lock after taking the same membership and workspace locks as this writer.
func (s *SQLiteStore) writeSCIMGroup(ctx context.Context, ws, id string, add, remove []string, update *SCIMGroup, replace, drop bool, create *SCIMGroup) (SCIMGroupChanges, error) {
	add = slices.Sorted(slices.Values(add))
	var changes SCIMGroupChanges
	var replaced string
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		changes = SCIMGroupChanges{Before: SCIMGroup{ID: id, WorkspaceID: ws}}
		replaced = ""
		if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
			return err
		}
		lock := ""
		if tx.dialect != "sqlite" {
			if _, err := lockTeamAccounts(ctx, tx, add); err != nil {
				return err
			}
			lock = " FOR UPDATE"
		}
		before := &changes.Before
		var members []string
		var err error
		if create != nil {
			*before = *create
		} else {
			if err := tx.QueryRowContext(ctx, "SELECT role,display_name,external_id FROM scim_groups WHERE workspace_id=? AND id=?"+lock, ws, id).Scan(&before.Role, &before.DisplayName, &before.ExternalID); err != nil {
				return err
			}
			members, err = queryStrings(ctx, tx, "SELECT user_id FROM scim_group_memberships WHERE workspace_id=? AND group_id=? ORDER BY user_id", ws, id)
			if err != nil {
				return err
			}
		}
		changes.After = changes.Before
		if update != nil {
			changes.After.Role, changes.After.DisplayName, changes.After.ExternalID = update.Role, update.DisplayName, update.ExternalID
		}
		changes.MembersBefore = len(members)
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
		roles := (create == nil || replace) && (before.Role != "" || update != nil && update.Role != "")
		var targets []string
		if roles {
			admins, err := scimAdministrators(ctx, tx, ws)
			if err != nil {
				return err
			}
			targets, err = lockSCIMRoleTargets(ctx, tx, ws, ids, admins)
			if err != nil {
				return err
			}
		}
		viewer, err := s.lockDirectoryViewer(ctx, tx, ws, "")
		if err != nil {
			return err
		}
		// Request-local resolution can predate a directory or erasure change.
		for batch := range slices.Chunk(add, 500) {
			filter, args := bindList("u.id", batch)
			var eligible int
			err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_users u WHERE u.deleted_at IS NULL
 AND EXISTS (SELECT 1 FROM auth_identities i WHERE i.user_id=u.id AND i.provider='scim' AND i.issuer=?)
 AND NOT EXISTS (SELECT 1 FROM workspace_departures d WHERE d.workspace_id=? AND d.user_id=u.id AND d.role IN (?,?))
 AND `+filter, append([]any{ws, ws, departureRoleErasing, DepartureRoleErased}, args...)...).Scan(&eligible)
			if err != nil {
				return err
			}
			if eligible != len(batch) {
				return ErrSCIMMemberNotFound
			}
			keys := make([]string, len(batch))
			for i, user := range batch {
				keys[i] = eventAggregateKey(user)
			}
			filter, args = bindList("aggregate_id", keys)
			var started int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='workspace_member.erased' AND `+filter, append([]any{ws}, args...)...).Scan(&started); err != nil {
				return err
			}
			if started != 0 {
				return ErrSCIMMemberNotFound
			}
		}
		stamp := formatStoredTime(time.Now())
		if create != nil {
			if err := s.checkSCIMGroupUnique(ctx, tx, ws, "", before.ExternalID, before.DisplayName); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO scim_groups(id,workspace_id,external_id,display_name,role,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, id, ws, before.ExternalID, before.DisplayName, before.Role, stamp, stamp); err != nil {
				return err
			}
		}
		ids = slices.DeleteFunc(ids, func(user string) bool { return desired[user] == current[user] })
		// The group serializes edits and the account and role locks are in
		// order. Keep IDs sorted within each operation for writes and audit.
		if len(ids) > 2 && ctx.Value(individualMembershipSQLKey{}) == nil {
			first := desired[ids[0]]
			var later []string
			early := ids[:0]
			for _, user := range ids {
				if desired[user] == first {
					early = append(early, user)
				} else {
					later = append(later, user)
				}
			}
			ids = append(early, later...)
		}
		for len(ids) > 0 {
			adding := desired[ids[0]]
			n := 1
			for n < min(500, len(ids)) && desired[ids[n]] == adding {
				n++
			}
			page := ids[:n]
			ids = ids[n:]
			var result sql.Result
			if adding {
				clause, args := bindList("id", page)
				result, err = tx.ExecContext(ctx, "INSERT INTO scim_group_memberships(workspace_id,group_id,user_id,updated_at) SELECT ?,?,id,? FROM auth_users WHERE "+clause+" ORDER BY id ON CONFLICT(group_id,user_id) DO NOTHING", append([]any{ws, id, stamp}, args...)...)
				changes.Added = append(changes.Added, page...)
			} else {
				clause, args := bindList("user_id", page)
				result, err = tx.ExecContext(ctx, "DELETE FROM scim_group_memberships WHERE workspace_id=? AND group_id=? AND "+clause, append([]any{ws, id}, args...)...)
				changes.Removed = append(changes.Removed, page...)
			}
			if err := checkSCIMTeamPage(result, err, n); err != nil {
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
		case create == nil && len(changes.Added)+len(changes.Removed) > 0:
			_, err = tx.ExecContext(ctx, "UPDATE scim_groups SET updated_at=? WHERE workspace_id=? AND id=?", stamp, ws, id)
		}
		if err != nil || !roles {
			return err
		}
		replaced, err = s.applySCIMRoles(ctx, tx, viewer, targets, &changes)
		return err
	})
	if err != nil {
		return SCIMGroupChanges{}, err
	}
	s.reloadReplacedViewer(context.WithoutCancel(ctx), replaced)
	for user := range changes.RolesAfter {
		if changes.RolesBefore[user].Role == "guest" && changes.RolesAfter[user].Status == "active" {
			changes.ParentChanges = append(changes.ParentChanges, s.restoreSCIMParents(context.WithoutCancel(ctx), ws, user)...)
		}
		s.accountAccessChanged(user)
	}
	return changes, nil
}

func (s *SQLiteStore) applySCIMRoles(ctx context.Context, tx *sqlTx, v lockedViewer, ids []string, changes *SCIMGroupChanges) (string, error) {
	ws := v.workspaceID
	states, roles, err := scimRoleChanges(ctx, tx, ws, ids)
	if err != nil {
		return "", err
	}
	changes.RolesBefore = map[string]SCIMMemberState{}
	changes.RolesAfter = map[string]SCIMMemberState{}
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
					return "", err
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_memberships SET role=? WHERE workspace_id=? AND user_id=?", role, ws, id); err != nil {
				return "", err
			}
			changes.RolesBefore[id] = states[id]
			changes.RolesAfter[id] = SCIMMemberState{Role: role, Status: states[id].Status}
			if role == "guest" && v.viewer.String == id {
				replaceViewer = true
			}
		}
	}
	if replaceViewer {
		v.userID = v.viewer.String
		return s.replaceLockedViewer(ctx, tx, v)
	}
	return "", nil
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

func lockSCIMRoleTargets(ctx context.Context, tx *sqlTx, ws string, ids, admins []string) ([]string, error) {
	targets := append(slices.Clone(ids), admins...)
	slices.Sort(targets)
	targets = slices.Compact(targets)
	// Lock the memberships together before
	// checking the viewer or choosing the administrator to retain.
	if tx.dialect != "sqlite" {
		for chunk := range slices.Chunk(targets, 500) {
			clause, args := bindList("user_id", chunk)
			if err := lockRows(ctx, tx, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "user_id")+" FOR UPDATE", append([]any{ws}, args...)...); err != nil {
				return nil, err
			}
		}
	}
	return targets, nil
}

// Lock the subject and directory administrators in one membership pass.
// A concurrent promotion can change the selection before the workspace lock.
func (s *SQLiteStore) lockSCIMUserRoles(ctx context.Context, tx *sqlTx, ws, user string) (lockedViewer, []string, error) {
	if tx.dialect == "sqlite" {
		if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
			return lockedViewer{}, nil, err
		}
	} else if err := lockMembershipAccount(ctx, tx, user); err != nil {
		return lockedViewer{}, nil, err
	}
	admins, err := scimAdministrators(ctx, tx, ws)
	if err != nil {
		return lockedViewer{}, nil, err
	}
	if _, err := lockSCIMRoleTargets(ctx, tx, ws, []string{user}, admins); err != nil {
		return lockedViewer{}, nil, err
	}
	if tx.dialect != "sqlite" {
		if err := lockMemberTeams(ctx, tx, ws, user); err != nil {
			return lockedViewer{}, nil, err
		}
	}
	v, err := s.lockDirectoryViewer(ctx, tx, ws, user)
	if err != nil {
		return v, nil, err
	}
	current, err := scimAdministrators(ctx, tx, ws)
	if err == nil && !slices.Equal(current, admins) {
		return v, nil, ErrConcurrentWrite
	}
	return v, slices.DeleteFunc(admins, func(id string) bool { return id == user }), err
}
