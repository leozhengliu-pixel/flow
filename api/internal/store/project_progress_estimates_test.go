package store

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func estimateHistoryFixture(t *testing.T, inherit, compact bool) (scaleFixture, *SQLiteStore, domain.Issue, string) {
	t.Helper()
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	f.db.projectProgressCompaction = compact
	workspace, parent := f.data.Workspace.URLKey, f.data.Teams[0].ID
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "progress.seed", "", nil, func(data *domain.Bootstrap) error {
		middle := domain.Team{ID: "middle", Key: "MID", Name: "Middle"}
		data.Teams = append(data.Teams, middle)
		data.TeamSettings[middle.ID] = domain.TeamSettings{TeamID: middle.ID, ParentTeamID: parent, InheritIssueEstimation: true, EstimateCountUnestimated: new(false)}
		child := data.TeamSettings[issue.Team.ID]
		child.ParentTeamID, child.InheritIssueEstimation, child.EstimateCountUnestimated = middle.ID, inherit, new(!inherit)
		data.TeamSettings[issue.Team.ID] = child
		root := data.TeamSettings[parent]
		root.EstimateCountUnestimated = new(true)
		data.TeamSettings[parent] = root
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, scaleIssuePersistenceView(t, f, true, true), issue, parent
}

func TestProjectProgressEstimateStatements(t *testing.T) {
	var before int64
	for _, inherit := range []bool{false, true} {
		f, view, issue, _ := estimateHistoryFixture(t, inherit, false)
		var statements, historyReads atomic.Int64
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			statements.Add(1)
			if strings.Contains(q, "FROM issue_records i LEFT JOIN issue_attribute_records") && strings.Contains(q, "i.project_id=?") || strings.Contains(q, "FROM workspace_content_records a") && strings.Contains(q, "JOIN issue_records i") {
				historyReads.Add(1)
			}
		})
		scaleIssuePersistenceUpdate(t, view, f.data.Workspace.URLKey, issue, false, ctx)
		got := statements.Load()
		t.Logf("inherited=%t issue edit statements=%d history reads=%d", inherit, got, historyReads.Load())
		if got == 0 || historyReads.Load() != 0 || inherit && got != before {
			t.Fatalf("statements before=%d after=%d history reads=%d", before, got, historyReads.Load())
		}
		before = got
	}
}

func TestProjectProgressEstimateRecords(t *testing.T) {
	f, view, issue, _ := estimateHistoryFixture(t, true, false)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	zero := new(0.0)
	_, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Estimate: zero}}, func(data *domain.Bootstrap, current *domain.Issue) error {
		current.Estimate = zero
		data.Activities[issue.ID] = []domain.ActivityEvent{
			{ID: "title", Type: "issue.updated", CreatedAt: issue.CreatedAt.AddDate(0, 0, 1), Metadata: domain.ActivityMetadata{"title": "Changed"}},
			{ID: "zero", Type: "issue.updated", CreatedAt: issue.CreatedAt.AddDate(0, 0, 7), Metadata: domain.ActivityMetadata{"estimateBefore": "", "estimate": "0"}},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := progressActivities(ctx, view.db, ws, []string{issue.ID})
	if err != nil || len(rows[issue.ID]) != 1 {
		t.Fatalf("estimate transitions %v: %v", rows, err)
	}
	if text, ok := rows[issue.ID][0].Metadata["estimateBefore"]; !ok || text != "" {
		t.Fatal("expected an unset previous estimate")
	}
	project := domain.Project{ID: issue.Project.ID}
	if _, err := rebuildProjectProgress(ctx, view.db, ws, &domain.Bootstrap{}, &project, nil, time.Now().UTC()); err != nil || len(project.ScopeHistory) < 2 || project.ScopeHistory[0].Value != 1 || project.ScopeHistory[1].Value != 0 {
		t.Fatalf("expected unset then zero: %+v, %v", project.ScopeHistory, err)
	}
}
