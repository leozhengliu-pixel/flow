package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
			// Keep the wake queued while the readers race for the single reload.
			var wakes []string
			repo.SetSaveCatchUpSink(func(key string) { wakes = append(wakes, key) }, nil)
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
			if len(wakes) != 1 || wakes[0] != workspace {
				t.Fatalf("expected one wake, got %v", wakes)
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

// A server that predates the record journal keeps writing during a rolling
// restart. The gap it leaves refuses the publication of the next committed
// write, and only the refresh before a request can repair it.
func TestUnpublishedWriteRecoversFromJournalGap(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	workspace := f.data.Workspace.URLKey
	old := openOutageVerificationDB(t, config)
	oldServer := func(t *testing.T, query string, args ...any) {
		t.Helper()
		if config.Driver == "postgres" || config.Driver == "postgresql" {
			for i := range args {
				query = strings.Replace(query, "?", fmt.Sprintf("$%d", i+1), 1)
			}
		}
		if _, err := old.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
		if repo.RecordJournalCapture() == store.RecordJournalCaptureApplication {
			if _, err := repo.ScheduleRecordJournalResync(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
		}
	}
	request := func(client *http.Client) *httptest.ResponseRecorder {
		return resourceAccessScaleRead(t, f, client, "", http.MethodGet, "/api/teams", workspace)
	}
	// loseWrite removes a member on the old server, then commits a status here.
	loseWrite := func(t *testing.T, status string) *http.Client {
		t.Helper()
		member, user := resourceAccessScaleJoin(t, f, "Removed member", idgen.New("journal-gap-")+"@example.test", "member")
		for _, client := range []*http.Client{f.admin, member} {
			if w := request(client); w.Code != http.StatusOK {
				t.Fatalf("fixture request got %d: %s", w.Code, w.Body)
			}
		}
		oldServer(t, `DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, user.ID)
		oldServer(t, `DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, user.ID)
		const event = "project_status.created"
		if err := repo.WithColdMetadataMutation(t.Context(), "server/settings_features.go:createProjectStatus", workspace, event, nil, func(ctx context.Context, facade *store.SQLiteStore) error {
			return facade.MutateWorkspace(ctx, workspace, event, status, nil, func(data *domain.Bootstrap) error {
				data.ProjectStatuses = append(data.ProjectStatuses, domain.ProjectStatus{ID: status, Name: status, Type: "planned", Position: 90})
				return nil
			})
		}); err != nil {
			t.Fatal(err)
		}
		if !repo.WorkspaceUnpublished(workspace) || installedStatus(t, repo, workspace, status) {
			t.Fatal("the write reached the copy, or the copy is not marked")
		}
		return member
	}
	recovered := func(t *testing.T, member *http.Client, status string) {
		t.Helper()
		before := workspaceReloadCount()
		if w := request(member); w.Code != http.StatusForbidden || w.Header().Get("Retry-After") != "" {
			t.Fatalf("removed member got %d, want 403 without Retry-After: %s", w.Code, w.Body)
		}
		if w := request(f.admin); w.Code != http.StatusOK || !installedStatus(t, repo, workspace, status) {
			t.Fatalf("request after the gap got %d, or misses the write: %s", w.Code, w.Body)
		}
		if reloads := workspaceReloadCount() - before; reloads != 1 || repo.WorkspaceUnpublished(workspace) {
			t.Fatalf("recovery ran %d reloads, marked=%t", reloads, repo.WorkspaceUnpublished(workspace))
		}
	}

	t.Run("next request", func(t *testing.T) {
		recovered(t, loseWrite(t, "gap-status"), "gap-status")
	})
	t.Run("failed repair", func(t *testing.T) {
		member := loseWrite(t, "failed-repair-status")
		repairs, restore := repo.FailJournalRepairForTesting(errors.New("connection reset by peer"))
		defer restore()
		started := time.Now()
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if w := request(f.admin); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" {
					t.Errorf("request got %d, Retry-After %q, want 503 and 1", w.Code, w.Header().Get("Retry-After"))
				}
			})
		}
		wg.Wait()
		for range 20 {
			if w := request(member); w.Code != http.StatusServiceUnavailable {
				t.Errorf("request got %d, want 503", w.Code)
			}
		}
		if n, limit := repairs.Load(), 1+int64(time.Since(started)/time.Second); n < 1 || n > limit {
			t.Errorf("40 requests ran %d repairs, want at most %d", n, limit)
		}
		if !repo.WorkspaceUnpublished(workspace) {
			t.Error("a failed repair cleared the mark")
		}
		restore()
		time.Sleep(time.Second)
		recovered(t, member, "failed-repair-status")
	})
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

