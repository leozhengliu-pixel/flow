package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// IssueFilterLabels reads label-only filters. Joint lookups use the project reader.
func (s *SQLiteStore) IssueFilterLabels(ctx context.Context, workspace string, filter *IssueProjectFilter) error {
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return err
	}
	read := &ResourceRead{store: s, source: source}
	defer read.Close()
	return filter.readLabels(ctx, read)
}

func (filter *IssueProjectFilter) readLabels(ctx context.Context, read *ResourceRead) error {
	return read.visitNative(ctx, "labels", func(_ int, node metadataLogicalNode) error {
		return read.withHeader(ctx, node, []string{"ID", "Name", "Scope"}, func(value reflect.Value) error {
			item := value.Interface().(domain.IssueLabel)
			if strings.EqualFold(strings.TrimSpace(item.ID), filter.Label) || strings.EqualFold(strings.TrimSpace(item.Name), filter.Label) {
				filter.Data.Labels = append(filter.Data.Labels, item)
			}
			return nil
		})
	})
}

// IssueAccessMetadata copies only the policy and team graph needed by bounded
// issue queries. Document bodies, projects and the people directory stay out of
// request memory. A transaction snapshot, when present, remains authoritative.
func (s *SQLiteStore) IssueAccessMetadata(ctx context.Context, workspace string) (domain.Bootstrap, bool) {
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && (workspace == "" || workspace == snapshot.workspace) {
		if binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding); pinned && !binding.matches(s, snapshot) {
			return domain.Bootstrap{}, false
		}
		return issueAccessMetadata(snapshot.metadata), true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, ok, err := s.storedWorkspaceForReadLocked(ctx, workspace)
	if err != nil || !ok {
		return domain.Bootstrap{}, false
	}
	return issueAccessMetadata(data), true
}

func issueAccessMetadata(data domain.Bootstrap) domain.Bootstrap {
	result := cloneBootstrap(domain.Bootstrap{Workspace: data.Workspace, WorkspaceSettings: data.WorkspaceSettings})
	result.Teams = slices.Clone(data.Teams)
	result.TeamSettings = make(map[string]domain.TeamSettings, len(data.TeamSettings))
	for id, settings := range data.TeamSettings {
		// The cycle tool computes capacity from this projection.
		if settings.EstimateCountUnestimated != nil {
			settings.EstimateCountUnestimated = new(*settings.EstimateCountUnestimated)
		}
		result.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: settings.ParentTeamID, Access: settings.Access, MembershipRestriction: settings.MembershipRestriction, SettingsPermission: settings.SettingsPermission, LabelPermission: settings.LabelPermission, MemberPermission: settings.MemberPermission, LoopPermission: settings.LoopPermission,
			EstimateType: settings.EstimateType, EstimateExtended: settings.EstimateExtended, EstimateAllowZero: settings.EstimateAllowZero,
			EstimateCountUnestimated: settings.EstimateCountUnestimated, InheritIssueEstimation: settings.InheritIssueEstimation,
			// Agents working an issue follow its team chain's guidance (Team settings › Agents).
			AgentGuidance: settings.AgentGuidance,
			// Team skills are part of an agent's issue context (internal and third-party agents alike).
			AgentSkills: slices.Clone(settings.AgentSkills)}
	}
	return result
}

// Parent checks need only the privacy flag, not a copy of each team.
func privateTeamFlags(teams []domain.Team) map[string]bool {
	private := make(map[string]bool, len(teams))
	for _, team := range teams {
		private[team.ID] = team.Private
	}
	return private
}

// visibleIssueTeams lists the teams whose content (issues, projects,
// documents, views) the user may read. It matches teamVisibleToUser without
// rescanning all teams and memberships for each node; parent ownership and the
// nearest private ancestor boundary are retained.
//
// Workspace admins are the one place the two differ: an admin
// sees every team and may manage its settings and members, but a private
// team's content stays with its members — admins included — until they join.
func visibleIssueTeams(data domain.Bootstrap, userID, role string) []string {
	return visibleContentTeams(data, userID, role, false)
}

