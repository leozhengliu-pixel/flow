package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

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
				before := builds.Load()
				data := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, ws, http.StatusOK)
				if !slices.ContainsFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == id }) {
					t.Fatal("bootstrap omitted the missed status")
				}
				if n := builds.Load() - before; n != 3 {
					t.Errorf("wave %d prepared %d builds, want 3", wave, n)
				}
			}
		})
	}
}
