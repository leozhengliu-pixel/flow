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
	expired, err := peer.ExpiredPersonalDataExports(ctx, now, "", 200)
	if err != nil || !slices.ContainsFunc(expired, func(job store.PersonalDataExportRecord) bool { return job.ID == item.ID }) {
		t.Fatal("archive missing from storage cleanup", err)
	}
	if deleted, err := recovery.expirePersonalDataExports(ctx, []string{person}, true, nil); err != nil || deleted != 1 {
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

func TestWorkspacePurgePeerFinishesDuringObjectScan(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	s, _, _, data, _ := databaseScaleOwnedWorkspace(t, repo)
	ctx := store.ContextWithActor(t.Context(), data.Viewer)
	key := data.Workspace.URLKey
	if _, err := repo.ScheduleWorkspaceDeletion(ctx, key); err != nil {
		t.Fatal(err)
	}
	receipt, started, err := repo.BeginWorkspacePurge(ctx, key, time.Now().Add(time.Minute))
	if err != nil || !started {
		t.Fatal("begin purge", err)
	}
	storage, err := s.storage()
	if err != nil {
		t.Fatal(err)
	}
	peer := &server{store: openScaleServerTestStore(t, config), objectStore: storage}
	name := idgen.New("owned-") + ".png"
	var nextID string
	paused := store.WithSQLStatementObserver(ctx, func(query string) {
		if nextID != "" || !strings.Contains(query, "SELECT object_key FROM file_uploads WHERE workspace_key=?") {
			return
		}
		// The peer has checked the catalog and is about to read upload names.
		live, found, err := repo.WorkspaceDeletionReceipt(ctx, receipt.WorkspaceID)
		if err != nil || !found || !s.purgeWorkspace(ctx, live) {
			t.Fatal("finish purge", err)
		}
		next, err := repo.CreateWorkspace(ctx, "Replacement", key, "us")
		if err != nil {
			t.Fatal(err)
		}
		nextID = next.Workspace.ID
		if _, err := storage.Put(ctx, name, strings.NewReader("replacement"), "image/png"); err != nil {
			t.Fatal(err)
		}
		if err := repo.RecordStoredUpload(ctx, store.FileUpload{WorkspaceKey: key, UserID: data.Viewer.ID, ObjectKey: name}, time.Now()); err != nil {
			t.Fatal(err)
		}
	})
	if !peer.purgeWorkspace(paused, receipt) {
		t.Error("peer did not recognize completion")
	}
	if id, err := repo.WorkspaceIDForKey(ctx, key); err != nil || id != nextID || nextID == "" {
		t.Fatal("replacement workspace", id, err)
	}
	if upload, err := repo.FileUploadByObject(ctx, name); err != nil || upload.WorkspaceKey != key {
		t.Fatal("replacement upload", err)
	}
	file, _, _, err := storage.Open(ctx, name)
	if err != nil {
		t.Fatal("replacement object", err)
	}
	file.Close()
	if saved, found, err := repo.WorkspaceDeletionReceipt(ctx, receipt.WorkspaceID); err != nil || !found || saved.Status != store.WorkspacePurgeCompleted || saved.LastError != "" {
		t.Fatal("completed receipt", saved.Status, err)
	}
	if _, found, err := repo.WorkspaceDeletionReceipt(ctx, nextID); err != nil || found {
		t.Fatal("replacement receipt", found, err)
	}
}

func TestWorkspaceSaveRetryCleanup(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	s, host, admin, data, owned := databaseScaleOwnedWorkspace(t, repo)
	old := data.Workspace.URLKey
	next := normalizeWorkspaceKey(idgen.New("moved-"))
	v := &s.workspaceVersions
	v.mu.Lock()
	v.saveRetry = map[string]time.Time{old: time.Now(), next: time.Now(), "other": time.Now()}
	v.mu.Unlock()
	updated := authRequest[domain.Bootstrap](t, admin, "PATCH", host.URL+"/api/workspaces/"+old, map[string]string{"urlKey": next}, old, 200)
	owned.workspaces[0] = updated.Workspace.URLKey
	v.mu.Lock()
	_, retained := v.saveRetry[old]
	v.mu.Unlock()
	if retained || updated.Workspace.URLKey != next {
		t.Error("rename did not retire the old retry")
	}
	if _, err := repo.ScheduleWorkspaceDeletion(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	receipt, started, err := repo.BeginWorkspacePurge(t.Context(), next, time.Now().UTC().Add(time.Minute))
	if err != nil || !started || !s.purgeWorkspace(t.Context(), receipt) {
		t.Fatal("workspace purge", err)
	}
	owned.workspaces = nil
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.saveRetry["other"]; !ok || len(v.saveRetry) != 1 {
		t.Error("purge should leave only the unrelated retry")
	}
}
