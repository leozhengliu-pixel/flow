package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueMigrationProjectDeletion(t *testing.T) {
	f, p := projectIssueFixture(t)
	ws := p.data.Workspace.URLKey
	var checked []string
	var create func()
	var retired bool
	var lateID string
	var attempts, detachedOn int
	ctx := WithSQLStatementArgsObserverForTesting(WithColdWork(t.Context(), "workspace fixture"), func(q string, args []any) {
		if strings.Contains(q, "FROM issue_records i WHERE i.workspace_key=? AND i.project_id IN") {
			retired = true
		}
		// Commit a session creation after the rollback checked its loaded
		// issues and before it locks the collection for replacement.
		if retired && create != nil && strings.HasPrefix(q, "SELECT id FROM issue_records") && strings.HasSuffix(q, " FOR UPDATE") {
			create()
			create = nil
		}
		if strings.HasPrefix(q, "SELECT 1 FROM issue_records WHERE workspace_key=? AND project_id=? LIMIT 1") {
			checked = append(checked, args[1].(string))
		}
	})
	rollback := func(ids ...string) error {
		return f.MutateWorkspace(ctx, ws, "migration.rolled_back", "migration", nil, func(data *domain.Bootstrap) error {
			attempts++
			if attempts == 2 {
				if !slices.Contains(checked, summaryProjectID) {
					t.Fatalf("first attempt missed the late issue's project: %v", checked)
				}
				checked = nil
			}
			data.Projects = slices.DeleteFunc(data.Projects, func(project domain.Project) bool { return slices.Contains(ids, project.ID) })
			for i := range data.Issues {
				issue := &data.Issues[i]
				if issue.Project != nil && slices.Contains(ids, issue.Project.ID) {
					if issue.ID == lateID && issue.Project.ID == summaryProjectID {
						detachedOn = attempts
					}
					issue.Project, issue.ProjectMilestoneID = nil, nil
				}
			}
			return nil
		})
	}
	if err := rollback(); err != nil || len(checked) != 0 {
		t.Fatalf("no projects removed: checks=%v err=%v", checked, err)
	}
	if err := p.store.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "sqlite" {
		if err := rollback("ci-project-02"); err != nil {
			t.Fatal(err)
		}
		return
	}
	bound, cancel := context.WithTimeout(p.bind(t), 15*time.Second)
	defer cancel()
	attempts = 0
	create = func() {
		n, err := p.create(bound, projectIssueCallback)
		if err != nil {
			t.Fatal(err)
		}
		lateID = fmt.Sprintf("issue_%d", n)
	}
	err := rollback("ci-project-02", summaryProjectID)
	if create != nil {
		t.Fatalf("session creation barrier not reached: %v", err)
	}
	if err != nil || attempts != 2 || detachedOn != 2 || !slices.Contains(checked, summaryProjectID) || !slices.Contains(checked, "ci-project-02") {
		t.Fatalf("rollback attempts=%d detached on=%d checks=%v err=%v", attempts, detachedOn, checked, err)
	}
	var projectID string
	if err := f.db.QueryRowContext(t.Context(), "SELECT project_id FROM issue_records WHERE workspace_key=? AND id=?", ws, lateID).Scan(&projectID); err != nil || projectID != "" {
		t.Fatalf("late issue project=%q err=%v", projectID, err)
	}
	var remaining int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key IN (?,?)", ws, "ci-project-02", summaryProjectID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("remaining projects=%d err=%v", remaining, err)
	}
}
