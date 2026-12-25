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
	// A point read only looks up IDs named by this document and its parents.
	e := DocumentRoleEvaluator{data: DocumentRolePolicy(data, document)}
	if (&resourceAccessPolicy{key: key}).selected() {
		e.appKey = key.Actor == "app"
		e.keyAllows = func(id string) bool { return slices.Contains(key.TeamIDs, id) }
	}
	return e.Role(document)
}

// DocumentRolePolicy narrows the teams to those a single document can reach and
// the memberships to its viewer's own in those teams. It serves one viewer:
// notifications select the teams once and evaluate each recipient on them.
func DocumentRolePolicy(data domain.Bootstrap, document domain.Document) domain.Bootstrap {
	wanted := SelectDocumentRoleTeams(&data, document)
	if data.ViewerTeamIDs != nil {
		// An empty live list still supersedes the snapshot.
		ids := []string{}
		for _, id := range data.ViewerTeamIDs {
			if wanted[id] {
				ids = append(ids, id)
			}
		}
		data.ViewerTeamIDs, data.TeamMembers = ids, nil
	} else {
		var members []domain.TeamMember
		for _, m := range data.TeamMembers {
			if m.UserID == data.Viewer.ID && wanted[m.TeamID] {
				members = append(members, m)
			}
		}
		data.TeamMembers = members
	}
	return data
}

// SelectDocumentRoleTeams narrows a copy of the policy and returns every ID
// visited, including parents and grant subjects without a team row.
func SelectDocumentRoleTeams(data *domain.Bootstrap, document domain.Document) map[string]bool {
	ids := documentPolicyTeamIDs(document)
	wanted := make(map[string]bool, len(ids))
	// An empty ID ends a parent chain but can still occur in a stored grant.
	if slices.Contains(ids, "") {
		wanted[""] = true
	}
	data.Teams, data.TeamSettings = selectAuthorizationTeams(*data, ids, wanted)
	data.TeamByID = nil
	return wanted
}

// DocumentPolicyRole evaluates one recipient on the document's selected teams.
func DocumentPolicyRole(policy *domain.Bootstrap, document domain.Document) string {
	e := DocumentRoleEvaluator{data: *policy}
	return e.Role(document)
}

// DocumentRoleEvaluator borrows one viewer's policy for a sequence of
// documents. Finish evaluating before reducing or redacting the source rows.
type DocumentRoleEvaluator struct {
	data            domain.Bootstrap
	scope           bootstrapTeamScope
	links, keyLinks *DocumentLinkScope
	keyAllows       func(string) bool
	appKey          bool
	grants          *DocumentGrantEvaluator
}

// Use this evaluator and its grant and link caches on one goroutine with unchanged input rows.
func NewDocumentRoleEvaluator(data domain.Bootstrap, key *domain.APIKey) *DocumentRoleEvaluator {
	if !(&resourceAccessPolicy{key: key}).selected() {
		return &DocumentRoleEvaluator{data: data}
	}
	allowed := make(map[string]bool, len(key.TeamIDs))
	for _, id := range key.TeamIDs {
		allowed[id] = true
	}
	return NewSelectedDocumentRoleEvaluator(data, key.Actor == "app", allowed)
}

// NewSelectedDocumentRoleEvaluator borrows the same allow-list as the rest of the projection.
func NewSelectedDocumentRoleEvaluator(data domain.Bootstrap, app bool, allowed map[string]bool) *DocumentRoleEvaluator {
	return &DocumentRoleEvaluator{data: data, keyAllows: func(id string) bool { return allowed[id] }, appKey: app}
}

// WithinKeyTeams is the credential check alone, before checking grants.
func (e *DocumentRoleEvaluator) WithinKeyTeams(document domain.Document) bool {
	if e.keyAllows == nil {
		return true
	}
	if e.appKey && len(document.TeamIDs) == 0 && len(document.InheritedTeamIDs) > 0 && e.keyLinks == nil {
		var teams []domain.Team
		for _, team := range e.data.Teams {
			if e.keyAllows(team.ID) {
				teams = append(teams, team)
			}
		}
		e.keyLinks = NewDocumentLinkScope(teams, e.data.TeamSettings)
	}
	return documentInSelectedTeams(document, e.appKey, e.keyLinks, e.keyAllows)
}

