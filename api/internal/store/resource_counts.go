package store

import (
	"context"
	"errors"
	"slices"

	"flow/api/internal/domain"
)

// A scoped callback cannot count from its partial issue slice. Reactions and
// recurrence timing changes preserve membership, so restore the selected
// projects' counts for publication from the indexed issue rows.
func scopedIssueProjectCounts(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue) (map[string]int, error) {
	counts := map[string]int{}
	for _, issue := range issues {
		if issue.Project != nil && issue.Project.ID != "" {
			counts[issue.Project.ID] = 0
		}
	}
	if err := loadProjectIssueCounts(ctx, tx, tx.dialect, IssueRecordQuery{Workspace: workspace}, counts); err != nil {
		return nil, err
	}
	return counts, nil
}

// Project directory sources can omit the issues used to derive counts.
// Count the viewer's issues for this page in the same snapshot as its rows.
func refreshProjectPageIssueCounts(ctx context.Context, tx *sqlTx, query IssueRecordQuery, projects []domain.Project) error {
	return readProjectPageIssueCounts(ctx, tx, tx.dialect, query, projects)
}

func readProjectPageIssueCounts(ctx context.Context, reader metadataReader, dialect string, query IssueRecordQuery, projects []domain.Project) error {
	counts := make(map[string]int, len(projects))
	for _, project := range projects {
		if project.ID != "" {
			counts[project.ID] = 0
		}
	}
	if err := loadProjectIssueCounts(ctx, reader, dialect, query, counts); err != nil {
		return err
	}
	for i := range projects {
		projects[i].IssueCount = counts[projects[i].ID]
	}
	return nil
}

