package main

import (
	"context"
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
