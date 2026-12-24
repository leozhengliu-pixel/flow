package store

import (
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// DocumentRole is the viewer's role on a document. The rows can be stored ones
// that no projection has passed: whoever could not read the document has no
// role, and an archived team gives none. A workspace admin has their role on
// the documents that reading opens to admins; elsewhere a grant counts at its
// own role, as a member's does.
func DocumentRole(data domain.Bootstrap, document domain.Document, key *domain.APIKey) string {
	if (&resourceAccessPolicy{key: key}).selected() {
		allowed := func(id string) bool { return slices.Contains(key.TeamIDs, id) }
		teams := slices.DeleteFunc(slices.Clone(data.Teams), func(t domain.Team) bool { return !allowed(t.ID) })
		if !documentWithinKeyTeams(document, key, NewDocumentLinkScope(teams, data.TeamSettings)) {
			return "none"
		}
		// Check the complete team and parent links. Only the grants are
		// narrowed here, before computing either reading or the best grant.
		document.Permissions = slices.DeleteFunc(slices.Clone(document.Permissions), func(p domain.DocumentPermission) bool {
			return p.SubjectType == "team" && !allowed(p.SubjectID)
		})
	}
	if data.ViewerTeamIDs != nil {
		data.TeamMembers = nil
	}
	data = withoutArchivedMemberships(data)
	readable, teams := DocumentReading(data, document)
	if !readable {
		return "none"
	}
	if document.Creator.ID != "" && document.Creator.ID == data.Viewer.ID {
		return "owner"
	}
	if isWorkspaceAdminRole(data.ViewerRole) {
		ungranted := document
		ungranted.Permissions = nil
		if readable, _ = DocumentReading(data, ungranted); readable {
			return "owner"
		}
		if document.Restricted {
			// A team's grant on a restricted document reaches its members only.
			document.Permissions = slices.DeleteFunc(slices.Clone(document.Permissions), func(permission domain.DocumentPermission) bool {
				return permission.SubjectType == "team" && !documentViewerOnTeam(data, permission.SubjectID)
			})
		}
		data.ViewerRole, data.ViewerTeamIDs = "member", append(slices.Clip(data.ViewerTeamIDs), teams...)
	}
	// Reading leaves an archived team out of the rows: its link stays closed.
	if archived := func(team domain.Team) bool { return team.ArchivedAt != nil }; slices.ContainsFunc(data.Teams, archived) {
		data.Teams = slices.DeleteFunc(slices.Clone(data.Teams), archived)
	}
	return DocumentGrantedRole(data, document)
}

func withoutArchivedMemberships(data domain.Bootstrap) domain.Bootstrap {
	if archived := ArchivedTeamIDs(data); len(archived) > 0 {
		gone := func(id string) bool { return slices.Contains(archived, id) }
		data.ViewerTeamIDs = slices.DeleteFunc(slices.Clone(data.ViewerTeamIDs), gone)
		data.Viewer.AppTeamIDs = slices.DeleteFunc(slices.Clone(data.Viewer.AppTeamIDs), gone)
		left := func(member domain.TeamMember) bool { return member.UserID == data.Viewer.ID && gone(member.TeamID) }
		if slices.ContainsFunc(data.TeamMembers, left) {
			data.TeamMembers = slices.DeleteFunc(slices.Clone(data.TeamMembers), left)
		}
	}
	return data
}

func documentViewerOnTeam(data domain.Bootstrap, teamID string) bool {
	return slices.Contains(data.ViewerTeamIDs, teamID) || slices.ContainsFunc(data.TeamMembers, func(m domain.TeamMember) bool {
		return m.UserID == data.Viewer.ID && m.TeamID == teamID
	})
}

// DocumentGrantedRole is the role that the document's grants and teams give.
func DocumentGrantedRole(data domain.Bootstrap, document domain.Document) string {
	best := "none"
	// A document attached to an issue or project of a private team is scoped
	// to that team: the workspace grant (and legacy workspace visibility)
	// reaches only people who can read the team. User and team grants, and
	// the document's own teams, still share it outside.
	linkOpen := documentLinkScopeOpen(data, document)
	// A non-empty permissions list is an explicit ACL, including the
	// canonical owner entry added by the permissions endpoint. Documents with
	// no permissions retain their legacy workspace-visible behavior.
	hasExplicit := len(document.Permissions) > 0
	for _, permission := range document.Permissions {
		matched := permission.SubjectType == "user" && permission.SubjectID == data.Viewer.ID
		if !matched && permission.SubjectType == "workspace" && linkOpen {
			matched = permission.SubjectID == "" || permission.SubjectID == data.Workspace.ID || permission.SubjectID == data.Workspace.URLKey
		}
		if !matched && permission.SubjectType == "team" {
			matched = documentViewerOnTeam(data, permission.SubjectID)
			matched = matched || data.Viewer.App && slices.Contains(data.Viewer.AppTeamIDs, permission.SubjectID)
		}
		if matched && DocumentRoleRank(permission.Role) > DocumentRoleRank(best) {
			best = permission.Role
		}
	}
	if best != "none" {
		return best
	}
	if document.Restricted {
		return "none"
	}
	if hasExplicit {
		// A team document is listed for its teams' members (the bootstrap
		// projection shows it), so they can always read it; editing and
		// commenting follow the document's grants.
		if slices.ContainsFunc(document.TeamIDs, func(teamID string) bool { return documentViewerOnTeam(data, teamID) }) {
			return "viewer"
		}
		return "none"
	}
	if data.Viewer.App && slices.ContainsFunc(document.TeamIDs, func(id string) bool { return slices.Contains(data.Viewer.AppTeamIDs, id) }) {
		return "viewer"
	}
	if len(document.TeamIDs) == 0 && linkOpen {
		return "viewer"
	}
	if slices.ContainsFunc(document.TeamIDs, func(teamID string) bool { return documentViewerOnTeam(data, teamID) }) {
		return "viewer"
	}
	return "none"
}

// documentLinkScopeOpen reports whether the viewer passes the scope the
// document inherits from the private teams of its issue and projects (see
// DocumentLinkScope): a member of one of those teams (or of a private
// team above it), or an application installed in one, passes.
func documentLinkScopeOpen(data domain.Bootstrap, document domain.Document) bool {
	if len(document.InheritedTeamIDs) == 0 {
		return true
	}
	return NewDocumentLinkScope(data.Teams, data.TeamSettings).Open(document, func(teamID string) bool {
		if data.Viewer.App {
			return data.Viewer.Active && slices.Contains(data.Viewer.AppTeamIDs, teamID)
		}
		if documentViewerOnTeam(data, teamID) {
			return true
		}
		// Members of a private parent team read its sub-teams.
		view := data
		for _, id := range data.ViewerTeamIDs {
			view.TeamMembers = append(slices.Clip(view.TeamMembers), domain.TeamMember{TeamID: id, UserID: data.Viewer.ID, Role: "member"})
		}
		return TeamContentVisible(view, teamID, data.Viewer.ID, data.ViewerRole)
	})
}

func DocumentRoleRank(role string) int {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner":
		return 4
	case "editor":
		return 3
	case "commenter":
		return 2
	case "viewer":
		return 1
	default:
		return 0
	}
}
