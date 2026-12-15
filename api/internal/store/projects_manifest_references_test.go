package store

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A projects manifest past its header budget keeps every project the other
// collections reference, in workspace order, on both the resident and the
// bounded read, instead of refusing with the snapshot ceiling.
func TestProjectsManifestReferencedProjects(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, prefix := f.data.Workspace.URLKey, idgen.New("manifest-refs-")
	const projectsLimit = (projectsManifestMaxWork - snapshotFixedWork) / 2 / snapshotHeaderBaseWork
	id := func(i int) string { return fmt.Sprintf("%sproject-%05d", prefix, i) }
	var team string
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "manifest fixture"), workspace, "projects_manifest.references_seed", "", nil, func(data *domain.Bootstrap) error {
		team = data.Teams[0].ID
		data.Projects = make([]domain.Project, 0, projectsLimit+20)
		for i := range projectsLimit + 20 {
			data.Projects = append(data.Projects, domain.Project{ID: id(i), SlugID: id(i), Name: fmt.Sprintf("Project %05d", i), TeamIDs: []string{team}, Status: data.ProjectStatuses[0]})
		}
		viewer := data.Viewer.ID
		data.Favorites = append(data.Favorites, domain.Favorite{ID: prefix + "favorite", UserID: viewer, ResourceType: "project", ResourceID: id(3)})
		data.Subscriptions = append(data.Subscriptions, domain.Subscription{ID: prefix + "subscription", UserID: viewer, ResourceType: "project", ResourceID: id(1)})
		data.SavedViews = append(data.SavedViews, domain.SavedView{ID: prefix + "view", Name: "Project view", Resource: "issues", View: "list", Scope: "personal", OwnerID: viewer, ProjectID: id(7)})
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: prefix + "initiative", Name: "Initiative", ProjectIDs: []string{id(12), prefix + "missing"}})
		data.Documents = append(data.Documents, domain.Document{ID: prefix + "document", SlugID: prefix + "document", Title: "Document", ProjectIDs: []string{id(20)}})
		data.Releases = append(data.Releases, domain.Release{ID: prefix + "release", Name: "Release", ProjectIDs: []string{id(projectsLimit + 10)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReplaceTeamDefaultFavorites(t.Context(), workspace, team, []domain.TeamDefaultFavorite{{ResourceType: "project", ResourceID: id(15)}}); err != nil {
		t.Fatal(err)
	}
	want := []string{id(1), id(3), id(7), id(12), id(15), id(20), id(projectsLimit + 10)}
	projectIDs := func(projects []domain.Project) []string {
		ids := make([]string, 0, len(projects))
		for _, project := range projects {
			ids = append(ids, project.ID)
		}
		return ids
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	for _, unfiltered := range []bool{true, false} {
		resident, err := f.coldReceiver().ReadProjectsManifestSnapshot(t.Context(), workspace, f.data.Viewer.ID, unfiltered)
		if err != nil {
			t.Fatal("resident manifest refused a large directory", unfiltered, err)
		}
		if got := projectIDs(resident.Data.Projects); !slices.Equal(got, want) {
			t.Fatalf("resident manifest projects = %v, want %v", got, want)
		}
		if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
			t.Fatal(err)
		}
		read, err := view.beginSnapshotRead(t.Context(), workspace, f.data.Viewer.ID, unfiltered, true)
		if err != nil {
			t.Fatal("bounded manifest refused a large directory", unfiltered, err)
		}
		if got := projectIDs(read.Snapshot.Data.Projects); !slices.Equal(got, want) {
			t.Fatalf("bounded manifest projects = %v, want %v", got, want)
		}
		if !reflect.DeepEqual(read.Snapshot.Data.Projects, resident.Data.Projects) {
			t.Fatal("bounded and resident manifest headers differ")
		}
		if read.work > projectsManifestMaxWork {
			t.Fatal("referenced headers exceeded the manifest budget", read.work)
		}
		read.Close()
		if view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("referenced headers leaked work")
		}
	}
}
