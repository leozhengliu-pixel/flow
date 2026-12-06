package store

import (
	"context"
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
	if err := loadProjectIssueCounts(ctx, tx, IssueRecordQuery{Workspace: workspace}, counts); err != nil {
		return nil, err
	}
	return counts, nil
}

// Project directory sources can omit the issues used to derive counts.
// Count the viewer's issues for this page in the same snapshot as its rows.
func refreshProjectPageIssueCounts(ctx context.Context, tx *sqlTx, query IssueRecordQuery, projects []domain.Project) error {
	counts := make(map[string]int, len(projects))
	for _, project := range projects {
		if project.ID != "" {
			counts[project.ID] = 0
		}
	}
	if err := loadProjectIssueCounts(ctx, tx, query, counts); err != nil {
		return err
	}
	for i := range projects {
		projects[i].IssueCount = counts[projects[i].ID]
	}
	return nil
}

func loadProjectIssueCounts(ctx context.Context, tx *sqlTx, query IssueRecordQuery, counts map[string]int) error {
	ids := sortedKeys(counts)
	prefix, scopeArgs := issueAccessCTE(query)
	identity := "i.project_id"
	if tx.dialect == "mysql" {
		// Retain the indexed predicate and group exact IDs as Go does.
		identity = "CAST(i.project_id AS BINARY)"
	}
	for start := 0; start < len(ids); start += 500 {
		query.ProjectIDs = ids[start:min(start+500, len(ids))]
		where, args, err := issueRecordWhere(query)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, prefix+`SELECT `+identity+`,COUNT(*) FROM issue_records i WHERE `+where+` GROUP BY `+identity, append(scopeArgs, args...)...)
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
