package store

import (
	"context"
	"slices"

	"flow/api/internal/domain"
)

func (r *PointAuthorization) DocumentAuthorization(ctx context.Context, ref string) (domain.Bootstrap, error) {
	read := &DocumentRead{owner: r.owner, Data: domain.Bootstrap{Workspace: r.Workspace}}
	request := DocumentReadRequest{Ref: ref, AuthorizationOnly: true, SkipProjects: true}
	choice, err := read.documentChoice(ctx, request)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if choice.id != "" {
		document, err := read.loadDocumentRecord(ctx, choice.ordinal, choice.node, request)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		read.Data.Documents = []domain.Document{document}
	}
	if err := read.projectDocumentAuthorizationFor(ctx, request, r.source, r.Viewer, r.Role, r.members); err != nil {
		return domain.Bootstrap{}, err
	}
	return read.Data, r.Validate(ctx)
}

func (r *DocumentRead) readDocumentAuthorization(ctx context.Context, request DocumentReadRequest, policy domain.Bootstrap, userID string) error {
	choice, err := r.documentChoice(ctx, request)
	if err != nil {
		return err
	}
	r.Data.Workspace = policy.Workspace
	if choice.id != "" {
		document, err := r.loadDocumentRecord(ctx, choice.ordinal, choice.node, request)
		if err != nil {
			return err
		}
		r.Data.Documents = []domain.Document{document}
		if !request.SkipProjects {
			// A reference may match the slug of a project already linked to
			// this document. Keep the same selection and ranking as the edit.
			ids := append(slices.Clone(document.ProjectIDs), request.ProjectIDs...)
			if err := r.visitDocumentProjects(ctx, ids, []string{document.ID}, func(_ int, node metadataLogicalNode, _ string) error {
				value, err := r.owner.projectNode(ctx, node, "ID", "SlugID", "PreviousSlugIDs", "TeamIDs")
				if err == nil {
					r.Data.Projects = append(r.Data.Projects, value.Interface().(domain.Project))
				}
				return err
			}); err != nil {
				return err
			}
		}
	} else if request.Trash {
		if err := r.documentTrash(ctx, request); err != nil {
			return err
		}
	}
	return r.projectDocumentAuthorization(ctx, request, policy, userID)
}

func (r *DocumentRead) projectDocumentAuthorization(ctx context.Context, request DocumentReadRequest, policy domain.Bootstrap, userID string) error {
	data := &r.Data
	if userID == "" {
		data.Viewer, data.ViewerRole = policy.Viewer, "admin"
		stripTrashLinks(data)
		return ctx.Err()
	}
	user, role, memberships, err := r.owner.authorizationPrincipal(ctx, policy.Workspace.ID, userID)
	if err != nil {
		return err
	}
	return r.projectDocumentAuthorizationFor(ctx, request, policy, user, role, memberships)
}

func (r *DocumentRead) projectDocumentAuthorizationFor(ctx context.Context, request DocumentReadRequest, policy domain.Bootstrap, user domain.User, role string, memberships []domain.TeamMember) error {
	data, userID := &r.Data, user.ID
	teamIDs := slices.Clone(request.TeamIDs)
	for _, document := range data.Documents {
		teamIDs = append(teamIDs, document.TeamIDs...)
		teamIDs = append(teamIDs, document.InheritedTeamIDs...)
		for _, permission := range document.Permissions {
			if permission.SubjectType == "team" {
				teamIDs = append(teamIDs, permission.SubjectID)
			}
		}
	}
	for _, project := range data.Projects {
		teamIDs = append(teamIDs, project.TeamIDs...)
	}
	for _, entry := range data.Trash {
		teamIDs = append(teamIDs, entry.TeamIDs...)
	}
	if err := r.owner.reserve(ctx, uint64(len(teamIDs)+len(memberships))*4096+64<<10); err != nil {
		return err
	}
	data.Teams, data.TeamSettings = authorizationTeamPolicy(policy, teamIDs)
	data.Viewer, data.ViewerRole, data.TeamMembers = user, role, memberships
	allowed := visibleTeamSet(data, userID, role)
	scope := viewerTeamScope(*data, allowed, userID, role)
	// The workspace projection computes inherited document visibility after
	// filtering team rows, but before filtering the saved team settings.
	data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !allowed[team.ID] })
	links := NewDocumentLinkScope(data.Teams, data.TeamSettings)
	data.Documents = slices.DeleteFunc(data.Documents, func(doc domain.Document) bool { return !bootstrapDocumentVisible(data, doc, scope, links) })
	data.Projects = slices.DeleteFunc(data.Projects, func(project domain.Project) bool {
		return len(project.TeamIDs) > 0 && !slices.ContainsFunc(project.TeamIDs, func(id string) bool { return scope.Content[id] })
	})
	for i := range data.Projects {
		data.Projects[i].TeamIDs = slices.DeleteFunc(data.Projects[i].TeamIDs, func(id string) bool { return !scope.Content[id] })
	}
	data.Trash = slices.DeleteFunc(data.Trash, func(entry domain.TrashEntry) bool {
		if entry.DeletedBy.ID == userID {
			return false
		}
		return !isWorkspaceAdminRole(role) || slices.ContainsFunc(entry.TeamIDs, func(id string) bool { return scope.AdminClosed[id] }) &&
			!slices.ContainsFunc(entry.TeamIDs, func(id string) bool { return scope.Content[id] })
	})
	stripTrashLinks(data)
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !allowed[member.TeamID] })
	for id := range data.TeamSettings {
		if !allowed[id] {
			delete(data.TeamSettings, id)
		}
	}
	return ctx.Err()
}
