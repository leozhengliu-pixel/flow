package main

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestWorkspaceRenamePreservesColdRecordsAfterReopen(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "rename-golden",
		ConnectTimeout: time.Second, LockTTL: 5 * time.Second, LockWait: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		repo.SetWorkspaceCoordinator(nil)
		_ = coordinator.Close()
	})
	repo.SetWorkspaceCoordinator(coordinator)
	from := f.data.Workspace.URLKey
	to := from + "-renamed"
	fields := []string{"users", "labels", "projects", "settings", "webhooks", "projectStatuses"}
	original, ok := repo.WorkspaceMetadataFields(from, fields...)
	if !ok || len(original.Users) == 0 {
		t.Fatal("workspace fixture is missing its owner")
	}
	header := original.Workspace
	header.URLKey, header.Name = to, "SW555 renamed"
	ctx, scope := store.WithColdScope(t.Context(), "PATCH /api/workspaces/{workspaceKey}")
	defer scope.Close()
	updated, err := repo.UpdateWorkspace(ctx, from, header)
	if err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces[0] = to
	if updated.Workspace.ID != header.ID || updated.Workspace.URLKey != to || updated.Workspace.Name != header.Name {
		t.Fatal("rename returned the wrong workspace", updated.Workspace)
	}

	check := func(source *store.SQLiteStore) {
		t.Helper()
		if _, err := source.WorkspaceIDForKey(ctx, from); !errors.Is(err, store.ErrAuthForbidden) || source.HasWorkspace(from) {
			t.Fatal("renamed workspace is still accessible at the previous key", err)
		}
		got, ok := source.WorkspaceMetadataFields(to, fields...)
		if !ok || got.Workspace.ID != header.ID || got.Workspace.Name != header.Name {
			t.Fatal("renamed workspace missing from the catalog")
		}
		if !reflect.DeepEqual(got.Users, original.Users) || !reflect.DeepEqual(got.Labels, original.Labels) ||
			!reflect.DeepEqual(got.Projects, original.Projects) || !reflect.DeepEqual(got.Settings, original.Settings) ||
			!reflect.DeepEqual(got.Webhooks, original.Webhooks) || !reflect.DeepEqual(got.ProjectStatuses, original.ProjectStatuses) {
			t.Fatal("renaming changed retained metadata or collection order")
		}
	}
	check(repo)
	reopened, err := store.OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	check(reopened)
}
