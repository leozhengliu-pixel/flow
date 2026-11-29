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

type teamSettingsPatchScope struct{ development bool }

// WithTeamSettingsPatch marks the HTTP callback's scoped metadata and issue
// inputs. Other callers of team.settings_updated keep the legacy contract.
func WithTeamSettingsPatch(ctx context.Context, development bool, resolve func(*domain.Bootstrap) []string) context.Context {
	return context.WithValue(WithTeamIssueCascade(ctx, resolve), teamSettingsPatchKey{}, teamSettingsPatchScope{development})
}

func teamSettingsPatchFromContext(ctx context.Context, event string, payload any) (teamSettingsPatchScope, domain.TeamSettingsMutationInput, bool) {
	patch, scoped := ctx.Value(teamSettingsPatchKey{}).(teamSettingsPatchScope)
	input, typed := payload.(domain.TeamSettingsMutationInput)
	return patch, input, scoped && typed && event == "team.settings_updated"
}

type coldTeamSettingsPatchKey struct{}

type coldTeamSettingsPatch struct {
	workspace string
	fields    []string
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

func (s *SQLiteStore) teamSettingsPatchMembers(ctx context.Context, data *domain.Bootstrap, teamID string, patch teamSettingsPatchScope, input domain.TeamSettingsMutationInput) ([]domain.TeamMember, error) {
	if patch.development && input.ParentTeamID != nil {
		if len(data.TeamMembers) > 0 {
			return slices.Clone(data.TeamMembers), nil
		}
		return s.ListTeamMembers(ctx, data.Workspace.ID)
	}
	var members []domain.TeamMember
	if !patch.development && !isWorkspaceAdminRole(data.ViewerRole) && (input.ParentTeamID != nil || input.IssueViewInsights != nil) {
		actor, err := s.readIssueMemberships(ctx, data.Workspace.ID, data.Viewer.ID, data.ViewerRole)
		if err != nil {
			return nil, err
		}
		members = actor.Teams
	}
	if !privateTeamSettingsPatch(input) || strings.EqualFold(strings.TrimSpace(data.TeamSettings[teamID].Access), "private") {
		return members, nil
	}
	if patch.development && len(data.TeamMembers) > 0 {
		for _, member := range data.TeamMembers {
			if member.TeamID == teamID {
				members = append(members, member)
			}
		}
		return members, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT user_id FROM team_memberships WHERE workspace_id=? AND team_id=?`, data.Workspace.ID, teamID)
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
