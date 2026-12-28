package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

type teamSettingsPatchKey struct{}

// TeamSettingsPatchAuthorization binds the request to a workspace and its
// permission requirements. The writer resolves the role and grants again.
type TeamSettingsPatchAuthorization struct {
	WorkspaceID     string
	Key             *domain.APIKey
	OwnersOnly      bool
	CheckCredential func(context.Context) error
	// AllowMember decides about every parent team that gains a member of the
	// team when it moves; its error refuses the move.
	AllowMember func(TeamMembershipGain) error
}

func (a TeamSettingsAccess) AllowsPatch(ownersOnly bool) bool {
	if isWorkspaceAdminRole(a.WorkspaceRole) {
		return true
	}
	if a.WorkspaceRole == "guest" {
		return false
	}
	return a.TeamRole == "owner" || !ownersOnly && a.TeamRole == "member" &&
		(a.SettingsPermission == "allMembers" || a.SettingsPermission == "teamMembers")
}

type teamSettingsPatchScope struct {
	authorization *TeamSettingsPatchAuthorization
}

func (p teamSettingsPatchScope) development() bool { return p.authorization == nil }

// WithTeamSettingsPatch marks the HTTP callback's scoped metadata and issue
// inputs. Only trusted development-mode callers can omit authorization.
func WithTeamSettingsPatch(ctx context.Context, authorization *TeamSettingsPatchAuthorization, resolve func(*domain.Bootstrap) []string) context.Context {
	return context.WithValue(WithTeamIssueCascade(ctx, resolve), teamSettingsPatchKey{}, teamSettingsPatchScope{authorization})
}

func teamSettingsPatchFromContext(ctx context.Context, event string, payload any) (teamSettingsPatchScope, domain.TeamSettingsMutationInput, bool) {
	patch, scoped := ctx.Value(teamSettingsPatchKey{}).(teamSettingsPatchScope)
	input, typed := payload.(domain.TeamSettingsMutationInput)
	return patch, input, scoped && typed && event == "team.settings_updated"
}

func teamSettingsPatchFields(input domain.TeamSettingsMutationInput, development, webhooks bool) []string {
	fields := []string{"viewer", "viewerRole", "teams", "teamSettings", "states"}
	// Cascades resolve the affected issue records using the usual references.
	cycles := input.ParentTeamID != nil || input.InheritCycles != nil && *input.InheritCycles
	if input.DefaultStateID != nil || cycles || privateTeamSettingsPatch(input) {
		fields = append(fields, "users", "labels", "projects", "issueTemplates")
	} else {
		if input.TriageActionUserIDs != nil {
			fields = append(fields, "users")
		}
		if input.DefaultIssueTemplateForMembersID != nil || input.DefaultIssueTemplateForNonMembersID != nil {
			fields = append(fields, "issueTemplates")
		}
	}
	if cycles {
		fields = append(fields, "cycleSettings", "cycles")
	}
	if input.DefaultProjectTemplateID != nil {
		fields = append(fields, "projectTemplates")
	}
	if input.ReleaseAutomations != nil {
		fields = append(fields, "releasePipelines")
	}
	if development && input.ParentTeamID != nil {
		fields = append(fields, "members", "teamMembers")
	} else if development && privateTeamSettingsPatch(input) {
		fields = append(fields, "teamMembers")
	}
	if webhooks {
		fields = append(fields, "webhooks", "loops", "integrationConnections")
	}
	return fields
}

func teamSettingsPatchCascadesMetadata(input domain.TeamSettingsMutationInput) bool {
	return input.DefaultStateID != nil || input.ParentTeamID != nil ||
		input.InheritCycles != nil && *input.InheritCycles || input.ApplyToSubTeams != nil && *input.ApplyToSubTeams
}

func privateTeamSettingsPatch(input domain.TeamSettingsMutationInput) bool {
	return input.Access != nil && *input.Access == "private"
}

