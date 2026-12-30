package store

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Startup rebuilds both MySQL search indexes once when their restore
// migrations are pending, even if the document text is already correct.
func TestStartupRestoresLostFullTextEntries(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip("the restore rebuilds MySQL FULLTEXT indexes only")
	}
	ctx, workspace, prefix := t.Context(), f.data.Workspace.URLKey, idgen.New("sw469-")
	at := time.Date(2026, 11, 18, 1, 2, 3, 0, time.UTC)
	var issues []domain.Issue
	var issueIDs, projectIDs []string
	for i := range 12 {
		issues = append(issues, domain.Issue{
			ID: fmt.Sprintf("%s%02d", prefix, i), Identifier: fmt.Sprintf("SWR-%d", 6000+i), Number: 6000 + i, Version: 1,
			Title: fmt.Sprintf("Kestrel02 Falcon02 note%04d", i), Team: f.data.Teams[0],
			State: domain.WorkflowState{ID: "state_backlog", Name: "Backlog", Type: "backlog"}, Creator: f.data.Viewer,
			CreatedAt: at, UpdatedAt: at.Add(time.Duration(i) * time.Second),
		})
		issueIDs = append(issueIDs, issues[i].ID)
	}
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "search restore fixture"), "projects"), workspace, "scale_p21_sw469.search", "", nil, func(data *domain.Bootstrap) error {
		for i := range 12 {
			id := fmt.Sprintf("%sp%02d", prefix, i)
			projectIDs = append(projectIDs, id)
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: fmt.Sprintf("Kestrel02 Falcon02 plan%04d", i)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	foundIssues := func(term string) []string {
		t.Helper()
		var ids []string
		if err := f.SearchIssueCandidateTerms(ctx, IssueRecordQuery{Workspace: workspace, Archived: "all"}, []string{term}, nil, 100, func(issue domain.Issue) error {
			ids = append(ids, issue.ID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		return ids
	}
	foundProjects := func(term string) []string {
		t.Helper()
		selection, values := f.metadataTermSelection(term)
		rows, err := f.db.QueryContext(ctx, selection, append([]any{workspace, "projects"}, values...)...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(id, prefix) {
				ids = append(ids, id)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		return ids
	}
	check := func(stage, term string, wantIssues, wantProjects []string) {
		t.Helper()
		issues, projects := foundIssues(term), foundProjects(term)
		if !slices.Equal(issues, wantIssues) || !slices.Equal(projects, wantProjects) {
			t.Fatalf("%s: %q found issues %v and projects %v, want %v and %v", stage, term, issues, projects, wantIssues, wantProjects)
		}
	}
	// A multi-row upsert can leave every entry searchable on some MySQL
	// builds. Use the whole-word parser under the same index names instead.
	// The documents still match the word, but only ngram finds its substring.
	useWordIndexes := func() {
		t.Helper()
		for _, statement := range []string{
			"DROP INDEX issue_search_fulltext ON issue_search_documents",
			"CREATE FULLTEXT INDEX issue_search_fulltext ON issue_search_documents(content)",
			"DROP INDEX metadata_search_fulltext ON metadata_search_documents",
			"CREATE FULLTEXT INDEX metadata_search_fulltext ON metadata_search_documents(content)",
		} {
			if _, err := f.db.ExecContext(ctx, statement); err != nil {
				t.Fatal(statement, err)
			}
		}
		check("whole word", "Kestrel02", issueIDs, projectIDs)
		check("missing substring", "estrel02", nil, nil)
	}
	start := func() {
		t.Helper()
		// Recording the rebuild must work even when the DDL uses the pool's only connection.
		repo, err := OpenDatabase(DatabaseConfig{Driver: "mysql", URL: os.Getenv("FLOW_TEST_DATABASE_URL"), MaxOpenConns: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
	}
	recorded := func() int {
		t.Helper()
		var count int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version IN (?,?)`, issueSearchRestoreMigrationVersion, metadataSearchRestoreMigrationVersion).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	forgetRestore := func() {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version IN (?,?)`, issueSearchRestoreMigrationVersion, metadataSearchRestoreMigrationVersion); err != nil {
			t.Fatal(err)
		}
	}
	check("written", "Kestrel02", issueIDs, projectIDs)
	check("written", "estrel02", issueIDs, projectIDs)
	// Leave the shared database with its normal ngram indexes.
	defer func() {
		forgetRestore()
		start()
	}()
	useWordIndexes()
	forgetRestore()
	start()
	if count := recorded(); count != 2 {
		t.Fatalf("startup recorded %d of 2 restore rebuilds", count)
	}
	check("restored by startup", "Kestrel02", issueIDs, projectIDs)
	check("restored by startup", "estrel02", issueIDs, projectIDs)
	// With both versions recorded, the next startup must leave these indexes alone.
	useWordIndexes()
	start()
	if count := recorded(); count != 2 {
		t.Fatalf("second startup left %d restore records", count)
	}
	check("second startup", "Kestrel02", issueIDs, projectIDs)
	check("second startup", "estrel02", nil, nil)
}
