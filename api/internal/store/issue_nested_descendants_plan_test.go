package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// TestIssueNestedDescendantsReadParentIndexFirstOnMySQL covers the nested
// list's descendant read on a workspace whose issues are all top-level, after
// ANALYZE. The statistics then give the parent index a single value, and
// MySQL used to read the team's issues by primary key once per page row and
// probe the parent index with each: 1.2 million rows and 5-10 s for one
// 100-row page of a 12,000-issue team. The recursive step must look up the
// children of each tree row through the parent index.
func TestIssueNestedDescendantsReadParentIndexFirstOnMySQL(t *testing.T) {
	driver, databaseURL := os.Getenv("FLOW_TEST_DATABASE_DRIVER"), os.Getenv("FLOW_TEST_DATABASE_URL")
	if driver != "mysql" {
		t.Skip("MySQL join order")
	}
	ctx := context.Background()
	repository, err := OpenDatabase(DatabaseConfig{Driver: driver, URL: databaseURL, MaxOpenConns: 4, MaxIdleConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	const workspace = "nested-descendants-plan"
	_ = repository.DeleteWorkspace(ctx, workspace)
	data, err := repository.CreateWorkspace(ctx, "Nested descendants plan", workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	defer repository.DeleteWorkspace(ctx, workspace)
	team, state, now := data.Teams[0], data.States[0], time.Now().UTC()
	issues := make([]domain.Issue, 3000)
	for i := range issues {
		issues[i] = domain.Issue{ID: fmt.Sprintf("ndp-issue-%05d", i), Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Number: i + 1,
			Title: "Nested descendants plan", Team: team, State: state, Creator: data.Viewer, SortOrder: float64(i), CreatedAt: now, UpdatedAt: now}
	}
	importNestedCountIssues(t, repository, workspace, issues)
	if _, err := repository.db.ExecContext(ctx, "ANALYZE TABLE issue_records"); err != nil {
		t.Fatal(err)
	}
	group := state.ID
	query := IssueRecordQuery{Workspace: workspace, TeamIDs: []string{team.ID}, Archived: "false", GroupBy: "status", GroupValue: &group,
		Sort: "priority", Nested: true, Limit: 100, Summary: true,
		Access: &IssueRecordAccess{UserID: data.Viewer.ID, WorkspaceID: data.Workspace.ID, VisibleTeamIDs: []string{team.ID}}}
	page, err := repository.queryIssueRecordsSQL(ctx, query)
	if err != nil || len(page.Items) != 100 {
		t.Fatalf("page: %d rows, %v", len(page.Items), err)
	}
	statement, args, err := repository.issueNestedDescendantsSQL(query, page.Items, "i.sort_order ASC,i.id ASC", "COALESCE(i.list_data,i.data)", "''")
	if err != nil {
		t.Fatal(err)
	}
	var plan string
	if err := repository.db.QueryRowContext(ctx, "EXPLAIN FORMAT=TREE "+statement, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "using issue_records_parent_idx (workspace_key='"+workspace+"', parent_id=t.id)") {
		t.Fatalf("the recursive step does not look up children by parent:\n%s", plan)
	}
}
