package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

var issuePointAuthorizationFields = map[reflect.Type][]string{
	reflect.TypeFor[domain.Issue]():           {"ID", "Identifier", "PreviousIdentifiers", "Team", "Creator", "ParentID", "Permissions"},
	reflect.TypeFor[domain.Team]():            {"ID"},
	reflect.TypeFor[domain.User]():            {"ID"},
	reflect.TypeFor[domain.IssuePermission](): {"SubjectType", "SubjectID", "Role"},
}

func (r *IssueWriteAuthorizationRead) loadPointIssuePolicy(ctx context.Context, userID string, key *domain.APIKey, request IssueWriteAuthorizationRequest) error {
	s := r.owner.store
	ctx = r.owner.metadataOutputContext(ctx)
	var policy domain.Bootstrap
	borrowed := false
	if caller, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && caller.database == s.db {
		if caller.workspace != r.query.Workspace || caller.reader == nil {
			return ErrMetadataRecordQuery
		}
		policy = caller.metadata
		borrowed = true
	} else if r.snapshot {
		return ErrResourceAccessChanged
	} else {
		s.mu.RLock()
		current, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), r.query.Workspace)
		policy = s.workspaces[r.query.Workspace]
		s.mu.RUnlock()
		if err != nil {
			return err
		}
		current.Release()
		if current != r.owner.source {
			return issuePointPolicyChanged(key == nil && s.dialect == "sqlite")
		}
	}
	ctx, tx, closeSnapshot, err := r.rowSnapshot(ctx)
	if err != nil {
		return err
	}
	defer closeSnapshot()
	stamp, epoch, err := s.snapshotAccessStamp(ctx, tx, r.query.Workspace, nil)
	if err != nil {
		return err
	}
	if err := s.validateMetadataLogicalOrigin(ctx, metadataLogicalOrigin{
		workspace: r.query.Workspace, stamp: copyStamp{workspaceID: policy.Workspace.ID},
	}, stamp.workspaceID); err != nil {
		return err
	}
	source := r.owner.source
	if r.snapshot {
		// The policy, the grant and every header below share one snapshot.
	} else if installed := source.Stamp(); source.behind.Load() || installed.workspaceID != stamp.workspaceID || (borrowed || installed.revision >= 0) && installed != stamp {
		return issuePointPolicyChanged(key == nil && s.dialect == "sqlite")
	}
	r.pointStamp, r.pointEpoch, r.pointCredential = stamp, epoch, key != nil
	user, role, members, err := r.owner.authorizationPrincipal(ctx, stamp.workspaceID, userID)
	if err != nil {
		return err
	}
	if r.snapshot && key == nil {
		s.pinnedSnapshotState(ctx, r.query.Workspace, stamp.workspaceID).rememberPrincipal(user, role, members)
	}
	r.Data = domain.Bootstrap{Workspace: policy.Workspace, Viewer: user, ViewerRole: role, TeamMembers: members}
	if request.PathReference != "" {
		id, err := s.authorizedIssueLookupID(ctx, r.query.Workspace, request.PathReference)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		r.pointPathCandidate = id
		if id != "" && !slices.Contains(r.query.Filter.Values, id) {
			r.query.Filter.Values = append(r.query.Filter.Values, id)
		}
	}
	// Keep the SQL issue visibility predicate, including inherited grants.
	// Only candidate teams and the teams named by their grants are relevant.
	teamIDs, err := r.issuePointVisibilityTeams(ctx, tx)
	if err != nil {
		return err
	}
	point := domain.Bootstrap{Workspace: policy.Workspace, Viewer: user, TeamMembers: members}
	point.Teams, point.TeamSettings = authorizationTeamPolicy(policy, teamIDs)
	access := issueAccessFromPolicy(point, userID, role)
	if access.Admin && slices.ContainsFunc(teamIDs, func(id string) bool { _, exists := policy.TeamByID[id]; return !exists }) {
		// The collection predicate also includes historical issues whose team
		// no longer exists, but only if every active team is readable.
		allTeams := domain.Bootstrap{Teams: policy.Teams, TeamSettings: policy.TeamSettings, Viewer: user, TeamMembers: members}
		access.Admin = issueAccessFromPolicy(allTeams, userID, role).Admin
	}
	if (&resourceAccessPolicy{key: key}).selected() {
		r.query.AllowedTeamIDs = append([]string{}, key.TeamIDs...)
	}
	r.query.Access = &access
	if err := r.loadIssueHeaders(ctx); err != nil {
		return err
	}
	return r.selectIssuePointTargets(ctx, tx, policy, key, request)
}