// An administrator's document scope also needs the content decision
// for archived teams, before they are removed from the directory.
func visibleContentTeams(data domain.Bootstrap, userID, role string, includeArchived bool) []string {
	roles := make(map[string]string, len(data.TeamMembers))
	for _, member := range data.TeamMembers {
		if member.UserID == userID {
			roles[member.TeamID] = member.Role
		}
	}
	private := privateTeamFlags(data.Teams)
	visible := make([]string, 0, len(data.Teams))
	for _, team := range data.Teams {
		if !includeArchived && team.ArchivedAt != nil {
			continue
		}
		if role == "app" {
			if data.Viewer.ID == userID && data.Viewer.App && data.Viewer.Active && slices.Contains(data.Viewer.AppTeamIDs, team.ID) {
				visible = append(visible, team.ID)
			}
			continue
		}
		allowed := roles[team.ID] != ""
		settings := data.TeamSettings[team.ID]
		if !allowed && isWorkspaceAdminRole(role) {
			allowed = adminTeamContentVisible(private, data.TeamSettings, roles, team)
		} else if !allowed && role != "guest" {
			access := strings.ToLower(strings.TrimSpace(settings.Access))
			if access == "" && team.Private {
				access = "private"
			}
			if access != "private" && !strings.EqualFold(settings.MembershipRestriction, "members") && !strings.EqualFold(settings.MembershipRestriction, "owners") {
				allowed = access != "restricted"
				seen := map[string]bool{team.ID: true}
				for parent := settings.ParentTeamID; parent != "" && !seen[parent]; parent = data.TeamSettings[parent].ParentTeamID {
					seen[parent] = true
					p := data.TeamSettings[parent]
					if private[parent] || strings.EqualFold(p.Access, "private") || strings.EqualFold(p.Access, "restricted") && p.ParentTeamID == "" {
						allowed = roles[parent] != ""
						break
					}
				}
			}
		}
		if allowed {
			visible = append(visible, team.ID)
		}
	}
	return visible
}

// adminTeamContentVisible reports whether a workspace admin who is not a
// direct member of team may read its content. Public teams (including those
// that require an invite to join) stay readable; a private team, or a team
// inside a private ancestor the admin has not joined, does not.
func adminTeamContentVisible(private map[string]bool, settings map[string]domain.TeamSettings, roles map[string]string, team domain.Team) bool {
	if privateTeamBoundary(team, settings[team.ID]) {
		return false
	}
	seen := map[string]bool{team.ID: true}
	for parent := settings[team.ID].ParentTeamID; parent != "" && !seen[parent]; parent = settings[parent].ParentTeamID {
		seen[parent] = true
		if privateTeamBoundary(domain.Team{Private: private[parent]}, settings[parent]) {
			return roles[parent] != ""
		}
	}
	return true
}

// privateTeamBoundary reports whether a team closes its content (and its
// sub-teams' content) to non-members: a private team, or a top-level team
// restricted to its members.
func privateTeamBoundary(team domain.Team, settings domain.TeamSettings) bool {
	return team.Private || strings.EqualFold(settings.Access, "private") || strings.EqualFold(settings.Access, "restricted") && settings.ParentTeamID == ""
}

// OmitAdminPrivateTeamsFromDirectory hides private teams outside the viewer's
// membership. Point settings and membership operations keep their own policy.
func OmitAdminPrivateTeamsFromDirectory(data *domain.Bootstrap) {
	if !isWorkspaceAdminRole(data.ViewerRole) {
		return
	}
	private := privateTeamFlags(data.Teams)
	roles := make(map[string]string)
	for _, member := range data.TeamMembers {
		if member.UserID == data.Viewer.ID {
			roles[member.TeamID] = member.Role
		}
	}
	hidden := make(map[string]bool)
	for _, team := range data.Teams {
		if roles[team.ID] == "" && !adminTeamContentVisible(private, data.TeamSettings, roles, team) {
			hidden[team.ID] = true
		}
	}
	if len(hidden) == 0 {
		return
	}
	data.Teams = slices.DeleteFunc(slices.Clone(data.Teams), func(team domain.Team) bool { return hidden[team.ID] })
	data.TeamMembers = slices.DeleteFunc(slices.Clone(data.TeamMembers), func(member domain.TeamMember) bool { return hidden[member.TeamID] })
	data.States = slices.DeleteFunc(slices.Clone(data.States), func(state domain.WorkflowState) bool { return hidden[state.TeamID] })
	data.TeamSettings = maps.Clone(data.TeamSettings)
	for id := range hidden {
		delete(data.TeamSettings, id)
	}
	data.TeamParents = maps.Clone(data.TeamParents)
	maps.DeleteFunc(data.TeamParents, func(id, parent string) bool { return hidden[id] || hidden[parent] })
}

// TeamContentVisible reports whether the user may read a team's issues,
// projects, documents and views. data needs the team graph and the user's
// memberships. A workspace admin can see and manage a private team without
// being a member, but its content needs membership (see visibleIssueTeams).
func TeamContentVisible(data domain.Bootstrap, teamID, userID, role string) bool {
	return slices.Contains(visibleIssueTeams(data, userID, role), teamID)
}

