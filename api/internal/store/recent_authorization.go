package store

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

func (r *PointAuthorization) RecentVisible(ctx context.Context, kind, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	switch kind {
	case "issue":
		visible, err := r.VisibleIssues(ctx, IssueRecordQuery{}, []string{id})
		return visible[id], err
	case "project":
		return r.ProjectVisible(ctx, id)
	case "initiative":
		value, err := r.record(ctx, "initiatives", id, "LeadTeamID", "ContributingTeamIDs", "ProjectIDs")
		if err != nil || !value.IsValid() {
			return false, err
		}
		return r.recentInitiativeVisible(ctx, value.Interface().(domain.Initiative))
	case "member":
		return r.recentMemberVisible(ctx, id)
	case "document":
		return r.recentDocumentVisible(ctx, id)
	case "customer":
		if r.Role == "guest" || !r.recentAppScope("customer:read", "customer:write") {
			return false, nil
		}
		value, err := r.record(ctx, "customers", id, "ID")
		return value.IsValid(), err
	case "release":
		return r.recentReleaseVisible(ctx, id)
	case "view":
		value, err := r.record(ctx, "savedViews", id, "Scope", "OwnerID", "TeamID", "ProjectID")
		if err != nil || !value.IsValid() {
			return false, err
		}
		view := value.Interface().(domain.SavedView)
		if view.Scope == "personal" && view.OwnerID != r.Viewer.ID || view.Scope == "team" && !r.policy.teamAllowed(view.TeamID) {
			return false, nil
		}
		if view.ProjectID != "" {
			return r.ProjectVisible(ctx, view.ProjectID)
		}
		return true, nil
	default:
		return false, nil
	}
}

func (r *PointAuthorization) recentAppScope(scopes ...string) bool {
	key := r.policy.key
	return key == nil || key.Actor != "app" || slices.ContainsFunc(scopes, func(scope string) bool { return resourceKeyHasScope(*key, scope) })
}

func (r *PointAuthorization) recentMemberVisible(ctx context.Context, id string) (bool, error) {
	s := r.owner.store
	if r.Role != "guest" || id == r.Viewer.ID {
		var found bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id WHERE m.workspace_id=? AND `+s.metadataRecordKeyEquals("m.user_id", "?")+`)`, r.Workspace.ID, id).Scan(&found)
		return found, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.team_id FROM team_memberships t
		JOIN workspace_memberships m ON m.workspace_id=t.workspace_id AND m.user_id=t.user_id
		JOIN auth_users u ON u.id=m.user_id WHERE t.workspace_id=? AND `+s.metadataRecordKeyEquals("t.user_id", "?"), r.Workspace.ID, id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var teams []string
	for rows.Next() {
		var teamID string
		if err := rows.Scan(&teamID); err != nil {
			return false, err
		}
		if r.recent != nil {
			if err := r.owner.reserve(ctx, uint64(len(teamID))+64); err != nil {
				return false, err
			}
			teams = append(teams, teamID)
			continue
		}
		if r.teamScope(teamID).Teams[teamID] {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	// A snapshot uses one connection. Finish the membership cursor before
	// reading any team policy on that connection.
	return slices.ContainsFunc(teams, func(id string) bool { return r.teamScope(id).Teams[id] }), nil
}

func (r *PointAuthorization) recentInitiativeVisible(ctx context.Context, item domain.Initiative) (bool, error) {
	if r.Role == "guest" || !r.recentAppScope("initiative:read", "initiative:write") || item.LeadTeamID != "" && !r.policy.teamContent(item.LeadTeamID) {
		return false, nil
	}
	if r.policy.selected() {
		return r.anyRecentProject(ctx, item.ProjectIDs, true)
	}
	if item.LeadTeamID != "" || len(item.ContributingTeamIDs) == 0 && len(item.ProjectIDs) == 0 || slices.ContainsFunc(item.ContributingTeamIDs, r.policy.teamContent) {
		return true, nil
	}
	return r.anyRecentProject(ctx, item.ProjectIDs, false)
}

func (r *PointAuthorization) anyRecentProject(ctx context.Context, ids []string, selected bool) (bool, error) {
	for _, id := range ids {
		visible, err := r.projectVisible(ctx, id, selected)
		if err != nil || visible {
			return visible, err
		}
	}
	return false, nil
}

func (r *PointAuthorization) recentReleaseVisible(ctx context.Context, id string) (bool, error) {
	if !r.recentAppScope("release:read") {
		return false, nil
	}
	value, err := r.record(ctx, "releases", id, "ArchivedAt", "PipelineID", "ProjectIDs", "IssueIDs")
	if err != nil || !value.IsValid() {
		return false, err
	}
	release := value.Interface().(domain.Release)
	if release.ArchivedAt != nil {
		return false, nil
	}
	if release.PipelineID != "" {
		value, err := r.record(ctx, "releasePipelines", release.PipelineID, "TeamIDs")
		if err != nil || !value.IsValid() {
			return false, err
		}
		teams := value.Interface().(domain.ReleasePipeline).TeamIDs
		return len(teams) == 0 || slices.ContainsFunc(teams, r.policy.teamAllowed), nil
	}
	if !r.policy.selected() {
		return true, nil
	}
	// The paged projection keeps readable issue links, including those it
	// has not loaded into the issue collection. The key sees an unlinked
	// release when the viewer has no readable project or issue links.
	visible, err := r.anyRecentProject(ctx, release.ProjectIDs, true)
	if err != nil || visible {
		return visible, err
	}
	visible, err = r.anyRecentProject(ctx, release.ProjectIDs, false)
	if err != nil || !visible {
		return !visible, err
	}
	issues, err := r.visibleIssues(ctx, IssueRecordQuery{}, release.IssueIDs, false)
	return len(issues) != 0, err
}

func (r *PointAuthorization) recentDocumentVisible(ctx context.Context, id string) (bool, error) {
	value, err := r.record(ctx, "documents", id, "ID", "Creator", "Permissions", "TeamIDs", "InheritedTeamIDs", "ArchivedAt", "Restricted")
	if err != nil {
		return false, err
	}
	if value.IsValid() {
		document := value.Interface().(domain.Document)
		ids := append(slices.Clone(document.TeamIDs), document.InheritedTeamIDs...)
		for _, grant := range document.Permissions {
			if grant.SubjectType == "team" {
				ids = append(ids, grant.SubjectID)
			}
		}
		data, scope := r.teamPolicy(ids...)
		data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !scope.Teams[team.ID] })
		if (document.ArchivedAt == nil || !document.Restricted) && bootstrapDocumentVisible(&data, document, scope, NewDocumentLinkScope(data.Teams, data.TeamSettings)) {
			if !r.policy.selected() {
				return true, nil
			}
			document.TeamIDs = slices.DeleteFunc(document.TeamIDs, func(id string) bool { return !scope.Teams[id] })
			for id := range data.TeamSettings {
				if !scope.Teams[id] {
					delete(data.TeamSettings, id)
				}
			}
			data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !r.TeamVisible(team.ID) })
			if documentWithinKeyTeams(document, r.policy.key, NewDocumentLinkScope(data.Teams, data.TeamSettings)) {
				return true, nil
			}
		}
		if document.Restricted || document.ArchivedAt != nil {
			return false, nil
		}
	}
	// Older documents may be stored as resources on a project or initiative.
	// Match the embedded ID before projecting the parent's visibility fields.
	if r.recent != nil {
		visible, err := r.recentSnapshotParents(ctx, "projects", id)
		if err != nil || visible || r.Role == "guest" || !r.recentAppScope("initiative:read", "initiative:write") {
			return visible, err
		}
		return r.recentSnapshotParents(ctx, "initiatives", id)
	}
	visible := false
	err = (&DocumentRead{owner: r.owner}).visitDocumentProjects(ctx, nil, []string{id}, func(_ int, node metadataLogicalNode, _ string) error {
		return r.recentDocumentParent(ctx, node, "projects", id, &visible)
	})
	if err != nil || visible || r.Role == "guest" || !r.recentAppScope("initiative:read", "initiative:write") {
		return visible, err
	}
	err = r.owner.visitNative(ctx, "initiatives", func(_ int, node metadataLogicalNode) error {
		return r.recentDocumentParent(ctx, node, "initiatives", id, &visible)
	})
	return visible, err
}