// beginIssueSnapshotAuthorization decides an issue update from the snapshot
// ctx is pinned to: the issue, a new parent, their grants, and the destination
// project, cycle and assignee, all from rows.
func (s *SQLiteStore) beginIssueSnapshotAuthorization(ctx context.Context, userID string, key *domain.APIKey, request IssueWriteAuthorizationRequest) (*IssueWriteAuthorizationRead, error) {
	if !request.PointPolicy || userID == "" || len(request.IDs) == 0 || len(request.IDs) > 2 || request.Query.Workspace == "" {
		return nil, ErrIssueQuery
	}
	read := &IssueWriteAuthorizationRead{owner: &ResourceRead{store: s}, query: request.Query, pointPolicy: true, pointPolicyNeutral: request.PolicyNeutral, snapshot: true}
	cost := uint64(132 << 10)
	for _, id := range request.IDs {
		cost += uint64(len(id)) * 8
	}
	err := read.owner.reserve(ctx, cost)
	if err == nil {
		read.query.Filter = IssueFilter{Field: "id", Values: slices.Clone(request.IDs)}
		read.query.Archived, read.query.Limit = "all", 500
		err = read.loadPointIssuePolicy(ctx, userID, key, request)
	}
	if err != nil {
		read.Close()
		return nil, err
	}
	return read, nil
}

// visitPointTarget reads the canonical header of a destination record.
func (r *IssueWriteAuthorizationRead) visitPointTarget(ctx context.Context, tx *sqlTx, field, id string, typ reflect.Type, name string, visit func(reflect.Value)) error {
	return r.owner.visitCanonicalAuthorizationRecord(ctx, tx, r.query.Workspace, field, id, telemetry.AuthorizationMetadataRows, typ, []string{"ID", name}, func(value reflect.Value) error {
		visit(value)
		return nil
	})
}

func (r *IssueWriteAuthorizationRead) issuePointVisibilityTeams(ctx context.Context, tx *sqlTx) ([]string, error) {
	return issuePointVisibilityTeams(ctx, tx, r.owner, r.query.Workspace, r.query.Filter.Values)
}

