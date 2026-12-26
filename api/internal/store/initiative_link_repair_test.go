package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Only a link that the project names is completed. i1 names p3, which does not
// name it: that is how a removal stored on the project alone looks.
func TestCompleteInitiativeLinks(t *testing.T) {
	fixture := func() domain.Bootstrap {
		return domain.Bootstrap{
			Projects: []domain.Project{
				{ID: "p1", Initiatives: []string{"i1", "gone"}},
				{ID: "p2", Initiatives: []string{"i2", "i1"}},
				{ID: "p3"},
			},
			Initiatives: []domain.Initiative{
				{ID: "i1", ProjectIDs: []string{"p3"}},
				{ID: "i2", ProjectIDs: []string{"p2", "deleted"}},
			},
		}
	}
	check := func(t *testing.T, data domain.Bootstrap, projects, initiatives [][]string) {
		t.Helper()
		for i, want := range projects {
			if got := data.Projects[i].Initiatives; !slices.Equal(got, want) {
				t.Errorf("%s names %v, want %v", data.Projects[i].ID, got, want)
			}
		}
		for i, want := range initiatives {
			if got := data.Initiatives[i].ProjectIDs; !slices.Equal(got, want) {
				t.Errorf("%s names %v, want %v", data.Initiatives[i].ID, got, want)
			}
		}
	}
	projects := [][]string{{"i1", "gone"}, {"i2", "i1"}, nil}
	initiatives := [][]string{{"p3", "p1", "p2"}, {"p2", "deleted"}}
	t.Run("all", func(t *testing.T) {
		data := fixture()
		if got := CompleteInitiativeLinks(&data, 0, nil); got != 2 {
			t.Errorf("completed %d links, want 2", got)
		}
		check(t, data, projects, initiatives)
		if got := CompleteInitiativeLinks(&data, 0, nil); got != 0 {
			t.Errorf("a second pass completed %d links", got)
		}
	})
	t.Run("limited", func(t *testing.T) {
		data := fixture()
		for pass, want := range []int{1, 1, 0} {
			if got := CompleteInitiativeLinks(&data, 1, nil); got != want {
				t.Errorf("pass %d completed %d links, want %d", pass, got, want)
			}
		}
		check(t, data, projects, initiatives)
	})
	t.Run("selected", func(t *testing.T) {
		data := fixture()
		if got := CompleteInitiativeLinks(&data, 0, func(project, _ string) bool { return project == "p2" }); got != 1 {
			t.Errorf("completed %d links, want 1", got)
		}
		check(t, data, projects, [][]string{{"p3", "p2"}, {"p2", "deleted"}})
	})
	t.Run("shared lists stay unchanged", func(t *testing.T) {
		data := fixture()
		shared := append(make([]string, 0, 8), "p3")
		data.Initiatives[0].ProjectIDs = shared
		CompleteInitiativeLinks(&data, 0, nil)
		if extended := shared[:2]; extended[1] != "" {
			t.Errorf("the repair wrote %q into a shared list", extended[1])
		}
	})
}

