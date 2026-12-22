package store

import (
	"context"
	"slices"

	"flow/api/internal/domain"
)

// IssueLifecycleTargets limits the additional directories needed to check
// references. Issue IDs, including parents, are passed in the query filter.
type IssueLifecycleTargets struct {
	Project, Cycle, Assignee, Template, Trash, TrashedIssue string
}

// IssueLifecycleAccess borrows the route's policy transaction. It never
// opens a second authorization snapshot or retains the reader for the write.
func (s *SQLiteStore) IssueLifecycleAccess(ctx context.Context, userID string, key *domain.APIKey, query IssueRecordQuery, targets IssueLifecycleTargets) (_ *IssueWriteAuthorizationRead, err error) {
	binding, ok := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	// SQLite uses a serializable read transaction for the same snapshot.
	if !ok || userID == "" || binding.workspace != query.Workspace || !binding.matches(s, held) ||
		s.dialect != "sqlite" && !binding.reader.repeatableRead {
		return nil, ErrAuthForbidden
	}
	if len(query.Filter.Values) > 1000 || len(query.ReleaseIDs) != 0 {
		return nil, ErrIssueQuery
	}
	r := &IssueWriteAuthorizationRead{owner: &ResourceRead{store: s}, query: query}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	if err := r.loadPolicy(ctx, userID, key); err != nil {
		return nil, err
	}
	if len(query.Filter.Values) != 0 {
		if err := r.loadIssueHeaders(ctx); err != nil {
			return nil, err
		}
	}
	var fields []string
	directory := s.lifecycleDirectory()
	for field, id := range map[string]string{"projects": targets.Project, "cycles": targets.Cycle, "users": targets.Assignee,
		"issueTemplates": targets.Template, "trash": targets.Trash} {
		if id != "" {
			directory.add(field, id)
			fields = append(fields, field)
		}
	}
	if targets.TrashedIssue != "" {
		directory.match("trash", s.jsonText("data", "resourceId")+"=?", targets.TrashedIssue)
		fields = append(fields, "trash")
	}
	slices.Sort(fields)
	if len(fields) == 0 {
		return r, nil
	}
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.issueLifecycleSource(directory.context(parser), r.owner, binding.reader, query.Workspace, binding.stamp, append(fields, "workspace", "viewer", "viewerRole")); err != nil {
		return nil, err
	}
	if err := portfolioReadFields(ctx, r.owner, r.owner.source, &r.Data, fields...); err != nil {
		return nil, err
	}
	access := &resourceAccessPolicy{teams: bootstrapTeamScope{Content: r.projectionScope.Content}, key: key}
	r.Data.Projects = slices.DeleteFunc(r.Data.Projects, func(project domain.Project) bool {
		return !access.projectAllowed(project) || access.selected() && len(project.TeamIDs) == 0
	})
	r.Data.Cycles = slices.DeleteFunc(r.Data.Cycles, func(cycle domain.Cycle) bool { return !access.teamAllowed(cycle.TeamID) })
	r.Data.IssueTemplates = slices.DeleteFunc(r.Data.IssueTemplates, func(template domain.IssueTemplate) bool {
		return !IssueTemplateTeamsVisible(template, func(id string) bool {
			return r.projectionScope.Teams[id] && (!access.selected() || slices.Contains(key.TeamIDs, id))
		})
	})
	return r, nil
}