func issuePointVisibilityTeams(ctx context.Context, reader metadataReader, owner *ResourceRead, workspace string, ids []string) ([]string, error) {
	prefix, args := issueAncestorsCTE(workspace, ids)
	match, values := bindList("i.id", ids)
	args = append(args, workspace)
	args = append(args, values...)
	args = append(args, workspace)
	var teams []string
	err := visitPresenceRows(ctx, reader, telemetry.PresenceIssueTeams, prefix+`SELECT i.team_id FROM issue_records i WHERE i.workspace_key=? AND `+match+`
	 UNION SELECT p.subject_id FROM issue_ancestors a CROSS JOIN issue_permission_records p
	 WHERE p.workspace_key=? AND p.issue_id=a.id AND p.subject_type='team'`, args, func(rows *sql.Rows) error {
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if err := owner.reserve(ctx, uint64(len(id))*8+4096); err != nil {
				return err
			}
			teams = append(teams, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return teams, nil
}

func issuePointPolicyChanged(retrySession bool) error {
	if retrySession {
		return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged, ErrIssueAuthorizationPolicyChanged)
	}
	return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
}

func (r *IssueWriteAuthorizationRead) selectIssuePointTargets(ctx context.Context, tx *sqlTx, policy domain.Bootstrap, key *domain.APIKey, request IssueWriteAuthorizationRequest) error {
	data := &r.Data
	teamIDs := slices.Clone(request.TeamIDs)
	for _, issue := range data.Issues {
		teamIDs = append(teamIDs, issue.Team.ID)
	}
	for _, member := range data.TeamMembers {
		teamIDs = append(teamIDs, member.TeamID)
	}
	var projects []domain.Project
	if request.ProjectID != "" && r.snapshot {
		if err := r.visitPointTarget(ctx, tx, "projects", request.ProjectID, reflect.TypeFor[domain.Project](), "TeamIDs", func(value reflect.Value) {
			project := value.Interface().(domain.Project)
			projects = append(projects, project)
			teamIDs = append(teamIDs, project.TeamIDs...)
		}); err != nil {
			return err
		}
	} else if request.ProjectID != "" {
		reader := &DocumentRead{owner: r.owner}
		if err := reader.visitDocumentProjects(ctx, []string{request.ProjectID}, nil, func(_ int, node metadataLogicalNode, _ string) error {
			value, err := r.owner.projectNode(ctx, node, "ID", "TeamIDs")
			if err != nil {
				return err
			}
			project := value.Interface().(domain.Project)
			projects = append(projects, project)
			teamIDs = append(teamIDs, project.TeamIDs...)
			return nil
		}); err != nil {
			return err
		}
	}
	var cycles []domain.Cycle
	if request.CycleID != "" && r.snapshot {
		if err := r.visitPointTarget(ctx, tx, "cycles", request.CycleID, reflect.TypeFor[domain.Cycle](), "TeamID", func(value reflect.Value) {
			cycle := value.Interface().(domain.Cycle)
			cycles = append(cycles, cycle)
			teamIDs = append(teamIDs, cycle.TeamID)
		}); err != nil {
			return err
		}
	} else if request.CycleID != "" {
		if err := r.owner.visitNativeID(ctx, "cycles", request.CycleID, func(_ int, node metadataLogicalNode) error {
			value, err := r.owner.projectNode(ctx, node, "ID", "TeamID")
			if err != nil {
				return err
			}
			cycle := value.Interface().(domain.Cycle)
			cycles = append(cycles, cycle)
			teamIDs = append(teamIDs, cycle.TeamID)
			return nil
		}); err != nil {
			return err
		}
	}
	if err := r.owner.reserve(ctx, uint64(len(teamIDs))*4096+64<<10); err != nil {
		return err
	}
	data.Teams, data.TeamSettings = authorizationTeamPolicy(policy, teamIDs)
	allowed := visibleTeamSet(data, data.Viewer.ID, data.ViewerRole)
	scope := viewerTeamScope(*data, allowed, data.Viewer.ID, data.ViewerRole)
	selected := (&resourceAccessPolicy{key: key}).selected()
	keyAllows := func(teamID string) bool { return !selected || slices.Contains(key.TeamIDs, teamID) }
	content := func(teamID string) bool { return scope.Content[teamID] && keyAllows(teamID) }
	for _, project := range projects {
		if !selected && len(project.TeamIDs) == 0 || slices.ContainsFunc(project.TeamIDs, content) {
			data.Projects = []domain.Project{{ID: project.ID}}
			break
		}
	}
	for _, cycle := range cycles {
		if content(cycle.TeamID) {
			data.Cycles = []domain.Cycle{{ID: cycle.ID}}
			break
		}
	}
	if request.AssigneeID != "" {
		known, err := r.owner.store.issueAuthorizationPersonKnown(ctx, data.Workspace.ID, data.Viewer.ID, data.ViewerRole, allowed, request.AssigneeID)
		if err != nil {
			return err
		}
		if known {
			data.Users = []domain.User{{ID: request.AssigneeID}}
		}
	}
	for id := range data.TeamSettings {
		if !allowed[id] || !keyAllows(id) {
			delete(data.TeamSettings, id)
		}
	}
	data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !allowed[team.ID] || !keyAllows(team.ID) })
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !allowed[member.TeamID] || !keyAllows(member.TeamID) })
	return errors.Join(metadataOutputError(ctx), ctx.Err())
}
