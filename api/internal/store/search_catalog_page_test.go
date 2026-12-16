package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A broad term matches most catalog shells. The page that picks keys and sort
// values must filter and order by the catalog's own columns: extracting
// updatedAt and archivedAt from each matched summary parsed every hit's JSON
// several times per 64-row page (seconds per search on PostgreSQL).
func TestMetadataSearchCatalogPagesReadNoSummaryJSON(t *testing.T) {
	repo := openSearchOrderRepo(t)
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	workspace := data.Workspace.URLKey
	t.Cleanup(func() {
		for _, table := range []string{"workspace_metadata_records", "metadata_catalog", "metadata_search_documents"} {
			_, _ = repo.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_key=? AND field='projects' AND record_key LIKE 'catpage-%'`, workspace)
		}
	})
	type project struct{ id, updated string }
	var want []project
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 150 {
		id := fmt.Sprintf("catpage-%03d", (i*37)%150)
		updated := base.Add(time.Duration(i%40) * time.Minute).Format(time.RFC3339)
		value := map[string]any{"id": id, "name": "catalogneedle " + id, "teamIds": []string{data.Teams[0].ID}, "createdAt": base.Format(time.RFC3339), "updatedAt": updated}
		if i%10 == 0 {
			value["archivedAt"] = updated
		} else {
			want = append(want, project{id, updated})
		}
		insertSearchMetadata(t, repo, workspace, "projects", id, value)
	}
	if err := repo.CompleteMetadataCatalogForTesting(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, access, err := repo.IssueQueryAccess(ctx, workspace, data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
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
	if len(pages) < 2 && !(repo.dialect == "mysql" && len(pages) == 1) {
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
	for _, marker := range []string{") p JOIN", ") SELECT p.record_key"} {
		if i := strings.Index(statement, marker); i > start && i < end {
			end = i
		}
	}
	if start < 0 || end == len(statement) {
		return "", false
	}
	return statement[start:end], true
}