// RefreshProjectPageIssueCounts replaces the counts of one page of projects
// with the viewer's active issues, read from the indexed issue rows in one
// snapshot. Window pages carry stored project summaries, and a stored count
// does not follow issue creation, moves or archiving.
func (s *SQLiteStore) RefreshProjectPageIssueCounts(ctx context.Context, query IssueRecordQuery, projects []domain.Project) error {
	if len(projects) == 0 {
		return nil
	}
	if err := readProjectPageIssueCounts(s.db.withSQLiteSearchReads(ctx), s.db, s.dialect, query, projects); err != errProjectCountSnapshot {
		return err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return refreshProjectPageIssueCounts(ctx, tx, query, projects)
}

var errProjectCountSnapshot = errors.New("project counts require a read transaction")

func loadProjectIssueCounts(ctx context.Context, reader metadataReader, dialect string, query IssueRecordQuery, counts map[string]int) error {
	const batch = 500
	var guard string
	if db, standalone := reader.(*sqlDatabase); standalone {
		if len(counts) > batch || workspaceReadPinned(ctx) || db.criticalPool(ctx) != nil {
			return errProjectCountSnapshot
		}
		if dialect == "mysql" {
			// Check this connection even for empty results. An empty ID is never requested.
			guard = " UNION ALL SELECT '',0 WHERE @@session.transaction_isolation='READ-UNCOMMITTED' OR @@session.autocommit=0"
		}
	}
	identity := recordJournalIdentitySQL(dialect, "i.project_id")
	for query.ProjectIDs = range slices.Chunk(sortedKeys(counts), batch) {
		prefix, scopeArgs := projectIssueCountAccessCTE(dialect, query)
		where, args, err := issueRecordWhere(dialect, query)
		if err != nil {
			return err
		}
		rows, err := reader.QueryContext(ctx, prefix+`SELECT `+identity+`,COUNT(*) FROM issue_records i WHERE `+where+` GROUP BY `+identity+guard, append(scopeArgs, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var count int
			if err := rows.Scan(&id, &count); err != nil {
				rows.Close()
				return err
			}
			if guard != "" && id == "" {
				rows.Close()
				return errProjectCountSnapshot
			}
			if _, selected := counts[id]; selected {
				counts[id] = count
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func projectIssueCountAccessCTE(dialect string, query IssueRecordQuery) (string, []any) {
	access := query.Access
	if access == nil || access.Admin {
		return "", nil
	}
	// Only issues on these projects need a share check. Their ancestors
	// can belong to other projects and are looked up by workspace and ID.
	projects, args := bindList("i.project_id", query.ProjectIDs)
	args = append([]any{query.Workspace}, args...)
	if len(access.VisibleTeamIDs) > 0 {
		teams, teamArgs := bindList("i.team_id", access.VisibleTeamIDs)
		projects += " AND NOT " + teams
		args = append(args, teamArgs...)
	}
	parents := `SELECT a.target_id,i.parent_id FROM issue_ancestors a CROSS JOIN issue_records i
	 WHERE i.workspace_key=? AND i.id=a.id AND i.parent_id<>''`
	if dialect == "postgres" {
		// Keep the parent lookup dependent on a.id. A plain join let the
		// planner scan the workspace to hash the issue side of the join.
		parents = `SELECT a.target_id,i.parent_id FROM issue_ancestors a CROSS JOIN LATERAL (
		 SELECT parent_id FROM issue_records WHERE workspace_key=? AND id=a.id AND parent_id<>'' LIMIT 1
		) i`
	}
	grant, grantArgs := issueGrantPredicate(query)
	// A scalar probe with LIMIT 1 also prevents a scan of unrelated grants.
	prefix := `WITH RECURSIVE issue_ancestors(target_id,id) AS (
	 SELECT i.id,i.id FROM issue_records i WHERE i.workspace_key=? AND i.archived=0 AND ` + projects + `
	 UNION ` + parents + `
	), shared_issues(id) AS (
	 SELECT DISTINCT a.target_id FROM issue_ancestors a WHERE (
	  SELECT 1 FROM issue_permission_records p WHERE p.issue_id=a.id AND ` + grant + ` LIMIT 1
	 )=1
	) `
	return prefix, append(append(args, query.Workspace), grantArgs...)
}

func installScopedIssueProjectCounts(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, issues []domain.Issue) error {
	counts, err := scopedIssueProjectCounts(ctx, tx, workspace, issues)
	if err != nil || len(counts) == 0 {
		return err
	}
	projects := data.Projects
	copied := false
	for i, project := range projects {
		if count, ok := counts[project.ID]; ok && count != project.IssueCount {
			if !copied {
				projects = slices.Clone(projects)
				copied = true
			}
			projects[i].IssueCount = count
		}
	}
	data.Projects = projects
	return nil
}

// RedactUserTeams also applies to application users embedded as actors.
func RedactUserTeams(user *domain.User, allowed func(string) bool) {
	user.AppTeamIDs = slices.DeleteFunc(slices.Clone(user.AppTeamIDs), func(id string) bool { return !allowed(id) })
}

// RefreshResourceCounts recomputes counts after a credential narrows the
// viewer projection. The caller owns data and its nested collections.
func RefreshResourceCounts(data *domain.Bootstrap) {
	refreshResourceCounts(data)
}

// RedactProjectProgress removes stored aggregates whose historical issue
// population cannot be narrowed to a credential's selected teams.
func RedactProjectProgress(project *domain.Project) {
	clearProjectProgressHistories(project)
	project.Progress = 0
}

// refreshResourceCounts derives aggregate counts from the relationships that
// own them. Stored counters are only denormalized read models.
func refreshResourceCounts(data *domain.Bootstrap) {
	counts := make(map[string]int, len(data.Labels))
	projectIssueCounts := make(map[string]int, len(data.Projects))

	for _, issue := range data.Issues {
		if issue.ArchivedAt != nil {
			continue
		}
		incrementLabelCounts(counts, labelIDs(issue.Labels))
		if issue.Project != nil {
			projectIssueCounts[issue.Project.ID]++
		}
	}
	for _, project := range data.Projects {
		if project.ArchivedAt != nil {
			continue
		}
		incrementLabelCounts(counts, project.LabelIDs)
	}
	for _, initiative := range data.Initiatives {
		incrementLabelCounts(counts, initiative.LabelIDs)
	}

	labelsByID := make(map[string]domain.IssueLabel, len(data.Labels))
	for index := range data.Labels {
		data.Labels[index].IssueCount = counts[data.Labels[index].ID]
		labelsByID[data.Labels[index].ID] = data.Labels[index]
	}
	for issueIndex := range data.Issues {
		for labelIndex := range data.Issues[issueIndex].Labels {
			if label, ok := labelsByID[data.Issues[issueIndex].Labels[labelIndex].ID]; ok {
				data.Issues[issueIndex].Labels[labelIndex] = label
			}
			data.Issues[issueIndex].Labels[labelIndex].IssueCount = 0
		}
	}
	for index := range data.Projects {
		data.Projects[index].IssueCount = projectIssueCounts[data.Projects[index].ID]
	}
}

func incrementLabelCounts(counts map[string]int, ids []string) {
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		counts[id]++
	}
}

func labelIDs(labels []domain.IssueLabel) []string {
	ids := make([]string, 0, len(labels))
	for _, label := range labels {
		ids = append(ids, label.ID)
	}
	return ids
}
