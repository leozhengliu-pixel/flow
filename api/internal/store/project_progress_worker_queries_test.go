package store

import (
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
)

// The worker already needs every issue header in this project. The start
// day can be determined from those headers under the same snapshot.
func TestProjectProgressOutboxIssueReadBound(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	job := claimProjectProgressFixture(t, view, workspace)
	var minimum, admission, headers atomic.Int64
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		sql := strings.ToLower(strings.Join(strings.Fields(query), " "))
		if !strings.Contains(sql, "from issue_records") || !strings.Contains(sql, "project_id") {
			return
		}
		switch {
		case strings.Contains(sql, "min(created_at)"):
			minimum.Add(1)
		case strings.Contains(sql, "left join issue_attribute_records") && strings.Contains(sql, "count(*)"):
			admission.Add(1)
		case strings.Contains(sql, "left join issue_attribute_records"):
			headers.Add(1)
		}
	})
	if err := view.RunProjectProgressJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	p := documentPointStoredProject(t, f, issue.Project.ID)
	if len(p.ProgressHistory) == 0 || !p.ProgressHistory[0].Date.Equal(utcDay(issue.CreatedAt)) {
		t.Fatal("history does not start on the first issue day")
	}
	if minimum.Load() != 0 || admission.Load() != 1 || headers.Load() != 1 {
		t.Fatalf("project scans: minimum=%d admission=%d headers=%d", minimum.Load(), admission.Load(), headers.Load())
	}
}
