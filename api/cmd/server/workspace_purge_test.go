package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestWorkspacePurgeRejectsReusedKey(t *testing.T) {
	for _, phase := range []string{"warm", "sql-reloaded"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			repo, err := store.OpenDatabaseContext(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })
			f := resourceAccessScaleFixture(t, repo)
			other, err := repo.CreateWorkspace(store.ContextWithActor(ctx, f.data.Viewer), "SW22 purge sibling", idgen.New("sw22-purge-sibling-"), "us")
			if err != nil {
				t.Fatal(err)
			}
			f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
			project := domain.Project{ID: idgen.New("sw22-purge-project-"), Description: strings.Repeat("unrelated purge body ", 50000)}
			if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), other.Workspace.URLKey, "scale_p21_sw22.purge_seed", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = append(data.Projects, project)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.ScheduleWorkspaceDeletion(ctx, f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			receipt, started, err := repo.BeginWorkspacePurge(ctx, f.data.Workspace.URLKey, time.Now().UTC().Add(time.Minute))
			if err != nil || !started {
				t.Fatal("create owned purge receipt", started, err)
			}
			receipt.WorkspaceKey = other.Workspace.URLKey
			source := repo
			if phase == "sql-reloaded" {
				source, err = store.OpenDatabaseContext(ctx, config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = source.Close() })
			}
			head, err := source.RecordJournalHead(ctx, other.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			// A receipt naming a different live workspace must fail before
			// object or credential deletion starts.
			if (&server{store: source}).purgeWorkspace(ctx, receipt) {
				t.Fatal("purge accepted a key reused by a different workspace")
			}
			saved, found, err := source.WorkspaceDeletionReceipt(ctx, receipt.WorkspaceID)
			if err != nil || !found || saved.LastError != "catalog: "+store.ErrWorkspaceKeyReused.Error() || saved.CompletedAt != nil {
				t.Fatal("catalog mismatch receipt differs", saved.LastError, found, err)
			}
			for _, workspace := range []domain.Workspace{f.data.Workspace, other.Workspace} {
				if id, err := source.WorkspaceIDForKey(ctx, workspace.URLKey); err != nil || id != workspace.ID {
					t.Fatal("identity check deleted an owned workspace", id, err)
				}
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if (&server{store: source}).purgeWorkspace(cancelled, receipt) {
				t.Fatal("cancelled purge succeeded")
			}
			if after, err := source.RecordJournalHead(ctx, other.Workspace.ID); err != nil || after != head || source.WorkspaceMetadataDecodes() != 0 {
				t.Fatal("purge touched or decoded the sibling catalog", err)
			}
			data, found := source.WorkspaceMetadataFields(other.Workspace.URLKey, "projects")
			if !found || !slices.ContainsFunc(data.Projects, func(got domain.Project) bool {
				return got.ID == project.ID && got.Description == project.Description
			}) {
				t.Fatal("the sibling project did not survive the refused purge")
			}
		})
	}
}

func TestWorkspacePurgeResumesOnStalePeer(t *testing.T) {
	ctx := t.Context()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	s, _, _, data, owned := databaseScaleOwnedWorkspace(t, repo)
	key, id, person := data.Workspace.URLKey, data.Workspace.ID, data.Viewer.ID
	if _, err := repo.ScheduleWorkspaceDeletion(ctx, key); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	receipt, started, err := repo.BeginWorkspacePurge(ctx, key, now.Add(time.Minute))
	if err != nil || !started {
		t.Fatal("start purge", err)
	}
	peer := openScaleServerTestStore(t, config)
	// The first export pass has finished. A new archive is now ready.
	item, created, err := repo.CreatePersonalDataExport(ctx, person, now, personalDataExportWindow, personalDataExportLimit)
	if err != nil || !created {
		t.Fatal("create export", err)
	}
	if started, err := repo.StartPersonalDataExport(ctx, item.ID); err != nil || !started {
		t.Fatal("start export", err)
	}
	storage, err := s.storage()
	if err != nil {
		t.Fatal(err)
	}
	archive := personalDataObjectPrefix + item.ID + ".zip"
	size, err := storage.Put(ctx, archive, strings.NewReader("workspace"), "application/zip")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishPersonalDataExport(ctx, item.ID, archive, size, "", now, now.Add(personalDataExportTTL)); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveWorkspaceFromCatalog(ctx, receipt.Target(), nil); err != nil {
		t.Fatal(err)
	}
	owned.workspaces = slices.DeleteFunc(owned.workspaces, func(ws string) bool { return ws == key })
	if !peer.HasWorkspace(key) {
		t.Fatal("expected a stale peer")
	}
	recovery := &server{store: peer, objectStore: storage}
	if !recovery.purgeWorkspace(ctx, receipt) {
		t.Error("peer did not finish the purge")
	}
	if got, err := peer.PersonalDataExport(ctx, person, item.ID); err != nil || got.Status != store.PersonalDataExportExpired || got.ObjectKey != archive {
		t.Fatal("expected an expired export awaiting archive removal", got.Status, err)
	}
	fresh, created, err := peer.CreatePersonalDataExport(ctx, person, now.Add(time.Second), personalDataExportWindow, personalDataExportLimit)
	if err != nil || !created {
		t.Fatal("request after catalog removal", err)
	}
	// Check the maintenance selection, then remove only this fixture's archive.
	expired, err := peer.ExpiredPersonalDataExports(ctx, now, 200)
	if err != nil || !slices.ContainsFunc(expired, func(job store.PersonalDataExportRecord) bool { return job.ID == item.ID }) {
		t.Fatal("archive missing from storage cleanup", err)
	}
	if deleted, err := recovery.expirePersonalDataExports(ctx, []string{person}, true); err != nil || deleted != 1 {
		t.Fatal("remove archive", deleted, err)
	}
	if got, err := peer.PersonalDataExport(ctx, person, fresh.ID); err != nil || got.Status != store.PersonalDataExportQueued {
		t.Fatal("later request changed", got.Status, err)
	}
	if file, _, _, err := storage.Open(ctx, archive); !errors.Is(err, os.ErrNotExist) {
		if file != nil {
			file.Close()
		}
		t.Fatal("archive remains", err)
	}
	saved, found, err := peer.WorkspaceDeletionReceipt(ctx, id)
	if err != nil || !found || saved.Status != store.WorkspacePurgeCompleted || peer.HasWorkspace(key) {
		t.Fatal("purge incomplete", saved.LastError, err)
	}
	if got, err := peer.PersonalDataExport(ctx, person, item.ID); err != nil || got.Status != store.PersonalDataExportExpired || got.ObjectKey != "" {
		t.Fatal("export not withdrawn", got.Status, err)
	}
}
