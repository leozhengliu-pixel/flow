package store

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"flow/api/internal/domain"
)

func residentRevisionPair(t *testing.T) (*SQLiteStore, *SQLiteStore, string) {
	t.Helper()
	pair := peerStoreSets(t)["sqlite"]
	workspace, _ := peerWorkspace(t, pair[0])
	for _, repo := range pair {
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
	}
	return pair[0], pair[1], workspace
}

func renameStoredProject(t *testing.T, repo *SQLiteStore, workspace, id, name string) {
	t.Helper()
	ctx := t.Context()
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var project map[string]any
	if err := json.Unmarshal(raw, &project); err != nil {
		t.Fatal(err)
	}
	project["name"] = name
	raw, err = json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?`, raw, workspace, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func copyProjectName(t *testing.T, repo *SQLiteStore, workspace, id string) string {
	t.Helper()
	data, ok := repo.WorkspaceMetadataFields(workspace, "projects")
	if !ok {
		t.Fatal("workspace missing")
	}
	index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == id })
	if index < 0 {
		return ""
	}
	return data.Projects[index].Name
}

func reloadFromRows(t *testing.T, repo *SQLiteStore, workspace string) {
	t.Helper()
	repo.mu.Lock()
	repo.forgetCopyRevisionLocked(workspace)
	repo.mu.Unlock()
	if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
}

func TestResidentReloadKeepsCurrentGenerationAndInstallsPeerRows(t *testing.T) {
	first, second, workspace := residentRevisionPair(t)
	ctx := t.Context()
	project := raceProject(t, first, workspace)
	prior, err := first.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.Release()
	beforeDecodes := first.WorkspaceMetadataDecodes()
	for range 3 {
		if err := first.ReloadWorkspace(ctx, workspace); err != nil {
			t.Fatal(err)
		}
	}
	current, err := first.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	if current != prior || first.WorkspaceMetadataDecodes() != beforeDecodes {
		t.Fatal("unchanged reload discarded the installed generation or decoded the full copy")
	}
	if err := second.ReloadWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	renameStoredProject(t, second, workspace, project, "Renamed elsewhere")
	other := raceProject(t, second, workspace)
	if err := first.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	if first.WorkspaceMetadataDecodes() != beforeDecodes {
		t.Fatal("catalog reload decoded a full workspace")
	}
	data, found := first.WorkspaceMetadataFields(workspace, "projects")
	index := slices.IndexFunc(data.Projects, func(item domain.Project) bool { return item.ID == project })
	if !found || index < 0 || index+1 >= len(data.Projects) || data.Projects[index].Name != "Renamed elsewhere" || data.Projects[index+1].ID != other {
		t.Fatal("catalog reload lost the peer edit or project order")
	}
	if got := storedProject(t, first, workspace, project).Name; got != "Renamed elsewhere" {
		t.Fatalf("persisted peer edit has name %q", got)
	}
}

type interleaveKey struct{}

func TestResidentReloadKeepsInterleavedCommits(t *testing.T) {
	t.Run("before committing", func(t *testing.T) {
		first, second, workspace := residentRevisionPair(t)
		project := raceProject(t, first, workspace)
		var once sync.Once
		ctx := WithColdWork(t.Context(), "interleaved project fixture")
		const addedID = "interleaved_project"
		err := first.MutateWorkspace(WithMetadataFields(ctx, "projects"), workspace, "project.created", addedID, domain.ProjectMutationInput{}, func(data *domain.Bootstrap) error {
			once.Do(func() { renameStoredProject(t, second, workspace, project, "Renamed meanwhile") })
			added := data.Projects[0]
			added.ID, added.SlugID, added.Name = addedID, addedID, "Interleaved"
			data.Projects = append(data.Projects, added)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := first.ReloadWorkspace(ctx, workspace); err != nil {
			t.Fatal(err)
		}
		if copyProjectName(t, first, workspace, project) != "Renamed meanwhile" || copyProjectName(t, first, workspace, addedID) != "Interleaved" ||
			storedProject(t, first, workspace, project).Name != "Renamed meanwhile" || storedProject(t, first, workspace, addedID).Name != "Interleaved" {
			t.Fatal("reload lost a committed project change")
		}
	})
	t.Run("after committing", func(t *testing.T) {
		first, second, workspace := residentRevisionPair(t)
		project := raceProject(t, first, workspace)
		var once sync.Once
		first.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
			if tx.context().Value(interleaveKey{}) != nil {
				once.Do(func() { renameStoredProject(t, second, workspace, project, "Renamed after") })
			}
		}})
		t.Cleanup(func() { first.db.commitHooks.Store(nil) })
		ctx := WithColdWork(context.WithValue(t.Context(), interleaveKey{}, true), "interleaved project fixture")
		if err := first.MutateWorkspace(WithMetadataFields(ctx, "projects"), workspace, "project.updated", project, domain.ProjectMutationInput{}, func(data *domain.Bootstrap) error {
			index := slices.IndexFunc(data.Projects, func(item domain.Project) bool { return item.ID == project })
			data.Projects[index].Description = "written here"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		first.db.commitHooks.Store(nil)
		if err := first.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		persisted := storedProject(t, first, workspace, project)
		if persisted.Name != "Renamed after" || persisted.Description != "written here" || copyProjectName(t, first, workspace, project) != persisted.Name {
			t.Fatal("reload lost the local edit or the peer rename")
		}
	})
}
