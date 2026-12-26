package main

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// issueEditRefusal refuses a write to a stored issue and tells the caller why.
type issueEditRefusal string

func (e issueEditRefusal) Error() string { return string(e) }

const issueParentForbidden issueEditRefusal = "Only people who can edit an issue can change its parent issue"

// issueEditors decides which stored issues the caller of a request may edit. A
// write that changes another issue than the one its route was authorized for
// asks it, with the issue that it has just read.
type issueEditors struct {
	disabled bool
	// The caller's access and, when an application acts for a person, the
	// person's: both must be allowed to edit.
	views []store.AccessContext
}

func (s *server) issueEditors(r *http.Request) (issueEditors, error) {
	if s.authDisabled {
		return issueEditors{disabled: true}, nil
	}
	principals := []string{authUser(r).ID}
	if auth, ok := r.Context().Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization); ok && auth.actor.AuthorizationUserID != "" {
		principals = append(principals, auth.actor.AuthorizationUserID)
	}
	ctx, release := beginIndependentMetadataOutputReads(r.Context())
	defer release()
	var editors issueEditors
	for _, principal := range principals {
		view, err := s.store.ResolveAccess(ctx, workspaceKey(r), principal, documentRecordCredential(r))
		if err != nil {
			return issueEditors{}, err
		}
		editors.views = append(editors.views, view)
	}
	return editors, nil
}

// allow checks the requested role on the issue. The issues that the
// write has loaded give the grants of the issue's ancestors; issues
// and memberships outside the teams of a limited key give nothing.
func (e issueEditors) allow(s *server, issue domain.Issue, loaded []domain.Issue, role string) bool {
	if e.disabled {
		return true
	}
	return len(e.views) != 0 && !slices.ContainsFunc(e.views, func(view store.AccessContext) bool {
		if !view.TeamInCredential(issue.Team.ID) {
			return true
		}
		data := view.IssueRolePolicy()
		data.Viewer.AppTeamIDs = slices.DeleteFunc(slices.Clone(data.Viewer.AppTeamIDs), func(id string) bool { return !view.TeamInCredential(id) })
		data.TeamMembers = slices.DeleteFunc(slices.Clone(data.TeamMembers), func(member domain.TeamMember) bool { return !view.TeamInCredential(member.TeamID) })
		data.Issues = loaded
		outside := func(item domain.Issue) bool { return !view.TeamInCredential(item.Team.ID) }
		if slices.ContainsFunc(loaded, outside) {
			data.Issues = slices.DeleteFunc(slices.Clone(loaded), outside)
		}
		if role == "viewer" {
			return !view.TeamContentAllowed(issue.Team.ID) && issueGrantedRole(data, issue) == ""
		}
		return issuePermissionRank(issueRole(s, data, issue)) < issuePermissionRank("editor")
	})
}

func (e issueEditors) familyEdit(s *server) func(domain.Bootstrap, domain.Issue) bool {
	return func(data domain.Bootstrap, issue domain.Issue) bool {
		return e.allow(s, issue, data.Issues, "viewer") && e.allow(s, issue, data.Issues, "editor")
	}
}

func (e issueEditors) bind(r *http.Request) (context.Context, error) {
	ctx := r.Context()
	if len(e.views) == 0 {
		return ctx, nil
	}
	view := e.views[0]
	for _, other := range e.views[1:] {
		if view.WorkspaceID != other.WorkspaceID || view.AuthzEpoch != other.AuthzEpoch {
			return ctx, store.ErrResourceAccessChanged
		}
	}
	credential, _ := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential)
	return store.WithIssueFamilyAccess(ctx, view, credential.sessionToken, documentRecordCredential(r)), nil
}

func (s *server) writeIssueFamily(r *http.Request, write func(context.Context, issueEditors) error) error {
	for attempt := 1; ; attempt++ {
		editors, err := s.issueEditors(r)
		if err != nil {
			return err
		}
		ctx, err := editors.bind(r)
		if err == nil {
			err = write(ctx, editors)
		}
		if attempt == 3 || !errors.Is(err, store.ErrResourceAccessChanged) || errors.Is(err, store.ErrAuthForbidden) {
			return err
		}
	}
}
