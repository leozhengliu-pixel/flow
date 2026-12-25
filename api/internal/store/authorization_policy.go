package store

import (
	"context"
	"slices"

	"flow/api/internal/domain"
)

func (r *ResourceRead) authorizationPrincipal(ctx context.Context, workspaceID, userID string) (domain.User, string, []domain.TeamMember, error) {
	read := &DocumentRead{owner: r}
	if err := read.documentProjectionRows(ctx,
		[]string{"u.id", "u.email", "u.name", "u.display_name", "u.avatar_url", "u.email_verified_at", "u.active", "u.deleted_at", "m.role", "m.status", "t.team_id", "t.role"},
		`FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id WHERE m.workspace_id=? AND m.user_id=?`,
		workspaceID, userID); err != nil {
		return domain.User{}, "", nil, err
	}
	return r.store.resourceAccessPrincipal(ctx, workspaceID, userID)
}

// Select the teams named by a point route and the ancestors their policy can
// depend on, using the installed generation's team directory.
func authorizationTeamPolicy(source domain.Bootstrap, ids []string) ([]domain.Team, map[string]domain.TeamSettings) {
	return selectAuthorizationTeams(source, ids, make(map[string]bool, len(ids)))
}

func selectAuthorizationTeams(source domain.Bootstrap, ids []string, wanted map[string]bool) ([]domain.Team, map[string]domain.TeamSettings) {
	settings := make(map[string]domain.TeamSettings, len(ids))
	var teams []domain.Team
	for _, id := range ids {
		for id != "" && !wanted[id] {
			wanted[id] = true
			value, found := source.TeamSettings[id]
			if found {
				settings[id] = domain.TeamSettings{ParentTeamID: value.ParentTeamID, Access: value.Access, MembershipRestriction: value.MembershipRestriction}
			}
			index, found := source.TeamByID[id]
			// A filtered directory can still carry the original row offsets.
			if len(source.TeamByID) != len(source.Teams) || !found || index < 0 || index >= len(source.Teams) || source.Teams[index].ID != id {
				index = slices.IndexFunc(source.Teams, func(team domain.Team) bool { return team.ID == id })
				found = index != -1
			}
			if found {
				team := source.Teams[index]
				teams = append(teams, domain.Team{ID: team.ID, Private: team.Private, Key: team.Key, ExternalSource: team.ExternalSource, ArchivedAt: team.ArchivedAt, RetiredAt: team.RetiredAt})
			}
			id = value.ParentTeamID
		}
	}
	return teams, settings
}

// PersonalAPIKeyTeamsVisible applies the key's team content policy to the
// mutation actor. Scoped writers provide the actor's live team grants, and
// the installed directory supplies the selected teams' ancestor policy.
func (s *SQLiteStore) PersonalAPIKeyTeamsVisible(data *domain.Bootstrap, ids []string) bool {
	if len(ids) == 0 {
		return true
	}
	source := *data
	if s.BoundedMetadataEnabled() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		source = s.workspaces[data.Workspace.URLKey]
		if source.Workspace.ID != data.Workspace.ID {
			return false
		}
	}
	teams, settings := authorizationTeamPolicy(source, ids)
	policy := domain.Bootstrap{Teams: teams, TeamSettings: settings, Viewer: data.Viewer, ViewerRole: data.ViewerRole}
	for _, id := range data.ViewerTeamIDs {
		policy.TeamMembers = append(policy.TeamMembers, domain.TeamMember{TeamID: id, UserID: data.Viewer.ID, Role: "member"})
	}
	visible := visibleTeamSet(&policy, data.Viewer.ID, data.ViewerRole)
	content := viewerTeamScope(policy, visible, data.Viewer.ID, data.ViewerRole).Content
	return !slices.ContainsFunc(ids, func(id string) bool { return !content[id] })
}

// issueAuthorizationPersonKnown tests one assignee against the live member
// directory and the guest's team scope. Former members still reach the write
// so it can distinguish keeping an existing assignee from naming one anew.
func (s *SQLiteStore) issueAuthorizationPersonKnown(ctx context.Context, workspaceID, viewerID, role string, allowed map[string]bool, id string) (bool, error) {
	args := []any{workspaceID, id}
	guest := ""
	if role == "guest" && id != viewerID {
		teams := make([]string, 0, len(allowed))
		for team := range allowed {
			teams = append(teams, team)
		}
		slices.Sort(teams)
		clause, values := bindList("t.team_id", teams)
		guest = " AND EXISTS (SELECT 1 FROM team_memberships t WHERE t.workspace_id=m.workspace_id AND t.user_id=m.user_id AND " + clause + ")"
		args = append(args, values...)
	}
	args = append(args, workspaceID, id)
	var known bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM workspace_memberships m WHERE m.workspace_id=? AND `+s.metadataRecordKeyEquals("m.user_id", "?")+` AND
		(m.status<>'active' OR (EXISTS (SELECT 1 FROM auth_users u WHERE u.id=m.user_id)`+guest+`))
	) OR EXISTS (
		SELECT 1 FROM workspace_departures d WHERE d.workspace_id=? AND `+s.metadataRecordKeyEquals("d.user_id", "?")+` AND NOT EXISTS (
			SELECT 1 FROM workspace_memberships m WHERE m.workspace_id=d.workspace_id AND m.user_id=d.user_id))`, args...).Scan(&known)
	return known, err
}