func (e *DocumentRoleEvaluator) Role(document domain.Document) string {
	role, _ := e.ProjectedRole(document)
	return role
}

// ProjectedRole reports the role and whether the key keeps this row.
// A retained row can still have no grant.
func (e *DocumentRoleEvaluator) ProjectedRole(document domain.Document) (string, bool) {
	return e.ProjectedRoleWithGrants(document, len(document.Permissions) > 0)
}

// ProjectedRoleWithGrants takes the stored grant status before any key
// filtering. Only documents stored without grants use legacy access.
func (e *DocumentRoleEvaluator) ProjectedRoleWithGrants(document domain.Document, hasExplicit bool) (string, bool) {
	if !e.WithinKeyTeams(document) {
		return "none", false
	}
	if e.links == nil {
		if e.data.ViewerTeamIDs != nil {
			e.data.TeamMembers = nil
		}
		// Archived membership can establish the admin's privacy boundary,
		// but never supplies a grant on the document.
		if isWorkspaceAdminRole(e.data.ViewerRole) {
			e.data, e.scope, e.links = documentReadingScope(e.data)
			e.data = withoutArchivedMemberships(e.data)
		} else {
			e.data, e.scope, e.links = documentReadingScope(withoutArchivedMemberships(e.data))
		}
	}
	if e.keyAllows != nil {
		// Keep full parent links, but only grants inside the key's teams.
		document.Permissions = sliceWithoutHiddenDocuments(document.Permissions, func(p domain.DocumentPermission) bool {
			return p.SubjectType == "team" && !e.keyAllows(p.SubjectID)
		})
	}
	return e.readableRole(document, hasExplicit), true
}