// DocumentTeamOpen reports whether the user may file a document under a team.
// A retired team or an imported directory leaf is open to its members only.
func DocumentTeamOpen(data domain.Bootstrap, teamID, userID, role string) bool {
	return TeamContentVisible(data, teamID, userID, role) && teamVisibleToUser(data, teamID, userID, role)
}

// Only identifiers referenced by this page are returned; never copy project
// descriptions or label catalogs just to redact a shared issue's references.
func (s *SQLiteStore) IssueReferenceMetadata(ctx context.Context, query IssueRecordQuery, issues []domain.Issue) (domain.Bootstrap, error) {
	return s.issueReferenceMetadata(ctx, query, issues, nil)
}

// Release search needs to distinguish absent projects from hidden ones in
// the same read. Only the visible IDs belong in the returned metadata.
func (s *SQLiteStore) issueReferenceMetadata(ctx context.Context, query IssueRecordQuery, issues []domain.Issue, presentProjects map[string]bool) (domain.Bootstrap, error) {
	projectIDs, labelIDs, cycleIDs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, issue := range issues {
		if issue.Project != nil {
			projectIDs[issue.Project.ID] = true
		}
		if query.AllowedTeamIDs != nil && issue.CycleID != nil {
			cycleIDs[*issue.CycleID] = true
		}
		for _, label := range issue.Labels {
			labelIDs[label.ID] = true
		}
		for _, id := range issue.SuggestedProjectIDs {
			projectIDs[id] = true
		}
		for _, id := range issue.SuggestedLabelIDs {
			labelIDs[id] = true
		}
	}
	allowed := func(id string) bool {
		return (query.Access == nil || query.Access.Admin || slices.Contains(query.Access.VisibleTeamIDs, id)) && (query.AllowedTeamIDs == nil || slices.Contains(query.AllowedTeamIDs, id))
	}
	result := domain.Bootstrap{}
	seenTeams := map[string]bool{}
	for _, issue := range issues {
		for _, id := range issue.SuggestedTeamIDs {
			if !seenTeams[id] && allowed(id) {
				seenTeams[id] = true
				result.Teams = append(result.Teams, domain.Team{ID: id})
			}
		}
	}
	projectAllowed := func(teamIDs []string) bool {
		if len(teamIDs) == 0 {
			return query.AllowedTeamIDs == nil
		}
		return slices.ContainsFunc(teamIDs, allowed)
	}
	var reader metadataReader = s.db
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && (query.Workspace == "" || query.Workspace == snapshot.workspace) {
		reader = snapshot.reader
	}
	for _, field := range []string{"projects", "labels", "cycles"} {
		ids, property := projectIDs, "teamIds"
		if field == "labels" {
			ids, property = labelIDs, "scope"
		}
		if field == "cycles" {
			ids, property = cycleIDs, "teamId"
		}
		keys := make([]string, 0, len(ids))
		for id := range ids {
			keys = append(keys, id)
		}
		for start := 0; start < len(keys); start += 200 {
			blobKeys := field == "projects" && presentProjects != nil && s.dialect == "sqlite"
			where, args := bindBootstrapRecordKeys("record_key", keys[start:min(start+200, len(keys))], blobKeys)
			args = append([]any{query.Workspace, field}, args...)
			rows, err := reader.QueryContext(ctx, "SELECT record_key,"+s.jsonText("data", property)+" FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND "+where, args...)
			if err != nil {
				return result, err
			}
			for rows.Next() {
				var id string
				var value sql.NullString
				if err := rows.Scan(&id, &value); err != nil {
					rows.Close()
					return result, err
				}
				if field == "projects" {
					if presentProjects != nil {
						presentProjects[id] = true
					}
					var teams []string
					if value.Valid {
						if err := json.Unmarshal([]byte(value.String), &teams); err != nil {
							rows.Close()
							return result, err
						}
					}
					if projectAllowed(teams) {
						result.Projects = append(result.Projects, domain.Project{ID: id})
					}
				} else if field == "cycles" {
					if allowed(value.String) {
						result.Cycles = append(result.Cycles, domain.Cycle{ID: id})
					}
				} else {
					scope := strings.ToLower(strings.TrimSpace(value.String))
					if scope == "" || scope == "workspace" || allowed(value.String) {
						result.Labels = append(result.Labels, domain.IssueLabel{ID: id})
					}
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return result, err
			}
		}
	}
	return result, nil
}
