package store

import (
	"slices"

	"flow/api/internal/domain"
)

// TeamDocumentRestrictionsAvailable indicates that all serving readers
// enforce saved restrictions. Creating them still requires the rollout flag.
const TeamDocumentRestrictionsAvailable = true

func (scope bootstrapTeamScope) trashClosed(entry domain.TrashEntry) bool {
	return slices.ContainsFunc(entry.TeamIDs, func(id string) bool {
		return scope.AdminClosed[id] || entry.ResourceType == "document" && scope.archivedDocumentTeams[id]
	}) && !slices.ContainsFunc(entry.TeamIDs, func(id string) bool { return scope.Content[id] })
}

// bootstrapDocumentVisible applies the workspace projection to a document in
// both bulk and point reads. Private links limit workspace access. User and
// team grants can share a document outside those links.
func bootstrapDocumentVisible(data *domain.Bootstrap, document domain.Document, scope bootstrapTeamScope, links *DocumentLinkScope) bool {
	if document.Restricted && document.Creator.ID != "" && document.Creator.ID == data.Viewer.ID {
		return true
	}
	allowed := scope.Content
	linkOpen := links.Open(document, func(teamID string) bool { return allowed[teamID] })
	if isWorkspaceAdminRole(data.ViewerRole) && !slices.ContainsFunc(document.TeamIDs, func(id string) bool {
		return scope.AdminClosed[id] || scope.archivedDocumentTeams[id] || data.ArchivedDocumentTeams[id]
	}) {
		// An archived team is absent from the link graph. Its saved privacy
		// decision applies only to that team, never to another closed link.
		if !linkOpen && (len(scope.archivedDocumentTeams) != 0 || len(data.ArchivedDocumentTeams) != 0) {
			linkOpen = !slices.ContainsFunc(links.ClosedTeams(document), func(id string) bool {
				if closed, archived := scope.archivedDocumentTeams[id]; archived {
					return closed
				}
				closed, archived := data.ArchivedDocumentTeams[id]
				return !archived || closed
			})
		}
		return linkOpen || documentGrantAllows(data, document, allowed, false)
	}
	if document.Restricted {
		return documentGrantAllows(data, document, allowed, linkOpen)
	}
	if len(document.TeamIDs) == 0 {
		if len(document.Permissions) == 0 {
			return linkOpen
		}
		return documentGrantAllows(data, document, allowed, linkOpen)
	}
	if slices.ContainsFunc(document.TeamIDs, func(teamID string) bool { return allowed[teamID] }) {
		return true
	}
	return documentGrantAllows(data, document, allowed, linkOpen)
}

// DocumentVisible reports whether data's viewer finds document in their
// projection of the workspace. data has the policy of DocumentSaveAccess.
func DocumentVisible(data domain.Bootstrap, document domain.Document) bool {
	ok, _ := DocumentReading(data, document)
	return ok
}

// DocumentReading reports whether data's viewer may read a document, decided
// on stored team rows as a point read of the document decides it, and names
// those of its teams whose content they read.
func DocumentReading(data domain.Bootstrap, document domain.Document) (bool, []string) {
	data = DocumentRolePolicy(data, document)
	data, scope, links := documentReadingScope(data)
	teams := make([]string, 0, len(scope.Content))
	for id := range scope.Content {
		teams = append(teams, id)
	}
	return bootstrapDocumentVisible(&data, document, scope, links), teams
}

func documentReadingScope(data domain.Bootstrap) (domain.Bootstrap, bootstrapTeamScope, *DocumentLinkScope) {
	userID, role := data.Viewer.ID, data.ViewerRole
	members := make([]domain.TeamMember, 0, len(data.ViewerTeamIDs))
	for _, member := range data.TeamMembers {
		if data.ViewerTeamIDs == nil && member.UserID == userID {
			members = append(members, member)
		}
	}
	// A write supplies current memberships, including an empty list after the last removal.
	// Repeated IDs have the same membership and role in both visibility indexes.
	for _, id := range data.ViewerTeamIDs {
		members = append(members, domain.TeamMember{TeamID: id, UserID: userID, Role: "member"})
	}
	data.TeamMembers = members
	allowed := visibleTeamSet(&data, userID, role)
	scope := viewerTeamScope(data, allowed, userID, role)
	return data, scope, scope.documentLinks(&data)
}

func (scope bootstrapTeamScope) documentLinks(data *domain.Bootstrap) *DocumentLinkScope {
	links := NewDocumentLinkScope(data.Teams, data.TeamSettings)
	links.visible = scope.Teams
	return links
}

// HideRestrictedDocumentLinks removes the denormalized resource entries of
// restricted documents the viewer or credential cannot read. Embedded legacy
// documents still resolve through their parent.
func HideRestrictedDocumentLinks(data *domain.Bootstrap, hidden map[string]bool) {
	if len(hidden) == 0 {
		return
	}
	data.Projects = slices.Clone(data.Projects)
	for i := range data.Projects {
		resources := sliceWithoutHiddenDocuments(data.Projects[i].Resources, func(item domain.ProjectResource) bool {
			return item.Type == "document" && hidden[item.ID]
		})
		data.Projects[i].Resources = resources
	}
	data.Initiatives = slices.Clone(data.Initiatives)
	for i := range data.Initiatives {
		data.Initiatives[i].Resources = sliceWithoutHiddenDocuments(data.Initiatives[i].Resources, func(item domain.InitiativeResource) bool {
			return item.Type == "document" && hidden[initiativeDocumentResourceID(item)]
		})
	}
}

func initiativeDocumentResourceID(item domain.InitiativeResource) string {
	if item.DocumentID != "" {
		return item.DocumentID
	}
	return item.ID
}

func sliceWithoutHiddenDocuments[T any](items []T, hidden func(T) bool) []T {
	if slices.ContainsFunc(items, hidden) {
		return slices.DeleteFunc(slices.Clone(items), hidden)
	}
	return items
}
