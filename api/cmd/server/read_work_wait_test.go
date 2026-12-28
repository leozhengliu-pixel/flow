package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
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

func TestContendedReadRateDecision(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	for _, tc := range []struct {
		name, user, key string
		early           bool
		want            int
	}{
		{"same key", "one", "first", false, http.StatusOK},
		{"early charge", "one", "first", true, http.StatusOK},
		{"changed caller", "two", "first", false, http.StatusOK},
		{"changed key", "one", "second", false, http.StatusTooManyRequests},
		{"changed key early", "one", "second", true, http.StatusTooManyRequests},
		{"changed category", "one", "", false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := defaultAPIRateLimitConfig()
			config.Budgets[apiRateAPIKey] = apiRateBudget{Requests: 1, Complexity: 100}
			config.Budgets[apiRateSession] = config.Budgets[apiRateAPIKey]
			s := &server{store: repo, apiRateLimiter: newAPIRateLimiter(config, nil)}
			attempts := 0
			var first http.Header
			var separate *http.Request
			page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts > 1 {
					w.WriteHeader(http.StatusOK)
					return
				}
				first = w.Header().Clone()
				separate = r.Clone(r.Context())
				release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting())
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				free, err := repo.RetainDocumentSnapshot(r.Context(), 4096)
				if free != nil {
					free()
				}
				if !store.MetadataWorkContended(err) {
					t.Fatalf("expected contention, got %v", err)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			})
			limited := s.limitAuthenticatedAPI(page)
			handler := s.waitForContendedReads(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts++
				user, key := tc.user, tc.key
				if attempts == 1 {
					user, key = "one", "first"
				}
				ctx := context.WithValue(r.Context(), authUserContextKey{}, domain.User{ID: user})
				if key != "" {
					ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{ID: key})
				}
				r = r.WithContext(ctx)
				if tc.early {
					subject, _ := subjectForAuthenticatedRequest(r)
					if new(issueReadRetry).charge(w, r, s.apiRateLimits(), subject) {
						page.ServeHTTP(w, r)
					}
					return
				}
				limited.ServeHTTP(w, r)
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/projects?limit=1", nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if attempts != 2 || w.Code != tc.want || first.Get("X-RateLimit-Requests-Remaining") != "0" {
				t.Fatalf("attempts=%d status=%d want=%d first=%v", attempts, w.Code, tc.want, first)
			}
			if tc.user == "one" && tc.key == "first" && !reflect.DeepEqual(w.Header(), first) {
				t.Errorf("rate headers changed: %v -> %v", first, w.Header())
			}
			// Even a new request carrying the first attempt's context pays separately.
			copied := httptest.NewRecorder()
			limited.ServeHTTP(copied, separate)
			if copied.Code != http.StatusTooManyRequests {
				t.Fatalf("copied request: status=%d", copied.Code)
			}
			next := httptest.NewRecorder()
			handler.ServeHTTP(next, req)
			if next.Code != http.StatusTooManyRequests || next.Header().Get("Retry-After") == "" {
				t.Fatalf("next request: status=%d headers=%v", next.Code, next.Header())
			}
		})
	}
}
