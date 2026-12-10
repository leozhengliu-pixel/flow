package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// TestTeamGroupPageTimings times the first page of one status group of a
// team's nested Issues list sorted by priority, the browser's team list read,
// on a workspace shaped like the scale-250 browser fixture: one team holding
// FLOW_TEAM_GROUP_PAGE_ISSUES issues in one status, 400 more teams, and a
// member who sees every team. SQLite by default; MySQL or Postgres with
// FLOW_TEST_DATABASE_DRIVER / FLOW_TEST_DATABASE_URL.
func TestTeamGroupPageTimings(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("FLOW_TEAM_GROUP_PAGE_ISSUES"))
	if n <= 0 {
		t.Skip("set FLOW_TEAM_GROUP_PAGE_ISSUES to time team group pages")
	}
	ctx := context.Background()
	driver, databaseURL := os.Getenv("FLOW_TEST_DATABASE_DRIVER"), os.Getenv("FLOW_TEST_DATABASE_URL")
	var repository *SQLiteStore
	var err error
	if driver == "" {
		driver = "sqlite"
		repository, err = OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	} else {
		repository, err = OpenDatabase(DatabaseConfig{Driver: driver, URL: databaseURL, MaxOpenConns: 4, MaxIdleConns: 2})
	}
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	const workspace = "team-group-page-timings"
	_ = repository.DeleteWorkspace(ctx, workspace)
	data, err := repository.CreateWorkspace(ctx, "Team group page timings", workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	defer repository.DeleteWorkspace(ctx, workspace)
	team, state := data.Teams[0], data.States[0]
	if err := repository.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "timings fixture"), "teams", "teamSettings"), workspace, "timings.teams", "", nil, func(data *domain.Bootstrap) error {
		for i := range 400 {
			id := fmt.Sprintf("tgp-team-%04d", i)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("T%04d", i), Name: id})
			data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "public"}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	started := time.Now()
	for start := 1; start <= n; start += 1000 {
		batch := []domain.Issue{}
		for i := start; i < min(start+1000, n+1); i++ {
			batch = append(batch, domain.Issue{ID: fmt.Sprintf("tgp-issue-%05d", i), Identifier: fmt.Sprintf("%s-%d", team.Key, i), Number: i,
				Title: fmt.Sprintf("Scale Issue %05d", i), Description: strings.Repeat("Issue body. ", 20), Team: team, State: state,
				Creator: data.Viewer, Assignee: &data.Viewer, Project: &domain.ProjectSummary{ID: fmt.Sprintf("tgp-project-%04d", i%3600)},
				Version: 1, CreatedAt: now, UpdatedAt: now})
		}
		if err := repository.ImportIssues(ctx, workspace, batch); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%s: imported %d issues in %s", driver, n, time.Since(started).Round(time.Millisecond))
	visible := []string{team.ID}
	for i := range 400 {
		visible = append(visible, fmt.Sprintf("tgp-team-%04d", i))
	}
	member := &IssueRecordAccess{UserID: data.Viewer.ID, WorkspaceID: data.Workspace.ID, VisibleTeamIDs: visible}
	group := state.ID
	page := func(access *IssueRecordAccess, sort string) IssueRecordQuery {
		return IssueRecordQuery{Workspace: workspace, Access: access, TeamIDs: []string{team.ID}, Archived: "false", GroupBy: "status",
			GroupValue: &group, Sort: sort, Direction: "asc", Nested: true, Limit: 100, Summary: true}
	}
	explainPlan := func(statement string, args []any) string {
		explain := map[string]string{"sqlite": "EXPLAIN QUERY PLAN ", "mysql": "EXPLAIN ANALYZE ", "postgres": "EXPLAIN (ANALYZE, BUFFERS) "}[driver]
		rows, err := repository.db.QueryContext(ctx, explain+statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		plan := []string{}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]sql.RawBytes, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, string(values[len(values)-1]))
		}
		return strings.Join(plan, "\n")
	}
	views := []struct {
		name  string
		query IssueRecordQuery
	}{
		{"member, priority", page(member, "priority")},
		{"member, manual", page(member, "sortOrder")},
		{"admin, priority", page(nil, "priority")},
	}
	measure := func(phase string) {
		lines := []string{fmt.Sprintf("%s, %d issues, %s, first page of one status group, uncached:", driver, n, phase), "| view | p50 ms | p95 ms | max ms | rows |", "|---|---:|---:|---:|---:|"}
		for _, view := range views {
			samples := []time.Duration{}
			rows := 0
			for i := 0; i < 10; i++ {
				start := time.Now()
				result, err := repository.queryIssueRecordsSQL(ctx, view.query)
				if err != nil {
					t.Fatal(err)
				}
				samples = append(samples, time.Since(start))
				rows = len(result.Items)
				if samples[0] > 5*time.Second && i >= 2 {
					break
				}
			}
			slices.Sort(samples)
			ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
			lines = append(lines, fmt.Sprintf("| %s | %.1f | %.1f | %.1f | %d |", view.name, ms(samples[len(samples)/2]), ms(samples[min(len(samples)-1, len(samples)*95/100)]), ms(samples[len(samples)-1]), rows))
		}
		t.Log(strings.Join(lines, "\n"))
		if os.Getenv("FLOW_TEAM_GROUP_PAGE_EXPLAIN") != "" {
			for _, view := range views {
				result, err := repository.queryIssueRecordsSQL(ctx, view.query)
				if err != nil {
					t.Fatal(err)
				}
				statement, args, err := repository.issueNestedDescendantsSQL(view.query, result.Items, "i.sort_order ASC,i.id ASC", "COALESCE(i.list_data,i.data)", "''")
				if err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				t.Logf("plan of the descendants of the %s page, %s:\n%s\n(%s)", view.name, phase, explainPlan(statement, args), time.Since(started).Round(time.Millisecond))
			}
		}
	}
	measure("after the import")
	analyze := map[string]string{"sqlite": "ANALYZE", "mysql": "ANALYZE TABLE issue_records", "postgres": "ANALYZE issue_records"}[driver]
	if rows, err := repository.db.QueryContext(ctx, analyze); err != nil {
		t.Fatal(err)
	} else {
		rows.Close()
	}
	measure("after ANALYZE")
}
