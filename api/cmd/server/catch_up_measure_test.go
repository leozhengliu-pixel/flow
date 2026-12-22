package main

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Measuring only, not for commit: refreshes on two servers under steady writes
// with events arriving.
func TestMeasureRefreshesUnderSteadyWrites(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	var shared, noted atomic.Int64
	diagnoseWorkspaceReload = func(_ time.Time, versionWait time.Duration, _ store.WorkspaceReloadTrace, _ error) {
		if versionWait == 0 {
			noted.Add(1)
		} else {
			shared.Add(1)
		}
	}
	for round := range 3 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			peers := newScalePeerServers(t)
			f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
			workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			urls := []string{peers.first.URL, peers.second.URL}
			for _, service := range peers.servers {
				if err := service.ensureCurrentWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			projects := []domain.Project{}
			for i := range 2 {
				projects = append(projects, authRequest[domain.Project](t, f.admin, http.MethodPost, urls[0]+"/api/projects", map[string]any{"name": fmt.Sprintf("Steady %d", i), "teamIds": []string{team}}, workspace, http.StatusCreated))
			}
			time.Sleep(time.Second)
			reloads, decodes := workspaceReloadCount(), peers.metadataDecodes()
			shared.Store(0)
			noted.Store(0)
			var wrote, refused, reads, readErrors atomic.Int64
			done := make(chan struct{})
			var writers, readers sync.WaitGroup
			started := time.Now()
			for server, url := range urls {
				writers.Go(func() {
					for i := range 150 {
						path, body := "/api/projects/"+projects[server].ID, map[string]any{"summary": fmt.Sprintf("Edit %d", i)}
						if i%10 == 0 {
							path, body = "/api/workspace/preferences", map[string]any{"scimEnabled": i%20 == 0}
						}
						if status := authRequestStatus(t, f.admin, http.MethodPatch, url+path, body, workspace); status == http.StatusOK {
							wrote.Add(1)
						} else {
							refused.Add(1)
						}
						time.Sleep(20 * time.Millisecond)
					}
				})
				for range 2 {
					readers.Go(func() {
						for {
							select {
							case <-done:
								return
							case <-time.After(5 * time.Millisecond):
							}
							reads.Add(1)
							if status := authRequestStatus(t, f.admin, http.MethodGet, url+"/api/projects", nil, workspace); status != http.StatusOK {
								readErrors.Add(1)
							}
						}
					})
				}
			}
			writers.Wait()
			took := time.Since(started)
			close(done)
			readers.Wait()
			time.Sleep(time.Second)
			// Always an error: a passing run prints nothing.
			t.Errorf("F2 | writes %d refused %d in %s | reads %d failed %d | refreshes: event or waiting request %d, note or mark %d | reload builds %d, decodes %d", wrote.Load(), refused.Load(), took.Round(time.Millisecond), reads.Load(), readErrors.Load(), shared.Load(), noted.Load(), workspaceReloadCount()-reloads, peers.metadataDecodes()-decodes)
		})
	}
}
