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
			typedPair := false
			if f.dialect == "sqlite" && strings.Contains(query, "record_key IN (?,?)") && len(args) == 3 {
				textKey, text := args[1].(string)
				blobKey, blob := args[2].([]byte)
				typedPair = text && blob && textKey == string(blobKey)
			}
			if len(args) < 2 || !strings.Contains(query, "record_key=") && !typedPair {
				t.Errorf("expected a project key lookup: %s", query)
				return
			}
			if len(args) > 3 && args[1] == "projects" {
				if strings.Count(query, "record_key=") != len(args)-2 {
					t.Fatalf("expected one key predicate per reference: %s", query)
				}
				for _, arg := range args[2:] {
					keys = append(keys, captureString(arg))
				}
				return
			}
			keys = append(keys, captureString(args[len(args)-1]))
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

func TestProjectDetailSnapshotSelection(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "project selection fixture"), ws, "test.selection", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects,
			domain.Project{ID: "former", PreviousSlugIDs: []string{"teamless"}, TeamIDs: []string{team}},
			domain.Project{ID: "teamless"},
			domain.Project{ID: "earlier", SlugID: "later", TeamIDs: []string{team}},
			domain.Project{ID: "later", TeamIDs: []string{team}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	key := &domain.APIKey{ID: "limited", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{team}}
	t.Run("selected team", func(t *testing.T) {
		if got := snapshotProject(t, f, view, key, "teamless"); got.ID != "former" {
			t.Fatalf("selected %q instead of former slug", got.ID)
		}
	})
	t.Run("installation after stamp", func(t *testing.T) {
		residency := view.metadataResidency
		residency.mu.Lock()
		source := residency.logical[ws]
		delete(residency.logical, ws)
		residency.mu.Unlock()
		snapshot, err := view.BeginIssueReadSnapshot(t.Context(), ws)
		residency.mu.Lock()
		residency.logical[ws] = source
		residency.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		defer snapshot.Close()
		read, _, err := view.PrepareProjectRead(snapshot.Context(), ws, f.data.Viewer.ID, nil, "earlier")
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if read.source != nil || !read.Allowed || len(read.Data.Projects) != 1 || read.Data.Projects[0].ID != "earlier" {
			t.Fatal("detail must use SQL when the source arrived after the snapshot")
		}
	})
	t.Run("partial index", func(t *testing.T) {
		source, err := view.retainMetadataLogicalSource(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		field, _, _ := metadataLogicalField("projects")
		storage := source.fields[field].source
		whole := storage.documentProjects
		if whole == nil || len(whole.slugs["later"]) != 1 {
			t.Fatal("missing earlier slug fixture")
		}
		partial := &documentProjectIndex{frame: whole.frame, present: true, recordIDs: true, projects: map[string][]int{}, slugs: map[string][]int{}}
		for _, row := range whole.rows {
			if row.id != "earlier" {
				partial.projects[row.id] = []int{len(partial.rows)}
				partial.rows = append(partial.rows, row)
			}
		}
		storage.documentProjects = partial
		defer func() { storage.documentProjects = whole }()
		if got := snapshotProject(t, f, view, nil, "later"); got.ID != "earlier" {
			t.Fatalf("partial index selected %q", got.ID)
		}
	})
}

func snapshotProject(t *testing.T, f scaleFixture, view *SQLiteStore, key *domain.APIKey, ref string) domain.Project {
	t.Helper()
	ws := f.data.Workspace.URLKey
	snapshot, err := view.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	read, _, err := view.PrepareProjectRead(snapshot.Context(), ws, f.data.Viewer.ID, key, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if !read.Allowed || len(read.Data.Projects) != 1 {
		t.Fatalf("no visible project for %q", ref)
	}
	return read.Data.Projects[0]
}

func TestProjectDetailSnapshotImported(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	view := documentPointView(t, f)
	tx := projectFixtureTx(t, f)
	var status domain.ProjectStatus
	if err := tx.QueryRowContext(t.Context(), "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projectStatuses' ORDER BY collection_order,record_key LIMIT 1 OFFSET 2", ws).Scan(&status.ID); err != nil {
		t.Fatal(err)
	}
	journalScalePut(t, tx, ws, "projectStatuses", status.ID, status)
	journalScalePut(t, tx, ws, "projects", "stored", domain.Project{ID: "logical", TeamIDs: []string{team}})
	journalScalePut(t, tx, ws, "projects", "logical", domain.Project{ID: "different", TeamIDs: []string{"absent"}})
	journalScalePut(t, tx, ws, "projects", "old-key", domain.Project{ID: "missing", TeamIDs: []string{team}})
	journalScalePut(t, tx, ws, "projects", "imported", domain.Project{ID: "imported", TeamIDs: []string{team}, DependencyIDs: []string{"logical", "missing"}, Status: status})
	if f.dialect == "sqlite" {
		// Rows with a binary key predate the journal, whose triggers refuse them.
		dropHistoricalSQLiteMetadataTriggers(t, tx)
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'projects',?,3,?)`, ws, []byte("binary"), `{"id":"binary","name":"Binary"}`); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := snapshotProject(t, f, view, nil, "imported")
	if !slices.Equal(got.DependencyIDs, []string{"logical", "missing"}) {
		t.Errorf("dependency IDs %v", got.DependencyIDs)
	}
	if got.Status.ID != status.ID || got.Status.Position != 2 {
		t.Errorf("status %q position %v", got.Status.ID, got.Status.Position)
	}
	if f.dialect == "sqlite" && snapshotProject(t, f, view, nil, "binary").Name != "Binary" {
		t.Error("missing binary key project")
	}
}
