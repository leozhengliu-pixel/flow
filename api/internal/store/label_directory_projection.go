package store

import (
	"context"
	"errors"
	"slices"

	"flow/api/internal/domain"
)

// The label directory (GET /api/issue-labels with bounded metadata) projects
// only its own closure. projectBootstrapForUser decides a label's visibility,
// its group reference and its count from the viewer's role, the viewer's
// record and the team memberships (team visibility), then filterBootstrapTeams
// over the labels, label groups, projects and initiatives, then
// refreshResourceCounts. Its member directory, invitations, departed members,
// team default favorites and per-user collections never reach a label, so the
// label projection neither reads nor preflights them.

// projectLabelDirectoryMetadata is projectDocumentRecordMetadata with the
// label projection: the same access resolution before and after, the same
// refusal when the epoch or credential scope moved in between.
func (s *SQLiteStore) projectLabelDirectoryMetadata(ctx context.Context, workspace, userID string, key *domain.APIKey, data domain.Bootstrap) (domain.Bootstrap, error) {
	before, err := s.ResolveAccess(ctx, workspace, userID, key)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	projected, ok, err := s.projectLabelDirectoryForUser(ctx, data, userID)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if !ok {
		return domain.Bootstrap{}, ErrAuthForbidden
	}
	after, err := s.ResolveAccess(ctx, workspace, userID, key)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if before.AuthzEpoch != after.AuthzEpoch || before.CredentialScope != after.CredentialScope {
		return domain.Bootstrap{}, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return projected, nil
}

// projectLabelDirectoryForUser runs projectBootstrapForUser's steps that
// decide the labels, label groups, projects and initiatives, in its order and
// with its inputs. Keep it in step with projectBootstrapForUser; the label
// connection differential tests compare the two for every principal kind.
func (s *SQLiteStore) projectLabelDirectoryForUser(ctx context.Context, data domain.Bootstrap, userID string) (domain.Bootstrap, bool, error) {
	if s.BoundedMetadataEnabled() && !metadataOutputOwnerPresent(ctx) {
		ctx = WithMetadataOutputOwner(ctx, nil)
	}
	role, status, err := s.WorkspaceRole(ctx, data.Workspace.ID, userID)
	if err != nil {
		return domain.Bootstrap{}, false, err
	}
	if status != "active" {
		return domain.Bootstrap{}, false, ErrAuthForbidden
	}
	user, err := s.authUserByID(ctx, userID)
	if err != nil {
		return domain.Bootstrap{}, false, err
	}
	data.Viewer, data.ViewerRole = user, role
	data.TeamMembers, err = s.ListTeamMembers(ctx, data.Workspace.ID)
	if err != nil {
		return domain.Bootstrap{}, false, err
	}
	if s.BoundedMetadataEnabled() {
		if err := metadataOutputError(ctx); err != nil {
			return domain.Bootstrap{}, false, err
		}
	}
	allowed := map[string]bool{}
	for _, team := range data.Teams {
		if teamVisibleToUser(data, team.ID, userID, role) {
			allowed[team.ID] = true
		}
	}
	scope := viewerTeamScope(data, allowed, userID, role)
	filterBootstrapTeams(&data, scope, role == "guest")
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !allowed[member.TeamID] })
	refreshResourceCounts(&data)
	return data, true, nil
}

// labelDirectoryProjectionWork preflights the rows the label projection reads
// in its repeatable snapshot, as documentProjectionWork does for the full
// projection: the principal's access rows (ResolveAccess, before and after)
// and the workspace's team memberships.
func (r *DocumentRead) labelDirectoryProjectionWork(ctx context.Context, accessWorkspaceID, userID string) error {
	if err := r.documentProjectionRows(ctx,
		[]string{"u.id", "u.email", "u.name", "u.display_name", "u.avatar_url", "u.email_verified_at", "u.active", "u.deleted_at", "m.role", "m.status", "t.team_id", "t.role"},
		`FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id WHERE m.workspace_id=? AND m.user_id=?`,
		accessWorkspaceID, userID); err != nil {
		return err
	}
	return r.documentProjectionRows(ctx,
		[]string{"team_id", "user_id", "role", "joined_at", "origin"},
		`FROM team_memberships WHERE workspace_id=?`, r.Data.Workspace.ID)
}