func (r *PointAuthorization) recentDocumentParent(ctx context.Context, node metadataLogicalNode, kind, id string, visible *bool) error {
	resources, err := issueHotField(ctx, node, "Resources")
	if err != nil || resources.typ == nil {
		return err
	}
	matched := false
	err = resources.Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
		typ, err := issueHotField(ctx, item, "Type")
		if err != nil {
			return err
		}
		document, err := typ.StringEqual(ctx, "document")
		if err != nil || !document {
			return err
		}
		field, err := issueHotField(ctx, item, "ID")
		if err == nil && kind == "initiatives" {
			linked, linkErr := issueHotField(ctx, item, "DocumentID")
			if linkErr != nil {
				return linkErr
			}
			if linked.typ != nil {
				empty, linkErr := linked.StringEqual(ctx, "")
				if linkErr != nil {
					return linkErr
				}
				if !empty {
					field = linked
				}
			}
		}
		if err != nil || field.typ == nil {
			return err
		}
		matched, err = field.StringEqual(ctx, id)
		if err == nil && matched {
			return ErrMetadataIterationDone
		}
		return err
	})
	if err != nil && !errors.Is(err, ErrMetadataIterationDone) || !matched {
		return err
	}
	if kind == "projects" {
		value, err := r.owner.projectNode(ctx, node, "TeamIDs")
		if err != nil {
			return err
		}
		project := value.Interface().(domain.Project)
		*visible = r.policy.projectVisible(project) && (!r.policy.selected() || slices.ContainsFunc(project.TeamIDs, r.policy.teamAllowed))
	} else {
		value, err := r.owner.projectNode(ctx, node, "LeadTeamID", "ContributingTeamIDs", "ProjectIDs")
		if err != nil {
			return err
		}
		*visible, err = r.recentInitiativeVisible(ctx, value.Interface().(domain.Initiative))
		if err != nil {
			return err
		}
	}
	if *visible {
		return ErrMetadataIterationDone
	}
	return nil
}
