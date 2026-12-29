package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"

	"flow/api/internal/domain"
)

// The account and workspace memberships are locked before this call. Take
// both people's team rows together, then read the teams and their settings
// before writing any membership (which can advance the authorization epoch).
func (s *SQLiteStore) invitationTeamPolicy(ctx context.Context, tx *sqlTx, ws domain.Workspace, actor, user, senderRole string, planned map[string]bool, existing bool) (domain.Bootstrap, issueQueryMembership, error) {
	data := domain.Bootstrap{Workspace: ws, TeamSettings: map[string]domain.TeamSettings{}}
	asking := issueQueryMembership{Role: senderRole}
	if existing {
		ids, err := queryStrings(ctx, tx, "SELECT team_id FROM team_memberships WHERE workspace_id=? AND user_id=? ORDER BY team_id", ws.ID, user)
		if err != nil {
			return data, asking, err
		}
		for _, id := range ids {
			planned[id] = true
		}
	}
	if len(planned) == 0 {
		return data, asking, nil
	}
	keys := slices.Sorted(maps.Keys(planned))
	clause, args := bindList("team_id", keys)
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, "SELECT team_id,user_id,role,origin FROM team_memberships WHERE workspace_id=? AND user_id IN (?,?) AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "team_id,user_id")+lock, append([]any{ws.ID, actor, user}, args...)...)
	if err != nil {
		return data, asking, err
	}
	defer rows.Close()
	for rows.Next() {
		var m domain.TeamMember
		if err := rows.Scan(&m.TeamID, &m.UserID, &m.Role, &m.Origin); err != nil {
			return data, asking, err
		}
		if existing && m.UserID == user {
			data.TeamMembers = append(data.TeamMembers, m)
		}
		if m.UserID == actor {
			asking.Teams = append(asking.Teams, m)
		}
	}
	if err := rows.Err(); err != nil {
		return data, asking, err
	}
	if err := s.lockInvitationTeams(ctx, tx, &data, keys); err != nil {
		if databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" {
			return data, asking, ErrDatabaseWriteBusy
		}
		return data, asking, err
	}
	// Plan the entire new chain on retry, including children outside the invitation.
	changed := false
	for _, id := range keys {
		parent := data.TeamSettings[id].ParentTeamID
		if parent == "" || planned[parent] {
			continue
		}
		settings, err := s.readTeamChain(ctx, tx, data.Workspace.URLKey, &data, []string{parent}, true)
		if err != nil {
			return data, asking, err
		}
		for part := range settings {
			planned[part] = true
		}
		changed = true
	}
	if changed {
		return data, asking, ErrConcurrentWrite
	}
	return data, asking, nil
}

func openInvitationTeams(data domain.Bootstrap) map[string]bool {
	open := map[string]bool{}
	for _, team := range data.Teams {
		open[team.ID] = team.ArchivedAt == nil && !directoryExcludedTeam(team)
	}
	return open
}

// One person and one transaction attempt. Only remember memberships
// found under the invitation locks or inserted by this attempt.
func newConfirmedParents(ctx context.Context) map[string]bool {
	if ctx.Value(individualMembershipSQLKey{}) != nil {
		return nil
	}
	return map[string]bool{}
}

func addExistingTeamParents(ctx context.Context, tx *sqlTx, data domain.Bootstrap, user, role string, confirmed map[string]bool) ([]domain.TeamMemberChange, error) {
	open := openInvitationTeams(data)
	var changes []domain.TeamMemberChange
	for _, m := range data.TeamMembers {
		chain := teamChain(data.TeamSettings, m.TeamID)
		if len(chain) < 2 || slices.ContainsFunc(chain, func(id string) bool { return !open[id] }) {
			continue
		}
		added, err := addTeamAncestorMemberships(ctx, tx, data, chain, user, role, m.Origin, false, confirmed)
		if err != nil {
			return nil, err
		}
		changes = append(changes, added...)
	}
	return changes, nil
}