func (s *SQLiteStore) authorizeTeamSettingsWrite(ctx context.Context, tx *sqlTx, data *domain.Bootstrap, teamID string, input domain.TeamSettingsMutationInput, actor domain.User, authorization *TeamSettingsPatchAuthorization) (issueQueryMembership, error) {
	if actor.ID == "" || data.Workspace.ID != authorization.WorkspaceID {
		return issueQueryMembership{}, ErrAuthForbidden
	}
	teamID = teamReference(data.Teams, teamID, func(domain.Team) bool { return true })
	if teamID == "" {
		return issueQueryMembership{}, ErrAuthForbidden
	}
	teamIDs := teamChain(data.TeamSettings, teamID)
	if input.ParentTeamID != nil {
		// The callback decides with these grants who may move a team there.
		for _, id := range teamChain(data.TeamSettings, *input.ParentTeamID) {
			if !slices.Contains(teamIDs, id) {
				teamIDs = append(teamIDs, id)
			}
		}
	}
	membership, err := s.readTeamSettingsMemberships(ctx, tx, data.Workspace.ID, actor.ID, teamIDs)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return membership, PreWriteDatabaseError(err)
	}
	policy := domain.Bootstrap{
		Workspace: data.Workspace, Teams: data.Teams, TeamSettings: data.TeamSettings,
		Viewer: actor, ViewerRole: membership.Role, TeamMembers: membership.Teams,
	}
	access := teamSettingsAccess(policy, teamID, authorization.Key)
	if !access.Visible || !access.AllowsPatch(authorization.OwnersOnly) {
		return membership, ErrAuthForbidden
	}
	return membership, nil
}

func (s *SQLiteStore) teamSettingsPatchMembers(ctx context.Context, reader metadataReader, data *domain.Bootstrap, teamID string, patch teamSettingsPatchScope, input domain.TeamSettingsMutationInput, actorGrants []domain.TeamMember) ([]domain.TeamMember, error) {
	if patch.development() && input.ParentTeamID != nil {
		if len(data.TeamMembers) > 0 {
			return slices.Clone(data.TeamMembers), nil
		}
		return s.ListTeamMembers(ctx, data.Workspace.ID)
	}
	members := actorGrants
	if !privateTeamSettingsPatch(input) || strings.EqualFold(strings.TrimSpace(data.TeamSettings[teamID].Access), "private") {
		return members, nil
	}
	if patch.development() && len(data.TeamMembers) > 0 {
		for _, member := range data.TeamMembers {
			if member.TeamID == teamID {
				members = append(members, member)
			}
		}
		return members, nil
	}
	rows, err := reader.QueryContext(ctx, `SELECT user_id FROM team_memberships WHERE workspace_id=? AND team_id=?`, data.Workspace.ID, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		member := domain.TeamMember{TeamID: teamID}
		if err := rows.Scan(&member.UserID); err != nil {
			return nil, err
		}
		members = append(members, member)
	}
	return members, rows.Err()
}

// The dirty records already identify a no-op. Add the team timestamp only
// after finding a change, without serializing the workspace to compare it.
func stampTeamSettingsPatch(next *domain.Bootstrap, snap *teamMutationSnapshot, changes []metadataRecordChange) ([]metadataRecordChange, error) {
	if snap.teamIndex < 0 {
		return changes, nil
	}
	team := &next.Teams[snap.teamIndex]
	now := time.Now().UTC()
	team.UpdatedAt = &now
	raw, err := json.Marshal(team)
	if err != nil {
		return nil, err
	}
	for i, change := range changes {
		if change.field == "teams" && change.key == team.ID {
			changes[i].raw = raw
			return changes, nil
		}
	}
	base, err := json.Marshal(snap.oldTeam)
	if err != nil {
		return nil, err
	}
	return append(changes, metadataRecordChange{field: "teams", key: team.ID, base: base, raw: raw}), nil
}

func (a *TeamSettingsPatchAuthorization) ProjectSettings(policy domain.Bootstrap, id string) domain.TeamSettings {
	row := domain.EffectiveEstimates(policy.TeamSettings, id)
	if a != nil && (&resourceAccessPolicy{key: a.Key}).selected() && !slices.Contains(a.Key.TeamIDs, row.ParentTeamID) {
		row.ParentTeamID = ""
	}
	return row
}
