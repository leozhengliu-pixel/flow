package main

import (
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// issueEditRefusal refuses a write to a stored issue and tells the caller why.
type issueEditRefusal string

func (e issueEditRefusal) Error() string { return string(e) }

const issueParentForbidden issueEditRefusal = "Only people who can edit an issue can change its parent issue"

// issueEditors decides which stored issues the caller of a request may edit or
// read. A write that changes another issue than the one its route was
// authorized for asks it, with the issue that it has just read.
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

// allow reports whether the caller may edit the issue. The issues that the
// write has loaded give the grants of the issue's ancestors; issues
// and memberships outside the teams of a limited key give nothing.
func (e issueEditors) allow(s *server, issue domain.Issue, loaded []domain.Issue) bool {
	return e.all(issue, loaded, func(_ store.AccessContext, data domain.Bootstrap) bool {
		return issuePermissionRank(issueRole(s, data, issue)) >= issuePermissionRank("editor")
	})
}

// sees reports whether the caller may read the issue, by its team or a grant.
func (e issueEditors) sees(issue domain.Issue, loaded []domain.Issue) bool {
	return e.all(issue, loaded, func(view store.AccessContext, data domain.Bootstrap) bool {
		return view.TeamContentAllowed(issue.Team.ID) || issueGrantedRole(data, issue) != ""
	})
}

func (e issueEditors) all(issue domain.Issue, loaded []domain.Issue, may func(store.AccessContext, domain.Bootstrap) bool) bool {
	if e.disabled {
		return true
	}
	return len(e.views) != 0 && !slices.ContainsFunc(e.views, func(view store.AccessContext) bool {
		if !view.TeamInCredential(issue.Team.ID) {
			return true
		}
		data := view.IssueRolePolicy()
		data.TeamMembers = slices.DeleteFunc(slices.Clone(data.TeamMembers), func(member domain.TeamMember) bool { return !view.TeamInCredential(member.TeamID) })
		for _, item := range loaded {
			if view.TeamInCredential(item.Team.ID) {
				data.Issues = append(data.Issues, item)
			}
		}
		return !may(view, data)
	})
}
