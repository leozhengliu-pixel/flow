package store

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

type searchMetadataReferences struct {
	projects, issues   map[string]string // requested ID to canonical visible ID
	pipelines, members map[string]bool
}

// Scope checks use the same canonical references as issue reads. Gather the
// references for one ordered page before accepting its results.
func (s *SQLiteStore) loadSearchMetadataReferences(ctx context.Context, policy domain.Bootstrap, q IssueRecordQuery, allowed map[string]bool, batch []any) (searchMetadataReferences, error) {
	var refs searchMetadataReferences
	members := map[string]bool{}
	projects := map[string]bool{}
	var releases []*domain.Release
	for _, candidate := range batch {
		switch item := candidate.(type) {
		case *domain.Initiative:
			if item.LeadTeamID == "" && !searchAnyTeamAllowed(item.ContributingTeamIDs, allowed) {
				for _, id := range item.ProjectIDs {
					projects[id] = true
				}
			}
		case *domain.User:
			if policy.ViewerRole == "guest" && item.ID != policy.Viewer.ID {
				members[item.ID] = true
			}
		case *domain.Release:
			releases = append(releases, item)
			for _, id := range item.ProjectIDs {
				projects[id] = true
			}
		case *domain.SavedView:
			if item.ProjectID != "" && searchViewScopeAllowed(item, policy.Viewer.ID, allowed) {
				projects[item.ProjectID] = true
			}
		}
	}
	if len(members) > 0 && len(allowed) > 0 {
		var err error
		refs.members, err = s.searchGuestMembers(ctx, policy.Workspace.ID, members, allowed)
		if err != nil {
			return refs, err
		}
	}
	if len(projects) > 0 {
		issues := make([]domain.Issue, 0, len(projects))
		for id := range projects {
			issues = append(issues, domain.Issue{Project: &domain.ProjectSummary{ID: id}})
		}
		var present map[string]bool
		if len(releases) > 0 {
			present = make(map[string]bool, len(projects))
		}
		visible, err := s.issueReferenceMetadata(ctx, q, issues, present)
		if err != nil {
			return refs, err
		}
		// Only the decoded search page loses deleted links. Every remaining
		// project must still pass the release's visibility check.
		for _, item := range releases {
			item.ProjectIDs = slices.DeleteFunc(item.ProjectIDs, func(id string) bool {
				return !present[s.searchTextID(id)]
			})
		}
		canonical := make(map[string]bool, len(visible.Projects))
		for _, project := range visible.Projects {
			canonical[project.ID] = true
		}
		refs.projects = make(map[string]string, len(canonical))
		for id := range projects {
			if key := s.searchTextID(id); canonical[key] {
				refs.projects[id] = key
			}
		}
	}
	if len(releases) == 0 {
		return refs, nil
	}
	pipelines := map[string]bool{}
	for _, item := range releases {
		if item.PipelineID != "" && searchAllReferencesVisible(item.ProjectIDs, refs.projects) {
			pipelines[item.PipelineID] = true
		}
	}
	var err error
	refs.pipelines, err = s.searchVisiblePipelines(ctx, q, pipelines, allowed)
	if err != nil {
		return refs, err
	}
	issues := map[string]bool{}
	for _, item := range releases {
		if refs.releaseParentsVisible(item) {
			for _, id := range item.IssueIDs {
				issues[id] = true
			}
		}
	}
	refs.issues, err = s.searchVisibleIssueReferences(ctx, q, slices.Sorted(maps.Keys(issues)))
	return refs, err
}

func (s *SQLiteStore) searchGuestMembers(ctx context.Context, workspaceID string, members, allowed map[string]bool) (map[string]bool, error) {
	ids := slices.Sorted(maps.Keys(members))
	users, userArgs := bindList("user_id", ids)
	teams, teamArgs := bindList("team_id", slices.Sorted(maps.Keys(allowed)))
	args := append(append([]any{workspaceID}, userArgs...), teamArgs...)
	query := "SELECT DISTINCT user_id AS id FROM team_memberships WHERE workspace_id=? AND " + users + " AND " + teams
	visible := map[string]bool{}
	if s.dialect == "mysql" {
		matches, err := s.matchMySQLSearchIDs(ctx, "", query, args, ids)
		for id := range matches {
			visible[id] = true
		}
		return visible, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	canonical := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		canonical[id] = true
	}
	for _, id := range ids {
		if canonical[s.searchTextID(id)] {
			visible[id] = true
		}
	}
	return visible, rows.Err()
}

