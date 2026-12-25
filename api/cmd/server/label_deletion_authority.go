package main

import (
	"context"
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The request cache binds the admitted workspace identity only. Recompute
// permissions from the policy supplied by the writer after queue admission.
func (s *server) labelDeletionContext(r *http.Request, teamID string) context.Context {
	ctx := r.Context()
	if !s.store.BoundedMetadataEnabled() || s.authDisabled {
		return ctx
	}
	access, _ := ctx.Value(issueRequestAccessKey{}).(issueRequestAccess)
	credential, authenticated := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential)
	internal, delegated := ctx.Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization)
	if !authenticated && !delegated && access.userID == "" {
		// Direct internal calls have no workspace middleware.
		return ctx
	}
	userID := authUser(r).ID
	key := documentRecordCredential(r)
	authorization := store.LabelDeletionAuthorization{
		WorkspaceID:   access.metadata.Workspace.ID,
		PrincipalID:   userID,
		RequesterID:   internal.actor.AuthorizationUserID,
		SessionToken:  credential.sessionToken,
		SessionUserID: credential.userID,
		Key:           credential.apiKey,
		TeamID:        teamID,
	}
	authorization.Check = func(snapshot context.Context, data domain.Bootstrap, grant store.IssueRecordAccess) error {
		if access.workspace != workspaceKey(r) || access.userID != userID || access.err != nil {
			return store.ErrAuthForbidden
		}
		if data.Viewer.ID == userID && authenticated {
			if credential.userID != userID && credential.userID != internal.actor.AuthorizationUserID {
				return store.ErrAuthForbidden
			}
			if credential.apiKey != nil {
				current, err := s.recheckAdmittedAPIKey(snapshot, workspaceKey(r), credential)
				if err != nil {
					return err
				}
				old, live := credential.apiKey, current.Key
				if (old.Scopes == nil) != (live.Scopes == nil) || !slices.Equal(old.Scopes, live.Scopes) ||
					apiKeyTeamRestrictionSelected(*old) != apiKeyTeamRestrictionSelected(live) || !slices.Equal(old.TeamIDs, live.TeamIDs) ||
					old.OAuthClientID != live.OAuthClientID || old.GrantType != live.GrantType || old.AuthorizationID != live.AuthorizationID ||
					(old.ExpiresAt == nil) != (live.ExpiresAt == nil) || old.ExpiresAt != nil && !old.ExpiresAt.Equal(*live.ExpiresAt) ||
					!apiKeyAllowsRequest(r, live) {
					return store.ErrAuthForbidden
				}
			} else if credential.sessionToken == "" {
				return store.ErrAuthForbidden
			}
		}
		if credential.sessionToken != "" && data.Viewer.ID == credential.userID {
			if failure := s.workspaceAuthenticationFailure(snapshot, workspaceKey(r), data, data.ViewerRole, s.credentialPrincipalFor(snapshot, r, credential.sessionToken), false); failure != nil {
				if failure.cause != nil {
					return failure.cause
				}
				return store.ErrAuthForbidden
			}
		}
		if teamID == "" {
			if !workspacePermissionAllows(data.WorkspaceSettings, "label", data.ViewerRole) {
				return store.ErrAuthForbidden
			}
			return nil
		}
		if !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) {
			return store.ErrAuthForbidden
		}
		if key != nil && apiKeyTeamRestrictionSelected(*key) && !slices.Contains(key.TeamIDs, teamID) {
			return store.ErrAuthForbidden
		}
		if workspaceAdminRole(data.ViewerRole) {
			return nil
		}
		roles := make(map[string]string, len(data.TeamMembers))
		for _, member := range data.TeamMembers {
			roles[member.TeamID] = member.Role
		}
		settings := data.TeamSettings[teamID]
		if !slices.Contains(grant.VisibleTeamIDs, teamID) ||
			!teamOperationAllowed(settings, settings.LabelPermission, effectiveTeamRole(&data, teamID, roles), data.ViewerRole) {
			return store.ErrAuthForbidden
		}
		return nil
	}
	return store.WithLabelDeletionAuthorization(ctx, authorization)
}