func TestUnpublishedRefreshUnderWrites(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	// Keep each wake queued until the reader has checked its own load count.
	var wakes []string
	repo.SetSaveCatchUpSink(func(key string) { wakes = append(wakes, key) }, nil)
	miss := func(n int) error {
		id := fmt.Sprintf("missed-status-%d", n)
		const event = "project_status.created"
		restore := func() {}
		defer func() { restore() }()
		return repo.WithColdMetadataMutation(t.Context(), "server/settings_features.go:createProjectStatus", ws, event, nil, func(ctx context.Context, facade *store.SQLiteStore) error {
			return facade.MutateWorkspace(ctx, ws, event, id, nil, func(data *domain.Bootstrap) error {
				data.ProjectStatuses = append(data.ProjectStatuses, domain.ProjectStatus{ID: id, Name: id, Type: "planned", Position: 90})
				restore = repo.SetMetadataWorkLimitForTesting(1)
				return nil
			})
		})
	}
	if err := miss(0); err != nil || !repo.WorkspaceNeedsRefresh(ws) {
		t.Fatal("expected initial mark", err)
	}
	// Commit another write after every snapshot, before waiters wake.
	// Stop after two so a reader taking a third load fails without a timeout.
	loads := 0
	previous := diagnoseWorkspaceReload
	defer func() { diagnoseWorkspaceReload = previous }()
	diagnoseWorkspaceReload = func(_ time.Time, _ time.Duration, _ store.WorkspaceReloadTrace, err error) {
		loads++
		if err == nil && loads <= 2 {
			if err := miss(loads); err != nil {
				t.Error(err)
			}
		}
	}
	if err := f.service.refreshUnpublishedWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(wakes, []string{ws, ws, ws}) || loads != 2 || !repo.WorkspaceNeedsRefresh(ws) || !installedStatus(t, repo, ws, "missed-status-0") {
		t.Fatalf("loads=%d marked=%t, want two loads and a newer mark", loads, repo.WorkspaceNeedsRefresh(ws))
	}
	if err := f.service.refreshUnpublishedWorkspace(t.Context(), ws); err != nil || repo.WorkspaceNeedsRefresh(ws) || !installedStatus(t, repo, ws, "missed-status-2") {
		t.Fatal("next reader did not install the last write", err)
	}
}

// Another server can remove the default workspace before this one hears of it.
// A request that names no workspace then reads the next default.
func TestRemovedDefaultWorkspaceOnPeer(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	removed := authRequest[domain.Bootstrap](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces",
		map[string]string{"name": "Removed default", "urlKey": idgen.New("removed-")}, "", http.StatusCreated).Workspace.URLKey
	if repo.DefaultWorkspaceKey() != removed {
		t.Fatalf("default workspace is %q", repo.DefaultWorkspaceKey())
	}
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{miniredis.RunT(t).Addr()}, Prefix: removed, ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	s := &server{store: repo, authDisabled: true, coordinator: coordinator, uploadPath: t.TempDir()}
	if err := openScaleServerTestStore(t, config).DeleteWorkspace(t.Context(), removed); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureCurrentWorkspace(t.Context(), removed); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a request for the removed workspace got %v", err)
	}
	if err := s.ensureCurrentWorkspace(t.Context(), ""); err != nil {
		t.Fatalf("a request without a workspace got %v", err)
	}
	if next := repo.DefaultWorkspaceKey(); next == "" || next == removed || !repo.HasWorkspace(next) || repo.HasWorkspace(removed) {
		t.Fatalf("default workspace is %q", next)
	}
}

func TestBackgroundRepairDefaultSave(t *testing.T) {
	for _, mode := range []string{"off", "on"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
			f, d := repairFixture(t)
			repo := f.repository
			coordinator, err := coordination.Open(t.Context(), coordination.Config{
				Mode: "standalone", Addrs: []string{miniredis.RunT(t).Addr()}, Prefix: d.workspace, ConnectTimeout: time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = coordinator.Close() })
			s := &server{store: repo, authDisabled: true, coordinator: coordinator, uploadPath: t.TempDir()}
			s.coordinationStarted.Store(true)
			handler := newTestHandler(t, s)
			if s.copyFollowsPeers() != (mode == "on") || repo.DefaultWorkspaceKey() != d.workspace {
				t.Fatal("unexpected peer mode or default workspace")
			}
			var unlock func()
			defer store.SetResidentWriteBeforeCommitForTesting(func() {
				if unlock == nil {
					unlock = repo.HoldWriteLockForTesting()
					t.Cleanup(unlock)
				}
			})()
			// Read the installed directory immediately after the unkeyed save.
			saved := requestJSON[domain.Document](t, handler, http.MethodPatch, d.path, map[string]string{"title": "Default save"}, http.StatusOK)
			if unlock == nil || repo.WorkspaceNeedsRefresh(d.workspace) != (mode == "off") {
				t.Fatal("unexpected default workspace mark")
			}
			unlock()
			docs := requestJSON[[]domain.Document](t, handler, http.MethodGet, "/api/documents", nil, http.StatusOK)
			if !slices.ContainsFunc(docs, func(doc domain.Document) bool {
				return doc.ID == saved.ID && doc.Title == "Default save"
			}) {
				t.Fatal("default workspace list did not include the save")
			}
			if mode == "off" {
				version, err := coordinator.CacheIncr(t.Context(), s.workspaceVersionKey(d.workspace))
				if err != nil {
					t.Fatal(err)
				}
				if err := s.ensureCurrentWorkspace(t.Context(), ""); err != nil || s.workspaceVersions.current(d.workspace) != version {
					t.Fatal("default workspace did not observe the shared version", err)
				}
			}
			probe := s.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if workspaceKey(r) != "" {
					t.Error("the freshness check named a workspace the request left out")
				}
			}))
			w := httptest.NewRecorder()
			probe.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/documents", nil))
			if w.Code != http.StatusOK {
				t.Fatal(w.Code)
			}
			if doc := requestJSON[domain.Document](t, handler, http.MethodGet, d.path, nil, http.StatusOK); doc.Title != "Default save" {
				t.Fatal("default workspace read did not include the save")
			}
		})
	}
}