func (s *SQLiteStore) searchVisibleIssueReferences(ctx context.Context, q IssueRecordQuery, ids []string) (map[string]string, error) {
	matches := make(map[string]string, len(ids))
	if s.dialect != "mysql" {
		visible, err := s.VisibleIssueRecordIDs(ctx, q, ids)
		for _, id := range ids {
			if canonical := s.searchTextID(id); visible[canonical] {
				matches[id] = canonical
			}
		}
		return matches, err
	}
	q = relatedIssueVisibilityScope(q)
	prefix, prefixArgs := issueAccessCTE(q)
	for batch := range slices.Chunk(ids, 500) {
		q.Filter = IssueFilter{Field: "id", Values: batch}
		where, args, err := issueRecordWhere(s.dialect, q)
		if err != nil {
			return nil, err
		}
		found, err := s.matchMySQLSearchIDs(ctx, prefix, "SELECT DISTINCT i.id FROM issue_records i WHERE "+where, append(slices.Clone(prefixArgs), args...), batch)
		if err != nil {
			return nil, err
		}
		maps.Copy(matches, found)
	}
	return matches, nil
}

// Materialize the visible IDs once, then match each requested ID with the
// column's own collation. Return canonical IDs so two spellings of one
// visible issue still count as one reference.
func (s *SQLiteStore) matchMySQLSearchIDs(ctx context.Context, prefix, visible string, args []any, ids []string) (map[string]string, error) {
	if prefix == "" {
		prefix = "WITH "
	} else {
		prefix = strings.TrimSpace(prefix) + ", "
	}
	selects := make([]string, len(ids))
	for i, id := range ids {
		selects[i] = "SELECT " + strconv.Itoa(i) + ",id FROM visible_refs WHERE id=?"
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, prefix+"visible_refs AS ("+visible+") "+strings.Join(selects, " UNION ALL "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	matches := map[string]string{}
	for rows.Next() {
		var index int
		var id string
		if err := rows.Scan(&index, &id); err != nil {
			return nil, err
		}
		matches[ids[index]] = id
	}
	return matches, rows.Err()
}

func (s *SQLiteStore) searchTextID(id string) string {
	if s.dialect == "postgres" {
		return StripNUL(id)
	}
	return id
}

func (s *SQLiteStore) searchVisiblePipelines(ctx context.Context, q IssueRecordQuery, pipelines, allowed map[string]bool) (map[string]bool, error) {
	if len(pipelines) == 0 {
		return nil, nil
	}
	where, args := bindList("record_key", slices.Sorted(maps.Keys(pipelines)))
	rows, err := s.db.QueryContext(ctx, "SELECT record_key,"+s.jsonText("data", "teamIds")+" FROM workspace_metadata_records WHERE workspace_key=? AND field='releasePipelines' AND "+where, append([]any{q.Workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	visible := map[string]bool{}
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var teams []string
		if err := json.Unmarshal([]byte(raw), &teams); err != nil {
			return nil, err
		}
		visible[id] = searchTeamsAllowed(teams, allowed, q.AllowedTeamIDs == nil)
	}
	result := make(map[string]bool, len(visible))
	for id := range pipelines {
		result[id] = visible[s.searchTextID(id)]
	}
	return result, rows.Err()
}

func searchAnyTeamAllowed(ids []string, allowed map[string]bool) bool {
	return slices.ContainsFunc(ids, func(id string) bool { return allowed[id] })
}

func searchTeamsAllowed(ids []string, allowed map[string]bool, allowTeamless bool) bool {
	return len(ids) == 0 && allowTeamless || searchAnyTeamAllowed(ids, allowed)
}

func searchViewScopeAllowed(item *domain.SavedView, viewer string, allowed map[string]bool) bool {
	return (item.Scope != "team" || allowed[item.TeamID]) && (item.Scope != "personal" || item.OwnerID == viewer)
}

func searchAllReferencesVisible(ids []string, visible map[string]string) bool {
	// As in the single-release checks, repeated IDs cannot satisfy the
	// comparison against the number of distinct visible records.
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		canonical, ok := visible[id]
		if !ok || seen[canonical] {
			return false
		}
		seen[canonical] = true
	}
	return true
}

func (r searchMetadataReferences) releaseParentsVisible(item *domain.Release) bool {
	return searchAllReferencesVisible(item.ProjectIDs, r.projects) && (item.PipelineID == "" || r.pipelines[item.PipelineID])
}

func appendSearchMetadata(result *searchMetadataProjection, policy domain.Bootstrap, q IssueRecordQuery, allowed, memberTeams map[string]bool, linkScope *DocumentLinkScope, documentScope bootstrapTeamScope, refs searchMetadataReferences, candidate any) bool {
	switch item := candidate.(type) {
	case *domain.Project:
		if !searchTeamsAllowed(item.TeamIDs, allowed, q.AllowedTeamIDs == nil) {
			return false
		}
		result.Projects = append(result.Projects, *item)
	case *domain.Document:
		if item.Restricted {
			if q.Access != nil && !bootstrapDocumentVisible(&policy, *item, documentScope, linkScope) {
				return false
			}
		} else {
			// Admins can read linked content only when the private team boundary allows it.
			admin := q.Access == nil || q.Access.Admin
			linkOpen := admin || linkScope.Open(*item, func(id string) bool { return documentScope.Content[id] && allowed[id] })
			readable := admin || q.Access.WorkspaceAdmin && linkOpen && (len(item.TeamIDs) == 0 || slices.ContainsFunc(item.TeamIDs, func(id string) bool { return slices.Contains(q.Access.VisibleTeamIDs, id) }))
			implicit := len(item.Permissions) == 0 && (len(item.TeamIDs) == 0 && linkOpen || searchAnyTeamAllowed(item.TeamIDs, memberTeams))
			if !readable && item.Creator.ID != policy.Viewer.ID && !implicit && !documentGrantAllows(&policy, *item, memberTeams, linkOpen) {
				return false
			}
		}
		if q.AllowedTeamIDs != nil && len(item.TeamIDs) > 0 && !searchAnyTeamAllowed(item.TeamIDs, allowed) {
			return false
		}
		result.Documents = append(result.Documents, *item)
	case *domain.Initiative:
		if item.LeadTeamID != "" && !allowed[item.LeadTeamID] {
			return false
		}
		visible := item.LeadTeamID != "" || searchAnyTeamAllowed(item.ContributingTeamIDs, allowed) || slices.ContainsFunc(item.ProjectIDs, func(id string) bool {
			_, ok := refs.projects[id]
			return ok
		})
		if !visible && (len(item.ContributingTeamIDs) > 0 || len(item.ProjectIDs) > 0) {
			return false
		}
		result.Initiatives = append(result.Initiatives, *item)
	case *domain.User:
		if policy.ViewerRole == "guest" && item.ID != policy.Viewer.ID && !refs.members[item.ID] {
			return false
		}
		result.Users = append(result.Users, *item)
	case *domain.Customer:
		result.Customers = append(result.Customers, *item)
	case *domain.Release:
		if !refs.releaseParentsVisible(item) || !searchAllReferencesVisible(item.IssueIDs, refs.issues) {
			return false
		}
		result.Releases = append(result.Releases, *item)
	case *domain.SavedView:
		_, projectVisible := refs.projects[item.ProjectID]
		if !searchViewScopeAllowed(item, policy.Viewer.ID, allowed) || item.ProjectID != "" && !projectVisible {
			return false
		}
		result.SavedViews = append(result.SavedViews, *item)
	default:
		return false
	}
	return true
}