// Lock the current role before deciding between promotion and departure.
// An empty role means the suspended member is resuming their stored role.
func (s *SQLiteStore) prepareMemberReturn(ctx context.Context, tx *sqlTx, ws, user, role string, planned map[string]bool) error {
	if err := s.lockMembershipsOf(ctx, tx, ws, user); err != nil {
		return err
	}
	var current, state string
	if err := tx.QueryRowContext(ctx, "SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?", ws, user).Scan(&current, &state); err != nil {
		if err == sql.ErrNoRows {
			return ErrAuthForbidden
		}
		return err
	}
	if role == "" {
		if state != "suspended" {
			return ErrMemberStatusChanged
		}
		role = current
	} else if state != "active" || current != "guest" {
		if isWorkspaceAdminRole(current) && !isWorkspaceAdminRole(role) {
			v, err := s.lockViewerAfterMemberships(ctx, tx, ws, user)
			if err != nil {
				return err
			}
			return v.requireOtherAdmin(ctx, tx)
		}
		return nil
	}
	if !domain.InheritsParentTeams(role) {
		return nil
	}
	data, _, err := s.invitationTeamPolicy(ctx, tx, domain.Workspace{ID: ws}, "", user, "", planned, true)
	if err != nil {
		return err
	}
	_, err = addExistingTeamParents(ctx, tx, data, user, role, newConfirmedParents(ctx))
	return err
}

func invitationTeams(data domain.Bootstrap, asking issueQueryMembership, actor, user, role string, ids []string) []string {
	open := openInvitationTeams(data)
	var allowed []string
	for _, id := range ids {
		chain := teamChain(data.TeamSettings, id)
		if !domain.InheritsParentTeams(role) {
			chain = chain[:1]
		}
		if !slices.ContainsFunc(chain, func(team string) bool {
			return !open[team] || !membershipGain(data.TeamSettings, asking, team, user, actor).CanAddMember()
		}) {
			allowed = append(allowed, id)
		}
	}
	return allowed
}

func (s *SQLiteStore) lockInvitationTeams(ctx context.Context, tx *sqlTx, data *domain.Bootstrap, ids []string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE NOWAIT"
	}
	if err := s.readInlineTeams(ctx, tx, data, lock); err != nil {
		return err
	}
	clause, args := bindList("record_key", ids)
	rows, err := tx.QueryContext(ctx, "SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teamSettings','teams') AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "field,record_key")+lock, append([]any{data.Workspace.URLKey}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var field, id string
		var raw []byte
		if err := rows.Scan(&field, &id, &raw); err != nil {
			return err
		}
		switch field {
		case "teams":
			var team domain.Team
			if err := json.Unmarshal(raw, &team); err != nil {
				return err
			}
			if team.ID == id {
				data.Teams = append(data.Teams, team)
			}
		case "teamSettings":
			var value domain.TeamSettings
			if err := json.Unmarshal(raw, &value); err != nil {
				return err
			}
			data.TeamSettings[id] = value
		}
	}
	return rows.Err()
}

// A collection kept inline has no individual rows.
func (s *SQLiteStore) readInlineTeams(ctx context.Context, tx *sqlTx, data *domain.Bootstrap, lock string) error {
	var teams, settings sql.NullString
	column, value := "workspace_key", data.Workspace.URLKey
	if value == "" {
		column, value = "workspace_id", data.Workspace.ID
	}
	err := tx.QueryRowContext(ctx, "SELECT workspace_key,"+s.jsonText("data", "teams")+","+s.jsonText("data", "teamSettings")+" FROM workspace_states WHERE "+column+"=?"+lock, value).Scan(&data.Workspace.URLKey, &teams, &settings)
	if err != nil {
		return err
	}
	if teams.Valid {
		if err := json.Unmarshal([]byte(teams.String), &data.Teams); err != nil {
			return err
		}
	}
	if settings.Valid {
		if err := json.Unmarshal([]byte(settings.String), &data.TeamSettings); err != nil {
			return err
		}
	}
	if data.TeamSettings == nil {
		data.TeamSettings = map[string]domain.TeamSettings{}
	}
	return nil
}
