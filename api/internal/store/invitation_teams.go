package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"flow/api/internal/domain"
)

// The account and workspace memberships are locked before this call. Take
// both people's team rows together, then read the teams and their settings
// before writing any membership (which can advance the authorization epoch).
func (s *SQLiteStore) invitationTeams(ctx context.Context, tx *sqlTx, ws domain.Workspace, actor, user, role string, ids []string, planned map[string]bool) (domain.Bootstrap, []string, error) {
	data := domain.Bootstrap{Workspace: ws, TeamSettings: map[string]domain.TeamSettings{}}
	var asking issueQueryMembership
	err := tx.QueryRowContext(ctx, "SELECT m.role FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id WHERE m.workspace_id=? AND m.user_id=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL", ws.ID, actor).Scan(&asking.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return data, nil, nil
	}
	if err != nil {
		return data, nil, err
	}
	keys := slices.Sorted(maps.Keys(planned))
	clause, args := bindList("team_id", keys)
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, "SELECT team_id,user_id,role FROM team_memberships WHERE workspace_id=? AND user_id IN (?,?) AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "team_id,user_id")+lock, append([]any{ws.ID, actor, user}, args...)...)
	if err != nil {
		return data, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m domain.TeamMember
		if err := rows.Scan(&m.TeamID, &m.UserID, &m.Role); err != nil {
			return data, nil, err
		}
		if m.UserID == actor {
			asking.Teams = append(asking.Teams, m)
		}
	}
	if err := rows.Err(); err != nil {
		return data, nil, err
	}
	if err := s.lockInvitationTeams(ctx, tx, &data, keys); err != nil {
		if databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" {
			return data, nil, ErrDatabaseWriteBusy
		}
		return data, nil, err
	}
	open := map[string]bool{}
	for _, team := range data.Teams {
		open[team.ID] = team.ArchivedAt == nil && !directoryExcludedTeam(team)
	}
	var allowed []string
	for _, id := range ids {
		chain := teamChain(data.TeamSettings, id)
		for _, part := range chain {
			if !planned[part] {
				// Discover the rest of a moved chain without taking locks out of order.
				settings, err := s.readTeamChain(ctx, tx, ws.URLKey, &data, []string{part}, true)
				if err != nil {
					return data, nil, err
				}
				for parent := range settings {
					planned[parent] = true
				}
				return data, nil, ErrConcurrentWrite
			}
		}
		if !domain.InheritsParentTeams(role) {
			chain = chain[:1]
		}
		if !slices.ContainsFunc(chain, func(team string) bool {
			return !open[team] || !membershipGain(data.TeamSettings, asking, team, user, actor).CanAddMember()
		}) {
			allowed = append(allowed, id)
		}
	}
	return data, allowed, nil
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
	err := tx.QueryRowContext(ctx, "SELECT "+s.jsonText("data", "teams")+","+s.jsonText("data", "teamSettings")+" FROM workspace_states WHERE workspace_key=?"+lock, data.Workspace.URLKey).Scan(&teams, &settings)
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
