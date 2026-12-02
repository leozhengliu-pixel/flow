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
	ids := sortedKeys(counts)
	for start := 0; start < len(ids); start += 500 {
		clause, args := bindList("project_id", ids[start:min(start+500, len(ids))])
		rows, err := tx.QueryContext(ctx, `SELECT project_id,COUNT(*) FROM issue_records WHERE workspace_key=? AND archived=0 AND `+clause+` GROUP BY project_id`, append([]any{workspace}, args...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var count int
			if err := rows.Scan(&id, &count); err != nil {
				rows.Close()
				return nil, err
			}
			counts[id] = count
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return counts, nil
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
