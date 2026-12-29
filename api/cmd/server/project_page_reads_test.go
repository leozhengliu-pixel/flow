package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func projectPageStamp(q string) bool {
	return strings.Contains(q, "workspace_authz_epochs") && strings.Contains(q, "workspace_cache_revisions")
}

func projectPagePrincipal(q string) bool {
	return strings.HasPrefix(q, "SELECT u.id,u.email") && strings.Contains(q, "LEFT JOIN team_memberships")
}

func projectPageCount(q string) bool {
	return strings.Contains(q, "COUNT(*) FROM issue_records i") && strings.Contains(q, "GROUP BY")
}

func TestProjectPageSnapshotReads(t *testing.T) {
	useProductionAggregateLookups(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	candidatePools(repo, config.Driver)
	f := scaleSmallReadFixture(t, repo, 0)
	f.admin, _ = resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", f.data.Teams[0].ID)
	if err := repo.RefreshInstalledMetadataSource(t.Context(), f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	var tx, stamps, principals, counts atomic.Int64
	trace := &candidateTrace{}
	ctx := context.WithValue(t.Context(), candidateTraceKey{}, trace)
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		switch {
		case projectPageStamp(q):
			stamps.Add(1)
		case projectPagePrincipal(q):
			// Both projection principals still run under the directory's one stamp.
			if n := principals.Add(1); stamps.Load() != min(n, 2) || tx.Load() != min(n, 2) {
				t.Errorf("principal %d at stamp %d, transaction %d", n, stamps.Load(), tx.Load())
			}
		case projectPageCount(q):
			counts.Add(1)
			if stamps.Load() != 3 {
				t.Errorf("expected admission, projection and post-rollback checks before counts, got %d", stamps.Load())
			}
		}
	})
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, scaleSmallReadRequest(f, "/api/projects?first=5").WithContext(ctx))
	var page connection[domain.Project]
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Nodes) != 5 {
		t.Fatalf("status %d, projects %d", w.Code, len(page.Nodes))
	}
	want := 28
	if config.Driver == "sqlite" {
		want++ // The session profile uses a separate statement.
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if trace.statements != want || tx.Load() != 2 || stamps.Load() != 9 || principals.Load() != 3 || counts.Load() != 1 {
		t.Fatalf("SELECTs=%d want=%d transactions=%d stamps=%d principals=%d counts=%d", trace.statements, want, tx.Load(), stamps.Load(), principals.Load(), counts.Load())
	}
}

func TestProjectPageSnapshotAuthority(t *testing.T) {
	scaleOptions(t)
	for _, peer := range []bool{false, true} {
		t.Run(fmt.Sprintf("peer=%t", peer), func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			writer := openScaleServerTestStore(t, config)
			f := apiKeyScopeFixture(t, writer)
			ws := f.data.Workspace
			client, user := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", "scope-public", "scope-private")
			f.admin = client
			service := f.service
			handler := f.host.Config.Handler
			if peer {
				// Two independent servers share SQL without an invalidation channel.
				service = &server{store: openScaleServerTestStore(t, config), uploadPath: t.TempDir()}
				handler = newTestHandler(t, service)
				if err := service.stopDeliveryScheduler(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			request := func() *http.Request { return scaleSmallReadRequest(f, "/api/projects?first=100") }
			check := func(h http.Handler, want int, private bool) {
				t.Helper()
				w := httptest.NewRecorder()
				h.ServeHTTP(w, request())
				body := w.Body.String()
				if w.Code != want || strings.Contains(body, "scope-hidden-project") != private ||
					strings.Contains(body, "scope-project") != (want == http.StatusOK) {
					t.Fatalf("status %d, want %d with private project=%t", w.Code, want, private)
				}
			}
			check(f.host.Config.Handler, http.StatusOK, true)
			check(handler, http.StatusOK, true)
			for _, change := range []string{"during count", "narrow grants", "remove member"} {
				duringCount := change == "during count"
				wantStamps, wantCounts := 2, 0
				if duringCount {
					wantStamps, wantCounts = 3, 1
				}
				var moved bool
				var stamps, principals, counts int
				var attempt error
				// Observe one attempt before the HTTP retry loop can resolve a new policy.
				h := service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
						switch {
						case projectPageStamp(q):
							stamps++
						case projectPageCount(q):
							counts++
						case projectPagePrincipal(q):
							principals++
						}
						if !moved && (duringCount && projectPageCount(q) || !duringCount && strings.Contains(q, "projection_work")) {
							if stamps != wantStamps-1 {
								t.Fatalf("%s at stamp %d", change, stamps)
							}
							var err error
							if change == "remove member" {
								err = writer.RemoveMember(t.Context(), ws.ID, user.ID)
							} else {
								err = writer.SetTeamMembership(t.Context(), ws.ID, "scope-private", user.ID, "member", false)
							}
							if err != nil {
								t.Fatal(err)
							}
							moved = true
						}
					})
					attempt = service.tryBoundedResourceConnection(w, r.WithContext(ctx), ws.URLKey, "projects")
				}))
				w := httptest.NewRecorder()
				h.ServeHTTP(w, request())
				if !moved || !errors.Is(attempt, store.ErrResourceAccessChanged) || w.Body.Len() != 0 ||
					stamps != wantStamps || principals != 2 || counts != wantCounts {
					t.Fatalf("%s moved=%t attempt=%v bytes=%d stamps=%d principals=%d counts=%d", change, moved, attempt, w.Body.Len(), stamps, principals, counts)
				}
				if change == "remove member" {
					check(handler, http.StatusForbidden, false)
				} else {
					check(handler, http.StatusOK, false)
				}
				if duringCount {
					if err := writer.SetTeamMembership(t.Context(), ws.ID, "scope-private", user.ID, "member", true); err != nil {
						t.Fatal(err)
					}
					check(handler, http.StatusOK, true)
				}
			}
		})
	}
}

