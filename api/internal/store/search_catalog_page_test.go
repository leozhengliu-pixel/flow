package store

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Network test databases may already contain unrelated accounts. Use the
// registered owner and team of this fixture and prepare only its workspace.
func searchCatalogPageReader(t *testing.T, f scaleFixture, projects []domain.Project) (*SQLiteStore, domain.Bootstrap, IssueRecordAccess) {
	t.Helper()
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "workspace fixture"), "projects"), workspace, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, projects...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ResetMetadataCatalogBackfill(ctx, workspace, "projects"); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
	if phase, omissions, found := scaleCatalogCheckpoint(t, f, workspace, "projects"); !found || phase != 2 || omissions != 0 {
		t.Fatalf("projects catalog incomplete: found=%v phase=%d omissions=%d", found, phase, omissions)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	policy, access, err := f.IssueQueryAccess(ctx, workspace, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if policy.Viewer.ID != f.data.Viewer.ID || policy.ViewerRole != "owner" || access.UserID != f.data.Viewer.ID ||
		access.WorkspaceID != f.data.Workspace.ID || !slices.Contains(access.VisibleTeamIDs, f.data.Teams[0].ID) {
		t.Fatalf("unexpected catalog reader: viewer=%q role=%q access=%+v", policy.Viewer.ID, policy.ViewerRole, access)
	}
	return view, policy, access
}

// A broad term matches most catalog shells. The page that picks keys and sort
// values must filter and order by the catalog's own columns: extracting
// updatedAt and archivedAt from each matched summary parsed every hit's JSON
// several times per 64-row page (seconds per search on PostgreSQL).
func TestMetadataSearchCatalogPagesReadNoSummaryJSON(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	var projects []domain.Project
	type project struct{ id, updated string }
	var want []project
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 150 {
		id := fmt.Sprintf("catpage-%03d", (i*37)%150)
		updated := base.Add(time.Duration(i%40) * time.Minute)
		item := domain.Project{ID: id, Name: "catalogneedle " + id, TeamIDs: []string{f.data.Teams[0].ID}, CreatedAt: base, UpdatedAt: updated}
		if i%10 == 0 {
			item.ArchivedAt = &updated
		} else {
			want = append(want, project{id, updated.Format(time.RFC3339)})
		}
		projects = append(projects, item)
	}
	view, policy, access := searchCatalogPageReader(t, f, projects)
	var mu sync.Mutex
	var pages []string
	observed := WithSQLStatementObserver(ctx, func(statement string) {
		if page, ok := searchCatalogPageSelection(statement); ok {
			mu.Lock()
			pages = append(pages, page)
			mu.Unlock()
		}
	})
	limit := 100
	got, err := view.SearchMetadata(observed, policy, SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{"catalogneedle"}, Limit: limit})
	if err != nil {
		t.Fatal(err)
	}
	// MySQL filters project teams in SQL and reads one page of up to 200.
	if len(pages) < 2 && !(f.dialect == "mysql" && len(pages) == 1) {
		t.Fatalf("observed %d catalog pages, want the keyset walk over the catalog", len(pages))
	}
	for _, page := range pages {
		if strings.Contains(page, "updatedAt") || strings.Contains(page, "archivedAt") {
			t.Fatalf("catalog page reads summary JSON per matched row:\n%s", page)
		}
	}
	slices.SortStableFunc(want, func(a, b project) int {
		if c := strings.Compare(b.updated, a.updated); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	var ids, wantIDs []string
	for _, item := range got.Projects {
		ids = append(ids, item.ID)
	}
	for _, item := range want[:limit] {
		wantIDs = append(wantIDs, item.id)
	}
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("catalog search order differs\n got %v\nwant %v", ids, wantIDs)
	}
}

// searchCatalogPageSelection returns the statement's page selection (keys
// and sort values of one page over the catalog), without the output columns.
func searchCatalogPageSelection(statement string) (string, bool) {
	if !strings.Contains(statement, "FROM metadata_catalog) matching_records") {
		return "", false
	}
	start := strings.Index(statement, "SELECT record_key,")
	end := len(statement)
	for _, marker := range []string{") p JOIN", ") p CROSS JOIN", ") SELECT p.record_key"} {
		if i := strings.Index(statement, marker); i > start && i < end {
			end = i
		}
	}
	if start < 0 || end == len(statement) {
		return "", false
	}
	return statement[start:end], true
}

// PostgreSQL must select each search page once. With low row estimates (a
// database without statistics) it ran the page's sort and LIMIT over every
// match again for each catalog row of the field, as the inner side of a
// nested loop: 0.7-2.9 s per 64-row page for a term matching 2,300 projects.
func TestMetadataSearchCatalogPageRunsOncePerPage(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "postgres" {
		t.Skip("PostgreSQL plan shape")
	}
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var projects []domain.Project
	for i := range 200 {
		id := fmt.Sprintf("catonce-%03d", i)
		projects = append(projects, domain.Project{ID: id, Name: "pageonceneedle " + id, TeamIDs: []string{f.data.Teams[0].ID}, CreatedAt: base, UpdatedAt: base.Add(time.Duration(i) * time.Minute)})
	}
	view, policy, access := searchCatalogPageReader(t, f, projects)
	type statement struct {
		text string
		args []any
	}
	var mu sync.Mutex
	var pages []statement
	observed := WithSQLStatementArgsObserverForTesting(ctx, func(text string, args []any) {
		if _, ok := searchCatalogPageSelection(text); ok {
			mu.Lock()
			pages = append(pages, statement{text, slices.Clone(args)})
			mu.Unlock()
		}
	})
	got, err := view.SearchMetadata(observed, policy, SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{"pageonceneedle"}, Limit: 150})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Projects) != 150 {
		t.Fatalf("got %d projects, want 150", len(got.Projects))
	}
	for i, item := range got.Projects {
		if want := projects[len(projects)-1-i].ID; item.ID != want {
			t.Fatalf("project %d: got %q, want %q", i, item.ID, want)
		}
	}
	if len(pages) < 2 {
		t.Fatalf("observed %d catalog pages", len(pages))
	}
	for _, page := range pages {
		var raw string
		if err := f.db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+page.text, page.args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plan []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plan); err != nil || len(plan) != 1 {
			t.Fatalf("plan %q: %v", raw, err)
		}
		var walk func(node map[string]any)
		walk = func(node map[string]any) {
			if _, sorted := node["Sort Key"]; sorted {
				if loops, _ := node["Actual Loops"].(float64); loops > 1 {
					t.Fatalf("page sort ran %v times for one page:\n%s", loops, raw)
				}
			}
			children, _ := node["Plans"].([]any)
			for _, child := range children {
				if child, ok := child.(map[string]any); ok {
					walk(child)
				}
			}
		}
		walk(plan[0].Plan)
	}
}