// A link that only the project holds is completed on the initiative, once, and
// again when a server of an earlier version stores another one. A removal such
// a server stored on the project alone stays a removal.
func TestInitiativeLinkRepair(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	const byProject, byInitiative, later, removed = "link-by-project", "link-by-initiative", "link-later", "link-removed"
	write := func(event string, edit func(*domain.Bootstrap)) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, event, "", nil, func(data *domain.Bootstrap) error {
			edit(data)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	write("scale.initiative_link_seed", func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects,
			domain.Project{ID: "link-project", Name: "Linked", Initiatives: []string{byProject, "link-gone"}},
			domain.Project{ID: "link-other", Name: "Other", Initiatives: []string{removed}})
		data.Initiatives = append(data.Initiatives,
			domain.Initiative{ID: byProject, Name: "Named by the project", ProjectIDs: []string{}},
			domain.Initiative{ID: byInitiative, Name: "Names the project", ProjectIDs: []string{"link-project", "link-deleted"}},
			domain.Initiative{ID: later, Name: "Linked later", ProjectIDs: []string{}},
			domain.Initiative{ID: removed, Name: "Removed later", ProjectIDs: []string{"link-other"}})
	})
	epoch := func() string {
		t.Helper()
		value, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	repair := func() {
		t.Helper()
		if err := f.RepairInitiativeLinks(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// The stored rows decide, not the loaded workspace.
	check := func(when string, projects, initiatives map[string][]string) {
		t.Helper()
		for _, side := range []struct {
			field, list string
			want        map[string][]string
		}{{"projects", "initiatives", projects}, {"initiatives", "projectIds", initiatives}} {
			stored, err := f.storedInitiativeLinkLists(t.Context(), workspace, side.field, side.list)
			if err != nil {
				t.Fatal(err)
			}
			for id, want := range side.want {
				if got := slices.Sorted(slices.Values(stored[id])); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
					t.Errorf("%s: %s names %v, want %v", when, id, got, want)
				}
			}
		}
	}

	if pending, err := f.pendingInitiativeLinks(t.Context(), workspace); err != nil || pending != 1 {
		t.Fatalf("found %d links to complete (%v), want 1", pending, err)
	}
	before := epoch()
	repair()
	check("first run",
		map[string][]string{"link-project": {byProject, "link-gone"}, "link-other": {removed}},
		map[string][]string{byProject: {"link-project"}, byInitiative: {"link-project", "link-deleted"}, later: {}, removed: {"link-other"}})
	if epoch() == before {
		t.Error("the repair changed who may open an initiative without moving the policy epoch")
	}

	before, head := epoch(), scaleHead(t, f)
	repair()
	if epoch() != before || scaleHead(t, f) != head {
		t.Error("a repeated run wrote again")
	}

	// Earlier versions write a project's list without the initiative's.
	oldEdit := func(initiatives ...string) {
		t.Helper()
		write("scale.initiative_link_old_write", func(data *domain.Bootstrap) {
			for i := range data.Projects {
				if data.Projects[i].ID == "link-other" {
					data.Projects[i].Initiatives = initiatives
				}
			}
		})
	}
	oldEdit()
	head = scaleHead(t, f)
	repair()
	check("after an old removal",
		map[string][]string{"link-other": {}},
		map[string][]string{removed: {"link-other"}})
	if scaleHead(t, f) != head {
		t.Error("the repair wrote after an old removal")
	}

	// The same pass completes a new link and leaves the removal alone.
	oldEdit(later)
	repair()
	check("after an old link",
		map[string][]string{"link-other": {later}},
		map[string][]string{byProject: {"link-project"}, later: {"link-other"}, removed: {"link-other"}})
}

// The repair changes only the initiative. A removal that commits on the project
// after the repair read its records counts: the link stays removed.
func TestInitiativeLinkRepairConcurrentRemoval(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	if f.dialect == "sqlite" {
		t.Skip("a SQLite write excludes every other one from its start")
	}
	workspace := f.data.Workspace.URLKey
	const project, initiative = "link-project", "link-initiative"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale.initiative_link_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Linked", Initiatives: []string{initiative}})
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: initiative, Name: "Not named back", ProjectIDs: []string{}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	removed := false
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if removed || !strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND") || !strings.Contains(query, "FOR UPDATE") {
			return
		}
		removed = true
		if err := peer.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale.initiative_link_old_write", "", nil, func(data *domain.Bootstrap) error {
			for i := range data.Projects {
				if data.Projects[i].ID == project {
					data.Projects[i].Initiatives = nil
				}
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	})
	if err := f.RepairInitiativeLinks(ctx); err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("the repair locked no record")
	}
	for _, side := range [][3]string{{"projects", "initiatives", project}, {"initiatives", "projectIds", initiative}} {
		stored, err := f.storedInitiativeLinkLists(t.Context(), workspace, side[0], side[1])
		if err != nil {
			t.Fatal(err)
		}
		if len(stored[side[2]]) != 0 {
			t.Errorf("%s names %v after the removal", side[2], stored[side[2]])
		}
	}
}

// The refresh after a conflict takes a limited number of records, so a project
// that lost many links counts once.
func TestInitiativeLinkConflictNamesProjectsOnce(t *testing.T) {
	basis := &initiativeLinkBasis{}
	for i := range MetadataRecordBatchMaxKeys + 1 {
		basis.links = append(basis.links, initiativeLink{"many", fmt.Sprintf("initiative-%d", i)})
	}
	basis.links = append(basis.links, initiativeLink{"kept", "initiative-0"}, initiativeLink{"gone", "initiative-0"})
	err := basis.check([]domain.Project{{ID: "many"}, {ID: "kept", Initiatives: []string{"initiative-0"}}})
	var conflict *metadataConflictError
	if !errors.As(err, &conflict) || !slices.Equal(conflict.keys, []metadataRecordKey{{"projects", "many"}, {"projects", "gone"}}) {
		t.Fatalf("conflict = %+v (%v)", conflict, err)
	}
}
