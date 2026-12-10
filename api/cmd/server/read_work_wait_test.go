package main

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"flow/api/internal/store"
)

// A page read refused room while concurrent reads hold the work budget waits
// for the room and answers 200. One that finds no room within the wait bound
// answers the held 503 (#327).
func TestContendedPageReadsWaitForWork(t *testing.T) {
	for driver, config := range scalePermissionConfigs(t) {
		t.Run(driver, func(t *testing.T) {
			repo, err := store.OpenDatabase(config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { repo.Close() })
			if !repo.BoundedMetadataEnabled() {
				t.Skip("no process work budget")
			}
			_, host, owner, data, _ := databaseScaleOwnedWorkspace(t, repo)
			workspace := data.Workspace.URLKey
			team := data.Teams[0]
			get := func(path string) (int, time.Duration) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, host.URL+path, nil)
				if err != nil {
					t.Error(err)
					return 0, 0
				}
				req.Header.Set("X-Workspace-Key", workspace)
				started := time.Now()
				res, err := owner.Do(req)
				if err != nil {
					t.Error(err)
					return 0, 0
				}
				res.Body.Close()
				return res.StatusCode, time.Since(started)
			}
			paths := []string{"/api/documents", "/api/sync/manifest", "/api/teams/" + team.ID + "/resources",
				"/api/teams", "/api/workflow-states", "/api/issue-labels", "/api/users"}
			for _, path := range paths {
				if status, _ := get(path); status != http.StatusOK {
					t.Fatalf("GET %s = %d before the budget was held", path, status)
				}
			}
			hold := func() func() {
				t.Helper()
				release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting())
				if err != nil {
					t.Fatal(err)
				}
				return release
			}

			release := hold()
			statuses := make([]int, len(paths))
			took := make([]time.Duration, len(paths))
			var wg sync.WaitGroup
			for i, path := range paths {
				wg.Go(func() { statuses[i], took[i] = get(path) })
			}
			const held = 300 * time.Millisecond
			time.Sleep(held)
			release()
			wg.Wait()
			for i, path := range paths {
				if statuses[i] != http.StatusOK {
					t.Errorf("GET %s = %d after the budget was released", path, statuses[i])
				}
			}
			if took[0] < held*3/4 {
				t.Errorf("GET /api/documents answered in %s while the read share was held: it did not wait for work", took[0])
			}

			restore := store.SetMetadataWorkRetryWaitForTesting(200 * time.Millisecond)
			defer restore()
			release = hold()
			defer release()
			if status, _ := get("/api/documents"); status != http.StatusServiceUnavailable {
				t.Fatalf("GET /api/documents = %d with the read share held past the wait bound, want 503", status)
			}
		})
	}
}