func (e *DocumentRoleEvaluator) readableRole(document domain.Document, hasExplicit bool) string {
	data := &e.data
	readable := bootstrapDocumentVisible(data, document, e.scope, e.links)
	if !readable {
		return "none"
	}
	if document.Creator.ID != "" && document.Creator.ID == data.Viewer.ID {
		return "owner"
	}
	if isWorkspaceAdminRole(data.ViewerRole) {
		ungranted := document
		ungranted.Permissions = nil
		if bootstrapDocumentVisible(data, ungranted, e.scope, e.links) {
			return "owner"
		}
		if document.Restricted {
			// A team's grant on a restricted document reaches its members only.
			document.Permissions = sliceWithoutHiddenDocuments(document.Permissions, func(permission domain.DocumentPermission) bool {
				return permission.SubjectType == "team" && !slices.ContainsFunc(data.TeamMembers, func(m domain.TeamMember) bool { return m.TeamID == permission.SubjectID })
			})
		}
	}
	if e.grants == nil {
		view := *data
		if isWorkspaceAdminRole(view.ViewerRole) {
			view.ViewerRole = "member"
			view.ViewerTeamIDs = slices.Clip(view.ViewerTeamIDs)
			for id := range e.scope.Content {
				view.ViewerTeamIDs = append(view.ViewerTeamIDs, id)
			}
		}
		// Inherited workspace grants use the same directory and content
		// decisions as the read, including the parents of linked teams.
		e.grants = newDocumentGrantEvaluator(&view)
		e.grants.links, e.grants.content = e.links, e.scope.Content
	}
	return e.grants.role(document, hasExplicit)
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

// DocumentGrantEvaluator checks grants on rows already projected for a viewer.
type DocumentGrantEvaluator struct {
	viewerID, viewerRole      string
	workspaceID, workspaceKey string
	app, active               bool
	appTeamIDs, viewerTeamIDs []string
	teamMembers               []domain.TeamMember
	links                     *DocumentLinkScope
	member, content           map[string]bool
}

func NewDocumentGrantEvaluator(data domain.Bootstrap) *DocumentGrantEvaluator {
	g := newDocumentGrantEvaluator(&data)
	g.links = NewDocumentLinkScope(data.Teams, data.TeamSettings)
	return g
}

func newDocumentGrantEvaluator(data *domain.Bootstrap) *DocumentGrantEvaluator {
	g := &DocumentGrantEvaluator{
		viewerID: data.Viewer.ID, viewerRole: data.ViewerRole, workspaceID: data.Workspace.ID, workspaceKey: data.Workspace.URLKey,
		app: data.Viewer.App, active: data.Viewer.Active, appTeamIDs: data.Viewer.AppTeamIDs,
		viewerTeamIDs: data.ViewerTeamIDs, teamMembers: data.TeamMembers,
		member: make(map[string]bool, max(len(data.ViewerTeamIDs), min(len(data.Teams), len(data.TeamMembers)))),
	}
	for _, id := range data.ViewerTeamIDs {
		if !g.member[id] {
			g.member[id] = true
		}
	}
	for _, m := range data.TeamMembers {
		if m.UserID == g.viewerID && !g.member[m.TeamID] {
			g.member[m.TeamID] = true
		}
	}
	return g
}

func DocumentGrantedRole(data domain.Bootstrap, document domain.Document) string {
	return NewDocumentGrantEvaluator(data).Role(document)
}

func (g *DocumentGrantEvaluator) Role(document domain.Document) string {
	return g.role(document, len(document.Permissions) > 0)
}

func (g *DocumentGrantEvaluator) role(document domain.Document, hasExplicit bool) string {
	best := "none"
	// A document attached to an issue or project of a private team is scoped
	// to that team: the workspace grant (and legacy workspace visibility)
	// reaches only people who can read the team. User and team grants, and
	// the document's own teams, still share it outside.
	linkOpen := g.links.grantOpen(document, g.linkReadable)
	for _, permission := range document.Permissions {
		matched := permission.SubjectType == "user" && permission.SubjectID == g.viewerID
		if !matched && permission.SubjectType == "workspace" && linkOpen {
			matched = permission.SubjectID == "" || permission.SubjectID == g.workspaceID || permission.SubjectID == g.workspaceKey
		}
		if !matched && permission.SubjectType == "team" {
			matched = g.member[permission.SubjectID]
			matched = matched || g.app && slices.Contains(g.appTeamIDs, permission.SubjectID)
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
		if slices.ContainsFunc(document.TeamIDs, func(teamID string) bool { return g.member[teamID] }) {
			return "viewer"
		}
		return "none"
	}
	if g.app && slices.ContainsFunc(document.TeamIDs, func(id string) bool { return slices.Contains(g.appTeamIDs, id) }) {
		return "viewer"
	}
	if len(document.TeamIDs) == 0 && linkOpen {
		return "viewer"
	}
	if slices.ContainsFunc(document.TeamIDs, func(teamID string) bool { return g.member[teamID] }) {
		return "viewer"
	}
	return "none"
}

func (g *DocumentGrantEvaluator) linkReadable(teamID string) bool {
	if g.app {
		return g.active && slices.Contains(g.appTeamIDs, teamID)
	}
	if g.member[teamID] {
		return true
	}
	// Members of a private parent team read its sub-teams.
	if g.content == nil {
		view := domain.Bootstrap{Teams: g.links.teams, TeamSettings: g.links.settings, TeamMembers: slices.Clip(g.teamMembers)}
		for _, id := range g.viewerTeamIDs {
			view.TeamMembers = append(view.TeamMembers, domain.TeamMember{TeamID: id, UserID: g.viewerID, Role: "member"})
		}
		g.content = make(map[string]bool)
		for _, id := range visibleIssueTeams(view, g.viewerID, g.viewerRole) {
			g.content[id] = true
		}
	}
	return g.content[teamID]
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