type projectCountFailureKey struct{}

func TestProjectPageCountBatches(t *testing.T) {
	scaleOptions(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	db, _, _ := candidatePools(repo, config.Driver)
	f := apiKeyScopeFixture(t, repo)
	workspace := f.data.Workspace.URLKey
	access, err := repo.ResolveAccess(t.Context(), workspace, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		distinct                  int
		duplicate, borrowed, fail bool
		queries, transactions     int64
	}{
		{0, false, false, false, 0, 0},
		{1, false, false, false, 1, 0},
		{500, false, false, false, 1, 0},
		{500, true, false, false, 1, 0},
		{501, false, false, false, 2, 1},
		{1, false, true, false, 1, 0},
		{501, false, true, false, 2, 0},
		{1, false, false, true, 1, 0},
	} {
		t.Run(fmt.Sprintf("%d/duplicate=%t/borrowed=%t/error=%t", tc.distinct, tc.duplicate, tc.borrowed, tc.fail), func(t *testing.T) {
			var projects []domain.Project
			for i := range tc.distinct {
				id := fmt.Sprintf("empty-%03d", i)
				if i == 0 {
					id = "scope-project" // Sorts into the second batch at 501.
				}
				projects = append(projects, domain.Project{ID: id, IssueCount: 17})
			}
			if tc.duplicate {
				projects = append(projects, projects[0])
			}
			ctx := t.Context()
			if tc.borrowed {
				read, err := repo.BeginIssueReadSnapshot(ctx, workspace)
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				ctx = read.Context()
			}
			var tx, queries atomic.Int64
			ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				if projectPageCount(q) {
					queries.Add(1)
				}
			})
			var wantErr error
			if tc.fail {
				wantErr = errors.New("project count failed")
				ctx = context.WithValue(ctx, projectCountFailureKey{}, wantErr)
			}
			err := repo.CountProjectPage(ctx, access, projects)
			if !errors.Is(err, wantErr) || queries.Load() != tc.queries || tx.Load() != tc.transactions {
				t.Fatalf("error=%v queries=%d starts=%d", err, queries.Load(), tx.Load())
			}
			for _, p := range projects {
				want := 0
				if tc.fail {
					want = 17
				} else if p.ID == "scope-project" {
					want = 2
				}
				if p.IssueCount != want {
					t.Errorf("%s count=%d want=%d", p.ID, p.IssueCount, want)
				}
			}
		})
	}
	if config.Driver == "mysql" {
		t.Run("session isolation", func(t *testing.T) {
			// Use this fixture's only connection for the session change and the count.
			db.SetMaxOpenConns(1)
			defer db.SetMaxOpenConns(config.MaxOpenConns)
			if _, err := db.Exec("SET SESSION TRANSACTION ISOLATION LEVEL READ UNCOMMITTED"); err != nil {
				t.Fatal(err)
			}
			defer db.SetMaxIdleConns(0)
			var tx, queries atomic.Int64
			ctx := store.WithSQLTransactionCountForTesting(t.Context(), &tx)
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				if projectPageCount(q) {
					queries.Add(1)
				}
			})
			projects := []domain.Project{{ID: "scope-project"}}
			err := repo.CountProjectPage(ctx, access, projects)
			if err != nil || projects[0].IssueCount != 2 || tx.Load() != 1 || queries.Load() != 2 {
				t.Fatalf("error=%v count=%d starts=%d queries=%d", err, projects[0].IssueCount, tx.Load(), queries.Load())
			}
		})
	}
}
