package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// VisitDocumentTrashRecipients keeps the input position for each match. The empty
// first branch supplies the membership column’s type and collation to the union.
func (s *SQLiteStore) VisitDocumentTrashRecipients(ctx context.Context, workspaceID string, ids []string, visit func(string, domain.User, string, []string)) error {
	ctx = s.db.withCriticalReads(ctx)
	visitOne := func(id string) error {
		user, role, memberships, err := s.resourceAccessPrincipal(ctx, workspaceID, id)
		if errors.Is(err, ErrAuthForbidden) {
			return nil
		}
		if err != nil {
			return err
		}
		teams := make([]string, len(memberships))
		for i, membership := range memberships {
			teams[i] = membership.TeamID
		}
		visit(id, user, role, teams)
		return nil
	}
	if len(ids) == 1 {
		return visitOne(ids[0])
	}
	members, teams := make([]domain.WorkspaceMember, len(ids)), make([][]string, len(ids))
	args, selection := make([]any, 0, len(ids)+1), make([]string, 0, len(ids))
	for i, id := range ids {
		if isApplicationUserID(id) {
			continue
		}
		teams[i] = []string{}
		args = append(args, id)
		selection = append(selection, "SELECT ? AS id,"+strconv.Itoa(i)+" AS pos")
	}
	if len(args) > 0 {
		query := `SELECT requested.pos,u.id,COALESCE(u.email,''),u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.deleted_at,m.role,m.status,t.team_id
		FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
		JOIN (SELECT user_id AS id,-1 AS pos FROM workspace_memberships WHERE 1=0 UNION ALL ` + strings.Join(selection, " UNION ALL ") + `) requested ON m.user_id=requested.id
		LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id
		WHERE m.workspace_id=? AND m.status='active' ORDER BY t.team_id`
		if err := s.db.visitAuthorizationRows(ctx, telemetry.AuthorizationPrincipal, telemetry.PresenceMembership, query, append(args, workspaceID), func(rows *sql.Rows) error {
			var pos, active int
			var m domain.WorkspaceMember
			var verified, deleted, team sql.NullString
			if err := rows.Scan(&pos, &m.User.ID, &m.User.Email, &m.User.Name, &m.User.DisplayName, &m.User.AvatarURL, &verified, &active, &deleted, &m.Role, &m.Status, &team); err != nil {
				return err
			}
			m.User.Active, m.User.EmailVerified, m.User.Deleted = active == 1, verified.Valid, deleted.Valid
			members[pos] = m
			if team.Valid {
				teams[pos] = append(teams[pos], team.String)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for pos, m := range members {
		// Check each app's membership at its turn, including aliases matched by SQL.
		if isApplicationUserID(ids[pos]) || isApplicationUserID(m.User.ID) {
			if err := visitOne(ids[pos]); err != nil {
				return err
			}
		} else if m.Status == "active" && m.User.ID != "" {
			visit(ids[pos], m.User, m.Role, teams[pos])
		}
	}
	return nil
}
