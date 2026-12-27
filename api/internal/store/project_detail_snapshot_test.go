package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectDetailSnapshotByID(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	ctx := t.Context()
	const id = "project_selected"
	if err := f.MutateWorkspace(WithColdWork(ctx, "project detail fixture"), ws, "test.detail", "", nil, func(data *domain.Bootstrap) error {
		for i := range 2500 {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("project_item%d", i), TeamIDs: []string{team}})
		}
		data.Projects = append(data.Projects, domain.Project{
			ID: id, TeamIDs: []string{team}, DependencyIDs: []string{"project_item1", "project_item2"},
			Resources:  []domain.ProjectResource{{ID: "link", Type: "link", URL: "https://example.test"}},
			Milestones: []domain.ProjectMilestone{{ID: "milestone", Name: "Release"}}, Customers: []string{"customer"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.BackfillMetadataCatalog(ctx, ws, "projects"); err != nil {
		t.Fatal(err)
	}
	if err := f.ResetMetadataCatalogBackfill(ctx, ws, "projects"); err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	var keys []string
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if !strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=") {
			return
		}
		if strings.Contains(query, "field='projects'") || len(args) >= 2 && args[1] == "projects" {
			if len(args) < 2 || !strings.Contains(query, "record_key=") {
				t.Errorf("expected a project key lookup: %s", query)
				return
			}
			keys = append(keys, fmt.Sprint(args[len(args)-1]))
		}
	})
	snapshot, err := view.BeginIssueReadSnapshot(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	read, _, err := view.PrepareProjectRead(snapshot.Context(), ws, f.data.Viewer.ID, nil, id)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if !read.Allowed || len(read.Data.Projects) != 1 {
		t.Fatal("expected one visible detail")
	}
	got := read.Data.Projects[0]
	if got.ID != id || !slices.Equal(got.DependencyIDs, []string{"project_item1", "project_item2"}) ||
		len(got.Resources) != 1 || got.Resources[0].ID != "link" || len(got.Milestones) != 1 || got.Milestones[0].ID != "milestone" || !slices.Equal(got.Customers, []string{"customer"}) {
		t.Fatal("incomplete project detail")
	}
	slices.Sort(keys)
	if unique := slices.Compact(keys); !slices.Equal(unique, []string{"project_item1", "project_item2", id}) {
		t.Fatalf("project keys read: %v", unique)
	}
}
