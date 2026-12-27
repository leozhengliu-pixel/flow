package store

import (
	"context"
	"database/sql"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

type TeamSettingsReadRequest struct {
	WorkspaceID       string
	Viewer            domain.User
	Key               *domain.APIKey
	Ref               string
	AuthorizationOnly bool
}

type TeamSettingsRead struct {
	*ResourceRead
	Access TeamSettingsAccess
}

type TeamSettingsAccess struct {
	WorkspaceID        string
	WorkspaceRole      string
	SettingsPermission string
	TeamRole           string
	Visible            bool
}

// BeginTeamSettingsRead checks the team row and selects the settings chain.
// Only teams without settings need workflow states. Default templates are
// checked by ID so their visibility can be enforced without reading a catalog.
// Bounded reads obtain both from the retained logical source.
func (s *SQLiteStore) BeginTeamSettingsRead(ctx context.Context, workspace string, request TeamSettingsReadRequest) (_ *TeamSettingsRead, err error) {
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	read := &TeamSettingsRead{ResourceRead: &ResourceRead{store: s}}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err := read.reserve(ctx, 64<<10); err != nil {
		return nil, err
	}
	development := request.Viewer.ID == ""
	var membership issueQueryMembership
	if !development {
		teamAccessReadHook()
		membership, err = s.readTeamSettingsMemberships(ctx, s.db, request.WorkspaceID, request.Viewer.ID, nil)
		if err != nil {
			return nil, err
		}
	}
	legacyImage := !s.BoundedMetadataEnabled()
	var data domain.Bootstrap
	var found bool
	if issueRecordSQLSnapshot(ctx) && !request.AuthorizationOnly {
		binding, _, err := s.directorySnapshot(ctx, workspace, request.Viewer.ID)
		if err != nil {
			return nil, err
		}
		if binding.stamp.workspaceID != request.WorkspaceID {
			return nil, ErrPeerSnapshotRequired
		}
		fields := []string{"workspace", "teams", "teamSettings", "states", "issueTemplates", "projectTemplates"}
		if err := read.recoverSnapshotSource(ctx, binding.reader, workspace, binding.stamp, fields); err != nil {
			return nil, err
		}
		if err := portfolioReadFields(ctx, read.ResourceRead, read.source, &data, fields[:3]...); err != nil {
			return nil, err
		}
		found = true
	} else {
		s.mu.RLock()
		if workspace == "" {
			workspace = s.lastWorkspaceKey
		}
		data, found = s.workspaces[workspace]
		if found && data.Workspace.ID == request.WorkspaceID && !request.AuthorizationOnly && !legacyImage {
			read.source, err = s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
		}
		s.mu.RUnlock()
	}
	if err != nil {
		return nil, err
	}
	if !found || data.Workspace.ID != request.WorkspaceID {
		return nil, ErrAuthForbidden
	}
	// The installed team directory is copy-on-write. Borrow its policy and
	// own only the settings returned for this reference.
	policy := domain.Bootstrap{
		Workspace: data.Workspace, Teams: data.Teams, TeamSettings: data.TeamSettings,
		Viewer: request.Viewer, ViewerRole: membership.Role, TeamMembers: membership.Teams,
	}
	teamID := teamReference(policy.Teams, request.Ref, func(domain.Team) bool { return true })
	if request.AuthorizationOnly {
		read.Access = teamSettingsAccess(policy, teamID, request.Key)
		read.Allowed = read.Access.Visible
		return read, ctx.Err()
	}
	visible := func(id string) bool {
		return development || teamVisibleToUser(policy, id, request.Viewer.ID, membership.Role)
	}
	selected := (&resourceAccessPolicy{key: request.Key}).selected()
	inKey := func(id string) bool { return !selected || slices.Contains(request.Key.TeamIDs, id) }
	read.Allowed = development || teamID != "" && visible(teamID) && inKey(teamID)
	if !read.Allowed {
		return read, ctx.Err()
	}
	canSee := func(id string) bool { return visible(id) && inKey(id) }
	read.Data.TeamSettings = teamSettingsChain(data.TeamSettings, request.Ref, canSee, inKey)
	settings := read.Data.TeamSettings[request.Ref]
	if settings.TeamID == "" {
		var legacyStates []domain.WorkflowState
		if legacyImage {
			legacyStates = data.States
		}
		if err := read.teamSettingsDefaultStates(ctx, legacyStates, request.Ref, policy.Teams, visible, canSee, development); err != nil {
			return nil, err
		}
	}
	if !development {
		var legacyIssueTemplates []domain.IssueTemplate
		var legacyProjectTemplates []domain.ProjectTemplate
		if legacyImage {
			legacyIssueTemplates, legacyProjectTemplates = data.IssueTemplates, data.ProjectTemplates
		}
		if err := read.teamSettingsDefaultTemplates(ctx, legacyIssueTemplates, legacyProjectTemplates, settings, visible, canSee); err != nil {
			return nil, err
		}
	}
	return read, ctx.Err()
}

// Observe active workspace membership and the actor's team grants in one
// statement. A writer asks for only the grants on the target's parent chain
// and locks the rows that authorize the write until its transaction ends.
func (s *SQLiteStore) readTeamSettingsMemberships(ctx context.Context, reader metadataReader, workspaceID, userID string, teamIDs []string) (issueQueryMembership, error) {
	workspaceRole := `SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`
	teamGrants := `SELECT team_id,role FROM team_memberships WHERE workspace_id=? AND user_id=?`
	args := []any{workspaceID, userID, workspaceID, userID}
	if teamIDs != nil {
		clause, teamArgs := bindList("team_id", teamIDs)
		teamGrants += " AND " + clause
		args = append(args, teamArgs...)
	}
	if _, writing := reader.(*sqlTx); writing && s.dialect != "sqlite" {
		workspaceRole += " FOR UPDATE"
		teamGrants += " ORDER BY " + rowLockOrder(s.dialect, "team_id") + " FOR UPDATE"
	}
	result := issueQueryMembership{}
	rows, err := reader.QueryContext(ctx, `SELECT m.role,m.status,t.team_id,t.role FROM (`+workspaceRole+`) m LEFT JOIN (`+teamGrants+`) t ON TRUE`, args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	var status string
	for rows.Next() {
		var teamID, teamRole sql.NullString
		if err := rows.Scan(&result.Role, &status, &teamID, &teamRole); err != nil {
			return result, err
		}
		if teamID.Valid {
			result.Teams = append(result.Teams, domain.TeamMember{UserID: userID, TeamID: teamID.String, Role: teamRole.String})
		}
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	if status != "active" {
		return result, ErrAuthForbidden
	}
	return result, nil
}

func teamSettingsAccess(policy domain.Bootstrap, teamID string, key *domain.APIKey) TeamSettingsAccess {
	return TeamSettingsAccess{
		WorkspaceID: policy.Workspace.ID, WorkspaceRole: policy.ViewerRole,
		SettingsPermission: policy.TeamSettings[teamID].SettingsPermission,
		TeamRole:           teamSettingsActorRole(policy, teamID),
		Visible: teamID != "" && teamVisibleToUser(policy, teamID, policy.Viewer.ID, policy.ViewerRole) &&
			(!(&resourceAccessPolicy{key: key}).selected() || slices.Contains(key.TeamIDs, teamID)),
	}
}

func teamSettingsActorRole(policy domain.Bootstrap, teamID string) string {
	roles := make(map[string]string, len(policy.TeamMembers))
	for _, member := range policy.TeamMembers {
		roles[member.TeamID] = member.Role
	}
	seen := map[string]bool{}
	for id := teamID; id != "" && !seen[id]; id = policy.TeamSettings[id].ParentTeamID {
		seen[id] = true
		if roles[id] == "owner" {
			return "owner"
		}
	}
	return roles[teamID]
}

func teamSettingsChain(all map[string]domain.TeamSettings, id string, visible, inKey func(string) bool) map[string]domain.TeamSettings {
	settings := make(map[string]domain.TeamSettings)
	for id != "" && visible(id) {
		row, found := all[id]
		if _, seen := settings[id]; seen || !found {
			break
		}
		if row.ParentTeamID != "" && !inKey(row.ParentTeamID) {
			row.ParentTeamID = ""
		}
		settings[id] = cloneMutationTeamSettings(row)
		if !row.InheritIssueEstimation {
			break
		}
		id = row.ParentTeamID
	}
	return settings
}

func (r *ResourceRead) teamSettingsDefaultStates(ctx context.Context, legacy []domain.WorkflowState, teamID string, teams []domain.Team, visible, canSee func(string) bool, development bool) error {
	hasSpecific := make(map[string]bool)
	for current, seen := teamID, map[string]bool{}; !seen[current]; {
		seen[current] = true
		teamID = current
		settings := r.Data.TeamSettings[current]
		if !settings.InheritWorkflowStatuses || settings.ParentTeamID == "" {
			break
		}
		current = settings.ParentTeamID
	}
	keep := func(state domain.WorkflowState) bool {
		if state.TeamID == "" {
			return true
		}
		hasSpecific[state.TeamID] = true
		return state.TeamID == teamID && canSee(teamID)
	}
	if r.source == nil {
		for _, state := range legacy {
			if keep(state) {
				r.Data.States = append(r.Data.States, state)
			}
		}
	} else {
		err := r.visitNative(ctx, "states", func(_ int, node metadataLogicalNode) error {
			return r.withHeader(ctx, node, []string{"TeamID"}, func(header reflect.Value) error {
				if !keep(header.Interface().(domain.WorkflowState)) {
					return nil
				}
				value, err := r.projectNode(ctx, node, "TeamID", "ID", "Name", "Position", "Default")
				if err == nil {
					r.Data.States = append(r.Data.States, value.Interface().(domain.WorkflowState))
				}
				return err
			})
		})
		if err != nil {
			return err
		}
	}
	if !development && !slices.ContainsFunc(teams, func(team domain.Team) bool { return !hasSpecific[team.ID] && visible(team.ID) }) {
		r.Data.States = slices.DeleteFunc(r.Data.States, func(state domain.WorkflowState) bool { return state.TeamID == "" })
	}
	return ctx.Err()
}

func (r *ResourceRead) teamSettingsDefaultTemplates(ctx context.Context, legacyIssues []domain.IssueTemplate, legacyProjects []domain.ProjectTemplate, settings domain.TeamSettings, visible, canSee func(string) bool) error {
	if settings.DefaultIssueTemplateForMembersID != "" || settings.DefaultIssueTemplateForNonMembersID != "" {
		match := func(id string) bool {
			return id != "" && (id == settings.DefaultIssueTemplateForMembersID || id == settings.DefaultIssueTemplateForNonMembersID)
		}
		keep := func(item domain.IssueTemplate) bool {
			return match(item.ID) && IssueTemplateTeamsVisible(item, canSee)
		}
		rows, err := teamSettingsTemplateRows(ctx, r, "issueTemplates", legacyIssues, match, keep, "ID", "TeamID", "VisibilityTeamID", "SubIssues")
		if err != nil {
			return err
		}
		r.Data.IssueTemplates = rows
	}
	if id := settings.DefaultProjectTemplateID; id != "" {
		match := func(candidate string) bool { return candidate == id }
		keep := func(item domain.ProjectTemplate) bool {
			return match(item.ID) && (len(item.TeamIDs) == 0 || slices.ContainsFunc(item.TeamIDs, visible) && slices.ContainsFunc(item.TeamIDs, canSee))
		}
		rows, err := teamSettingsTemplateRows(ctx, r, "projectTemplates", legacyProjects, match, keep, "ID", "TeamIDs")
		if err != nil {
			return err
		}
		r.Data.ProjectTemplates = rows
	}
	BlankHiddenTemplateDefaults(&r.Data)
	return nil
}

func teamSettingsTemplateRows[T any](ctx context.Context, r *ResourceRead, field string, legacy []T, match func(string) bool, keep func(T) bool, fields ...string) ([]T, error) {
	if r.source == nil {
		if legacy == nil {
			return nil, nil
		}
		rows := []T{}
		for _, item := range legacy {
			if keep(item) {
				rows = append(rows, item)
			}
		}
		return rows, nil
	}
	index, _, _ := metadataLogicalField(field)
	absent, err := r.source.fields[index].isNil(ctx)
	if err != nil || absent {
		return nil, err
	}
	rows := []T{}
	err = r.visitNative(ctx, field, func(_ int, node metadataLogicalNode) error {
		return r.withHeader(ctx, node, []string{"ID"}, func(header reflect.Value) error {
			if !match(header.FieldByName("ID").String()) {
				return nil
			}
			value, err := r.projectNode(ctx, node, fields...)
			if err == nil && keep(value.Interface().(T)) {
				rows = append(rows, value.Interface().(T))
			}
			return err
		})
	})
	return rows, err
}
