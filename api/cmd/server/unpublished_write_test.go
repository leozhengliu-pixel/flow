package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// A committed write whose publication and reload were both refused by the work
// budget is missing from this server's copy. A reader gets a refreshed copy or
// a 503, never the old copy as current: without Redis nothing else compares
// the copy with SQL, and the Redis version counter already includes the
// server's own event.
func TestUnpublishedWriteIsNotServedAsCurrent(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	for _, tc := range []struct {
		name                    string
		redis, open, withoutKey bool
	}{
		{name: "single server"},
		{name: "redis", redis: true},
		{name: "authentication disabled", open: true},
		{name: "authentication disabled, default workspace", open: true, withoutKey: true},
		{name: "redis, authentication disabled, default workspace", redis: true, open: true, withoutKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, err := store.OpenDatabaseContext(t.Context(), platformDatabaseFixtureScaleDatabaseConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			service := &server{store: repo, authDisabled: tc.open}
			cleanupTestServer(t, service)
			if tc.withoutKey && repo.DefaultWorkspaceKey() != workspace {
				t.Fatalf("default workspace is %q", repo.DefaultWorkspaceKey())
			}
			if tc.redis {
				coordinator, err := coordination.Open(t.Context(), coordination.Config{
					Mode: "standalone", Addrs: []string{miniredis.RunT(t).Addr()}, Prefix: idgen.New("unpublished"), ConnectTimeout: time.Second,
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = coordinator.Close() })
				service.coordinator = coordinator
			}
			read := func() (int, bool) {
				found := false
				probe := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !tc.open && !service.requireCurrentWorkspace(w, r, workspace) {
						return
					}
					found = installedStatus(t, repo, workspace, "unpublished-status")
				}))
				if tc.open {
					probe = service.authenticate(probe)
				}
				w := httptest.NewRecorder()
				// The default account is no member of the fixture workspace.
				r := httptest.NewRequest(http.MethodGet, "/api/workspaces/"+workspace+"/access-status", nil)
				if tc.withoutKey {
					r = httptest.NewRequest(http.MethodGet, "/api/project-statuses", nil)
				}
				if !tc.withoutKey {
					r.Header.Set("X-Workspace-Key", workspace)
				}
				probe.ServeHTTP(w, r)
				return w.Code, found
			}
			if code, _ := read(); code != http.StatusOK {
				t.Fatalf("fixture is not current: %d", code)
			}

			restore := func() {}
			defer func() { restore() }()
			const event = "project_status.created"
			if err := repo.WithColdMetadataMutation(t.Context(), "server/settings_features.go:createProjectStatus", workspace, event, nil, func(ctx context.Context, facade *store.SQLiteStore) error {
				return facade.MutateWorkspace(ctx, workspace, event, "unpublished-status", nil, func(data *domain.Bootstrap) error {
					data.ProjectStatuses = append(data.ProjectStatuses, domain.ProjectStatus{ID: "unpublished-status", Name: "Unpublished", Type: "planned", Position: 90})
					restore = repo.SetMetadataWorkLimitForTesting(1)
					return nil
				})
			}); err != nil {
				t.Fatal(err)
			}
			service.bumpWorkspaceVersion(workspace, domain.RealtimeEvent{ID: "unpublished", Type: event})
			state, err := repo.WorkspacePeerState(t.Context(), workspace)
			if err != nil || state.Current {
				t.Fatalf("the committed write must be missing from the installed copy: current=%t err=%v", state.Current, err)
			}
			if code, _ := read(); code != http.StatusServiceUnavailable {
				t.Fatalf("reader got %d while the copy lacks a committed write, want 503", code)
			}
			restore()
			// Readers that arrive together share one reload, and no other
			// write has to follow.
			before := workspaceReloadCount()
			var wg sync.WaitGroup
			for range 20 {
				wg.Go(func() {
					if err := service.ensureCurrentWorkspace(t.Context(), map[bool]string{false: workspace}[tc.withoutKey]); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if code, found := read(); code != http.StatusOK || !found {
				t.Fatalf("reader got %d, committed write visible=%t", code, found)
			}
			if reloads := workspaceReloadCount() - before; reloads != 1 {
				t.Fatalf("readers after one lost write ran %d reloads", reloads)
			}
		})
	}
}

func installedStatus(t *testing.T, repo *store.SQLiteStore, workspace, id string) (found bool) {
	t.Helper()
	if err := repo.WithColdMetadataRead(t.Context(), "server/oauth_authorized_applications.go:listAuthorizedApplications", func(_ context.Context, facade *store.SQLiteStore) error {
		data, ok := facade.WorkspaceMetadata(workspace)
		found = ok && slices.ContainsFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == id })
		return nil
	}); err != nil {
		t.Error(err)
	}
	return found
}

func workspaceReloadCount() int64 {
	metrics := store.ColdMetricsSnapshot()
	return metrics["reloadIncrementals"] + metrics["reloadFulls"]
}
