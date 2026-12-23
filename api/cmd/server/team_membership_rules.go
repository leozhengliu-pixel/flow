package main

import (
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// teamMembershipRefusal answers an addition that the caller may not make to
// the team or to one of its parent teams.
type teamMembershipRefusal string

func (e teamMembershipRefusal) Error() string { return string(e) }

const (
	teamInvitationRequired = teamMembershipRefusal("This team requires an invitation")
	teamOutsideCredential  = teamMembershipRefusal("This resource is outside your teams")
)

// teamNeedsInvitation: a person cannot join the team on their own.
func teamNeedsInvitation(settings domain.TeamSettings, workspaceRole string) bool {
	return workspaceRole == "guest" || strings.EqualFold(settings.Access, "private") || strings.EqualFold(settings.Access, "restricted") ||
		strings.EqualFold(settings.MembershipRestriction, "members") || strings.EqualFold(settings.MembershipRestriction, "owners")
}

// checkTeamMembershipGains has the store ask about each team that an addition
// makes the user a new member of. Joining or being added to a team also gives
// the membership of its parent teams, so each of them has its say: whoever
// asks must be able to join it, or to add people to it. For an application
// that acts for a person, the person is asked; internalToolActor has limited
// the credential to the teams that the application can read now.
func checkTeamMembershipGains(r *http.Request, request *store.TeamMembershipChangeRequest) {
	request.ActorID = authUser(r).ID
	if auth, ok := r.Context().Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization); ok && auth.actor.AuthorizationUserID != "" {
		request.ActorID = auth.actor.AuthorizationUserID
	}
	request.Allow = teamMembershipGainRule(documentRecordCredential(r))
}

// teamMembershipGainRule is teamMembershipGainAllowed for a credential: a key
// limited to teams must include every team that gains a member.
func teamMembershipGainRule(key *domain.APIKey) func(store.TeamMembershipGain) error {
	return func(gain store.TeamMembershipGain) error {
		if key != nil && apiKeyTeamRestrictionSelected(*key) && !slices.Contains(key.TeamIDs, gain.TeamID) {
			return teamOutsideCredential
		}
		return teamMembershipGainAllowed(gain)
	}
}

// refusedTeamMembership tells such a refusal from other errors of a tool's
// call, which carry only the text of the answer.
func refusedTeamMembership(err error) bool {
	return err != nil && slices.Contains([]string{
		teamInvitationRequired.Error(), teamOutsideCredential.Error(),
		teamOperationDeniedMessage("owners", ""), teamOperationDeniedMessage("", ""), teamOperationDeniedMessage("", "guest"),
	}, err.Error())
}

func teamMembershipGainAllowed(gain store.TeamMembershipGain) error {
	if workspaceAdminRole(gain.WorkspaceRole) || teamOperationAllowed(gain.Settings, gain.Settings.MemberPermission, gain.TeamRole, gain.WorkspaceRole) {
		return nil
	}
	if gain.ActorID != gain.UserID {
		return teamMembershipRefusal(teamOperationDeniedMessage(gain.Settings.MemberPermission, gain.WorkspaceRole))
	}
	if teamNeedsInvitation(gain.Settings, gain.WorkspaceRole) {
		return teamInvitationRequired
	}
	return nil
}
