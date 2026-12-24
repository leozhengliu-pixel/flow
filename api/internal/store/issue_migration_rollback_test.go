package store

import (
	"context"
	"errors"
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
			data.Projects = slices.DeleteFunc(data.Projects, func(project domain.Project) bool { return slices.Contains(ids, project.ID) })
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
	create = func() {
		if _, err := p.create(bound, projectIssueCallback); err != nil {
			t.Fatal(err)
		}
	}
	err := rollback("ci-project-02", summaryProjectID)
	if create != nil {
		t.Fatalf("session creation barrier not reached: %v", err)
	}
	if !errors.Is(err, ErrConcurrentWrite) || !slices.Contains(checked, summaryProjectID) || !slices.Contains(checked, "ci-project-02") {
		t.Fatalf("rollback checks=%v err=%v", checked, err)
	}
	documentPointStoredProject(t, f, summaryProjectID)
}
