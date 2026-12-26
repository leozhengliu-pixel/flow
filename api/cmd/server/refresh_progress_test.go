package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestUnpublishedHTTPRefresh(t *testing.T) {
	for _, mode := range []string{"standalone", "on", "off"} {
		t.Run(mode, func(t *testing.T) {
			var f scalePlatformFixture
			var other *store.SQLiteStore
			var second *httptest.Server
			if mode == "standalone" {
				config := platformDatabaseFixtureScaleDatabaseConfig(t)
				f = resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
				other = openScaleServerTestStore(t, config)
				second = httptest.NewServer(newTestHandler(t, &server{store: other, uploadPath: t.TempDir()}))
				t.Cleanup(second.Close)
			} else {
				t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
				peers := newScalePeerServers(t)
				peers.deafen[0]()
				peers.deafen[1]()
				f = scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
				other, second = peers.stores[1], peers.second
			}
			repo := f.repository
			ws := f.data.Workspace.URLKey
			disable := func(host *httptest.Server) {
				settings := authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, host.URL+"/api/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"documents": false}}, ws, http.StatusOK)
				if workspaceFeatureEnabled(settings, "documents") {
					t.Fatal("feature change not acknowledged")
				}
			}
			if mode == "standalone" {
				disable(f.host)
			}
			missRefreshStatus(t, repo, ws)
			if err := other.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			var builds atomic.Int32
			var writing atomic.Bool
			store.SetReloadBeforeInstallForTesting(t, func() {
				if !writing.CompareAndSwap(false, true) {
					return
				}
				defer writing.Store(false)
				n := builds.Add(1)
				body := fmt.Sprintf(`{"name":"Peer %d","type":"started","color":"#123456"}`, n)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, second.URL+"/api/project-statuses", strings.NewReader(body))
				if err != nil {
					t.Error(err)
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Workspace-Key", ws)
				resp, err := f.admin.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusCreated {
					t.Errorf("peer write %d status %d", n, resp.StatusCode)
				}
			})
			for wave := 1; wave <= 2; wave++ {
				if wave == 2 && mode != "standalone" {
					disable(second)
				}
				before := builds.Load()
				data := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, ws, http.StatusOK)
				if !slices.ContainsFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == "missed-status" }) {
					t.Fatal("bootstrap omitted the missed status")
				}
				if mode == "standalone" || wave == 2 {
					policy, ok := repo.WorkspaceSettingsMetadata(ws)
					if !ok || workspaceFeatureEnabled(policy.WorkspaceSettings, "documents") || workspaceFeatureEnabled(data.WorkspaceSettings, "documents") {
						t.Fatal("request after switch-off used earlier settings")
					}
				}
				if n := builds.Load() - before; n != 3 {
					t.Errorf("wave %d prepared %d builds, want 3", wave, n)
				}
			}
		})
	}
}

func missRefreshStatus(t *testing.T, repo *store.SQLiteStore, ws string) {
	t.Helper()
	repo.SetSaveCatchUpSink(nil, nil)
	restore := func() {}
	defer func() { restore() }()
	const id, event = "missed-status", "project_status.created"
	err := repo.WithColdMetadataMutation(t.Context(), "server/settings_features.go:createProjectStatus", ws, event, nil, func(ctx context.Context, facade *store.SQLiteStore) error {
		return facade.MutateWorkspace(ctx, ws, event, id, nil, func(data *domain.Bootstrap) error {
			data.ProjectStatuses = append(data.ProjectStatuses, domain.ProjectStatus{ID: id, Name: "Missed", Type: "planned", Position: 90})
			restore = repo.SetMetadataWorkLimitForTesting(1)
			return nil
		})
	})
	restore()
	if err != nil || !repo.WorkspaceNeedsRefresh(ws) {
		t.Fatal("missed publication", err)
	}
}

func TestUnpublishedRefreshParticipants(t *testing.T) {
	for _, mode := range []string{"cancel", "write deadline", "last leaves"} {
		t.Run(mode, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
			repo, s, ws := f.repository, f.service, f.data.Workspace.URLKey
			missRefreshStatus(t, repo, ws)
			release, err := repo.HoldMetadataWorkForTesting(repo.MetadataWorkLimitForTesting())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			first, cancel := context.WithCancel(ctx)
			defer cancel()
			want := context.Canceled
			if mode == "write deadline" {
				first, _ = store.WithInteractiveWrite(first, time.Now().Add(time.Second))
				want = context.DeadlineExceeded
			}
			wait := store.ObserveRefreshWaitForTesting(t)
			leader := make(chan error, 1)
			go func() { leader <- s.refreshUnpublishedWorkspace(first, ws) }()
			var worker context.Context
			select {
			case worker = <-wait:
			case err := <-leader:
				t.Fatal("leader did not wait", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			v := &s.workspaceVersions
			v.mu.Lock()
			load := v.loading[ws]
			v.mu.Unlock()
			if load == nil {
				t.Fatal("no shared load")
			}
			joined := make(chan error, 3)
			if mode != "last leaves" {
				for _, join := range []func(context.Context, string) error{
					s.refreshUnpublishedWorkspace,
					func(ctx context.Context, key string) error { _, err := s.waitForPeerRefresh(ctx, key); return err },
					func(ctx context.Context, key string) error { return s.reloadWorkspaceTo(ctx, key, 0) },
				} {
					reader := &reloadWaitContext{Context: ctx, waiting: make(chan struct{})}
					go func() { joined <- join(reader, ws) }()
					select {
					case <-reader.waiting:
					case <-ctx.Done():
						t.Fatal("reader did not join")
					}
				}
			}
			if mode != "write deadline" {
				cancel()
			}
			if err := <-leader; !errors.Is(err, want) {
				t.Fatalf("leader returned %v, want %v", err, want)
			}
			if mode == "last leaves" {
				select {
				case <-load.done:
					if !errors.Is(load.err, context.Canceled) || !repo.WorkspaceNeedsRefresh(ws) {
						t.Fatal("abandoned load", load.err)
					}
				case <-ctx.Done():
					t.Fatal("last waiter left the load running")
				}
				return
			}
			if worker.Err() != nil || store.WriteAdmissionFrom(worker) != nil {
				t.Error("shared wait inherited the departing request")
			}
			release()
			for range 3 {
				if err := <-joined; err != nil {
					t.Error("joined reader", err)
				}
			}
			<-load.done
			if load.err != nil || repo.WorkspaceNeedsRefresh(ws) || !installedStatus(t, repo, ws, "missed-status") {
				t.Fatal("original load did not install the missed write", load.err)
			}
		})
	}
}
