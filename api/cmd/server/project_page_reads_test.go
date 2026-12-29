package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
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

type projectRosterRows struct {
	members, teams, installations atomic.Int64
}

type projectCountingRows struct {
	driver.Rows
	count *atomic.Int64
}

func (r projectCountingRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil {
		r.count.Add(1)
	}
	return err
}

func (r *projectRosterRows) observe(q string, rows driver.Rows) driver.Rows {
	switch {
	case projectViewerSize(q):
		return projectCountingRows{rows, &r.installations}
	case strings.Contains(q, "ORDER BY lower(u.display_name),u.id"):
		return projectCountingRows{rows, &r.members}
	case strings.Contains(q, "FROM team_memberships m") && strings.Contains(q, "scim_team_memberships"):
		return projectCountingRows{rows, &r.teams}
	}
	return rows
}

func projectViewerSize(q string) bool {
	return strings.Contains(q, "projection_work") && strings.Contains(q, "LEFT JOIN application_installations")
}

// Keep authentication, cached policy, final credential check and page encoder.
// Dispatch the control as a non-GET only after collection authorization.
func projectPageControl(s *server) http.Handler {
	return s.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Method = http.MethodHead
		s.listProjectsConnection(w, r)
	}))
}

func prepareProjectPageFixture(t *testing.T, repo *store.SQLiteStore, workspace string) {
	t.Helper()
	repairFixtureJournal(t, repo)
	if report, err := repo.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("project fixture ready=%t uncovered=%d incomplete=%d error=%v", report.Ready, report.UncoveredWorkspaces, report.IncompleteCollections, err)
	}
	if err := repo.RefreshInstalledMetadataSource(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
}

func TestProjectPageSnapshotReads(t *testing.T) {
	projectPageSnapshotReads(t, 0)
}

func TestProjectPageSnapshotApplications(t *testing.T) {
	projectPageSnapshotReads(t, 3)
}

func projectPageSeedBuiltin(t *testing.T, f scalePlatformFixture) {
	t.Helper()
	key := f.data.Workspace.URLKey
	if _, err := f.repository.EnsureBuiltinApplication(workspaceFixtureContext(t.Context()), key, true); err != nil {
		t.Fatal(err)
	}
	id, err := f.repository.BuiltinAgentUserID(t.Context(), key)
	if err != nil || id == "" {
		t.Fatalf("built-in agent missing: %v", err)
	}
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{key, id})
}

func projectPageSnapshotReads(t *testing.T, apps int) {
	useProductionAggregateLookups(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	db, _, _ := candidatePools(repo, config.Driver)
	f := scaleSmallReadFixture(t, repo, 0)
	client, user := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", f.data.Teams[0].ID)
	f.admin = client
	ws := f.data.Workspace
	if apps > 0 {
		projectPageSeedBuiltin(t, f)
		for _, active := range []bool{true, false} {
			app, err := repo.InstallApplication(workspaceFixtureContext(t.Context()), ws.URLKey, domain.ApplicationInstallation{
				ClientID: idgen.New("project-app-"), Name: "Project reader", Active: active, InstalledBy: f.data.Viewer.ID,
				TeamIDs: []string{f.data.Teams[0].ID}, Scopes: []string{"read"},
			}, "")
			if err != nil {
				t.Fatal(err)
			}
			f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws.URLKey, app.UserID})
		}
	}
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, 798)
	var teamRows int64
	if err := db.QueryRow("SELECT COUNT(*) FROM team_memberships WHERE workspace_id=?", ws.ID).Scan(&teamRows); err != nil {
		t.Fatal(err)
	}
	prepareProjectPageFixture(t, repo, ws.URLKey)
	for _, control := range []bool{true, false} {
		t.Run(fmt.Sprintf("general=%t", control), func(t *testing.T) {
			var tx, stamps, principals, counts atomic.Int64
			var sizes, grants, full, preflight int
			roster := &projectRosterRows{}
			trace := &candidateTrace{project: roster}
			ctx := context.WithValue(t.Context(), candidateTraceKey{}, trace)
			ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if stamps.Load() == 2 {
					switch {
					case projectViewerSize(q):
						sizes++
						want := []any{16 << 10, ws.ID, user.ID, ws.ID}
						if config.Driver == "sqlite" {
							want = append([]any{ws.ID, ws.ID, ws.URLKey}, want...)
						}
						if !strings.Contains(q, "m.user_id=?") || !slices.Equal(args, want) {
							t.Error("viewer preflight bindings")
						}
					case strings.Contains(q, "AS row_count") && strings.Contains(q, "LEFT JOIN team_memberships"):
						preflight++
					case strings.Contains(q, "scim_team_memberships") && strings.Contains(q, "FROM team_memberships m"):
						grants++
						if !control && (!strings.Contains(q, "m.user_id=?") || !slices.Equal(args, []any{ws.ID, user.ID})) {
							t.Error("viewer grant bindings")
						}
					case strings.Contains(q, "team_default_favorite"), strings.Contains(q, "FROM auth_users WHERE id="), strings.Contains(q, "role,status FROM workspace_memberships"), strings.Contains(q, "ORDER BY lower(u.display_name),u.id"):
						full++
					}
				}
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
			handler := f.host.Config.Handler
			if control {
				handler = projectPageControl(f.service)
			}
			handler.ServeHTTP(w, scaleSmallReadRequest(f, "/api/projects?first=5").WithContext(ctx))
			var page connection[domain.Project]
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Nodes) != 5 {
				t.Fatalf("status %d, projects %d", w.Code, len(page.Nodes))
			}
			want, wantTx := 22, int64(2)
			if control {
				want = 28 + apps
				if sizes != 0 || roster.members.Load() != int64(800+apps) || roster.teams.Load() != teamRows {
					t.Errorf("general sizes=%d members=%d teams=%d want %d", sizes, roster.members.Load(), roster.teams.Load(), teamRows)
				}
			} else if sizes != 1 || full != 0 || roster.members.Load() != 0 || roster.teams.Load() != 1 {
				t.Errorf("viewer sizes=%d general queries=%d members=%d teams=%d", sizes, full, roster.members.Load(), roster.teams.Load())
			}
			if !control && roster.installations.Load() != int64(max(1, apps)) {
				t.Errorf("viewer sizing rows=%d with %d applications", roster.installations.Load(), apps)
			}
			if used := repo.MetadataWorkUsedForTesting(); used != 0 {
				t.Errorf("retained %d bytes", used)
			}
			if preflight != 1 || grants != 1 {
				t.Errorf("principal sizes=%d grant queries=%d", preflight, grants)
			}
			switch config.Driver {
			case "mysql":
				wantTx++ // The issue count owns a read transaction.
			case "sqlite":
				want++ // The session profile uses a separate statement.
			}
			trace.mu.Lock()
			defer trace.mu.Unlock()
			if trace.statements != want || tx.Load() != wantTx || stamps.Load() != 9 || principals.Load() != 3 || counts.Load() != 1 {
				t.Fatalf("SELECTs=%d want=%d transactions=%d want=%d stamps=%d principals=%d counts=%d", trace.statements, want, tx.Load(), wantTx, stamps.Load(), principals.Load(), counts.Load())
			}
		})
	}
}

func TestProjectPageSnapshotAuthority(t *testing.T) {
	scaleOptions(t)
	for _, peer := range []bool{false, true} {
		t.Run(fmt.Sprintf("peer=%t", peer), func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			writer := openScaleServerTestStore(t, config)
			db, _, _ := candidatePools(writer, config.Driver)
			f := apiKeyScopeFixture(t, writer)
			ws := f.data.Workspace
			client, user := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", "scope-public", "scope-private")
			otherClient, other := resourceAccessScaleJoin(t, f, "Other", idgen.New("reader-")+"@example.test", "member", "scope-public")
			owner := f.admin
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
			var compared projectPageComparisons
			defer compared.report(t, projectPageComparisons{viewer: 10, fallback: 1})
			check(f.host.Config.Handler, http.StatusOK, true)
			check(handler, http.StatusOK, true)
			for _, stage := range []string{"after admission", "after rollback", "between loads", "generation", "empty", "overflow", "expired session", "changed key"} {
				t.Run(stage, func(t *testing.T) {
					if err := writer.UpdateMemberRole(t.Context(), ws.ID, other.ID, "member"); err != nil {
						t.Fatal(err)
					}
					source := f
					var key domain.APIKey
					var token string
					if stage == "changed key" {
						token, key = apiKeyScopeCredential(t, f, "user", "selected", []string{"scope-public"}, []string{"read"})
						if peer {
							scaleWarmCredential(t, service.store, ws.URLKey, token)
						}
					}
					if stage == "expired session" {
						source.admin = otherClient
					}
					if stage == "overflow" {
						t.Setenv("FLOW_RECORD_SPOOL_MAX_BYTES", "0")
					}
					if err := service.store.ReloadWorkspaceFromSQLForTesting(t.Context(), ws.URLKey); err != nil {
						t.Fatal(err)
					}
					next := func() *http.Request {
						r := scaleSmallReadRequest(source, "/api/projects?first=2")
						if stage == "empty" {
							r.URL.RawQuery += "&teamId=absent"
						}
						if token != "" {
							r.Header.Del("Cookie")
							r.Header.Set("Authorization", "Bearer "+token)
						}
						return r
					}
					// Compare on the same installed state before changing authority.
					path := projectPageViewer
					if stage == "changed key" {
						path = projectPageGeneral
					}
					page := compared.compare(t, service, next, path)
					if (len(page.Nodes) == 0) != (stage == "empty") {
						t.Fatalf("before change: nodes=%d", len(page.Nodes))
					}
					var moved bool
					var attempt error
					var stamps int
					var queries projectPageQueries
					want := store.ErrResourceAccessChanged
					change := func() {
						moved = true
						var err error
						switch stage {
						case "generation":
							var previous string
							if err := db.QueryRow("SELECT generation FROM record_journal_mode WHERE id=1").Scan(&previous); err != nil {
								t.Fatal(err)
							}
							const rotate = "UPDATE record_journal_mode SET generation=? WHERE id=1"
							t.Cleanup(func() {
								if _, err := db.Exec(rotate, previous); err != nil {
									t.Error(err)
								}
							})
							_, err = db.Exec(rotate, idgen.New("rjg-"))
						case "expired session":
							_, err = db.Exec("UPDATE auth_sessions SET expires_at='2000-01-01T00:00:00Z' WHERE user_id=?", other.ID)
							want = store.ErrAuthForbidden
						case "changed key":
							authRequest[struct{}](t, owner, http.MethodDelete, f.host.URL+"/api/api-keys/"+key.ID, nil, ws.URLKey, http.StatusNoContent)
						default:
							if stage == "after admission" {
								want = store.ErrAccessPolicyMoved
							}
							err = writer.UpdateMemberRole(t.Context(), ws.ID, other.ID, "admin")
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					h := service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if stage == "after admission" {
							change()
						}
						ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
							queries.observe(q)
							if projectPageStamp(q) {
								stamps++
								if !moved && (stage == "after rollback" && stamps == 2 || stage == "between loads" && stamps == 4 || stage == "changed key" && stamps == 3) {
									change()
								}
							}
							if !moved && strings.Contains(q, "s.user_id,s.expires_at,u.active") {
								change()
							}
						})
						attempt = service.tryBoundedResourceConnection(w, r.WithContext(ctx), ws.URLKey, "projects")
					}))
					w := httptest.NewRecorder()
					h.ServeHTTP(w, next())
					expected := projectPageQueries{viewer: 1, grants: 1}
					if stage == "after admission" || stage == "changed key" {
						expected = projectPageQueries{sized: 1, full: 1}
					}
					if !moved || !errors.Is(attempt, want) || w.Body.Len() != 0 || service.store.MetadataWorkUsedForTesting() != 0 || queries != expected {
						t.Fatalf("moved=%t error=%v bytes=%d stamps=%d queries=%+v want=%+v", moved, attempt, w.Body.Len(), stamps, queries, expected)
					}
					if stage == "expired session" {
						prepareProjectPageFixture(t, writer, ws.URLKey)
					}
					w = httptest.NewRecorder()
					handler.ServeHTTP(w, next())
					if stage == "expired session" || stage == "changed key" {
						if w.Code != 401 && w.Code != 403 || strings.Contains(w.Body.String(), "scope-project") {
							t.Fatalf("credential status %d", w.Code)
						}
					} else {
						var page connection[domain.Project]
						if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || (len(page.Nodes) == 0) != (stage == "empty") {
							t.Fatalf("next status %d nodes=%d", w.Code, len(page.Nodes))
						}
					}
				})
			}
			for _, change := range []string{"during count", "narrow grants", "remove member"} {
				if err := service.store.RefreshInstalledMetadataSource(t.Context(), ws.URLKey); err != nil {
					t.Fatal(err)
				}
				compared.compare(t, service, request, projectPageViewer)
				duringCount := change == "during count"
				wantStamps, wantCounts := 2, 0
				if duringCount {
					wantStamps, wantCounts = 3, 1
				}
				var moved bool
				var stamps, principals, counts int
				var queries projectPageQueries
				var attempt error
				// Observe one attempt before the HTTP retry loop can resolve a new policy.
				h := service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
						queries.observe(q)
						switch {
						case projectPageStamp(q):
							stamps++
						case projectPageCount(q):
							counts++
						case projectViewerSize(q):
							if principals != 1 {
								t.Fatalf("viewer projection after %d principals", principals)
							}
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
					queries != (projectPageQueries{viewer: 1, grants: 1}) || stamps != wantStamps || principals != 2 || counts != wantCounts {
					t.Fatalf("%s moved=%t attempt=%v bytes=%d stamps=%d principals=%d counts=%d queries=%+v", change, moved, attempt, w.Body.Len(), stamps, principals, counts, queries)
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

type projectCountCheckKey struct{}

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
	var singleBatchTx int64
	if config.Driver == "mysql" {
		singleBatchTx = 1
	}
	for _, tc := range []struct {
		distinct                  int
		duplicate, borrowed, fail bool
		queries, transactions     int64
	}{
		{0, false, false, false, 0, 0},
		{1, false, false, false, 1, singleBatchTx},
		{500, false, false, false, 1, singleBatchTx},
		{500, true, false, false, 1, singleBatchTx},
		{501, false, false, false, 2, 1},
		{1, false, true, false, 1, 0},
		{501, false, true, false, 2, 0},
		{1, false, false, true, 1, singleBatchTx},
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
				ctx = context.WithValue(ctx, projectCountCheckKey{}, func(string) error { return wantErr })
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
			if err != nil || projects[0].IssueCount != 2 || tx.Load() != 1 || queries.Load() != 1 {
				t.Fatalf("error=%v count=%d starts=%d queries=%d", err, projects[0].IssueCount, tx.Load(), queries.Load())
			}
		})
	}
}

func TestProjectPageCountReadContract(t *testing.T) {
	scaleOptions(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	other, _, _ := candidatePools(writer, config.Driver)
	f := apiKeyScopeFixture(t, writer)
	query := store.IssueRecordQuery{Workspace: f.data.Workspace.URLKey}

	t.Run("cancelled empty IDs", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		page := []domain.Project{{IssueCount: 17}}
		err := writer.RefreshProjectPageIssueCounts(ctx, query, page)
		if !errors.Is(err, context.Canceled) || page[0].IssueCount != 17 {
			t.Fatalf("error=%v count=%d", err, page[0].IssueCount)
		}
	})
	if config.Driver != "mysql" {
		return
	}

	// Keep the count session independent of the fixture server and its writes.
	reader := openScaleServerTestStore(t, config)
	db, _, _ := candidatePools(reader, config.Driver)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	count := func(t *testing.T, ctx context.Context) {
		t.Helper()
		page := []domain.Project{{ID: "scope-project"}}
		err := reader.RefreshProjectPageIssueCounts(ctx, query, page)
		if err != nil || page[0].IssueCount != 2 {
			t.Fatalf("error=%v count=%d, want two committed issues", err, page[0].IssueCount)
		}
	}
	t.Run("statement deadline and interruption tag", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var q string
		check := func(sql string) error {
			q = sql
			return nil
		}
		count(t, context.WithValue(ctx, projectCountCheckKey{}, check))
		if !strings.HasPrefix(q, "SELECT /*+ MAX_EXECUTION_TIME(") || !strings.Contains(q, "/* flow-read ") {
			t.Fatal("expected a bounded, tagged count at the driver")
		}
		if !strings.HasSuffix(q, " GROUP BY CAST(i.project_id AS BINARY)") {
			t.Fatal("expected a single count grouped by exact project ID")
		}
	})
	t.Run("proxy without session variables", func(t *testing.T) {
		check := func(sql string) error {
			if strings.Contains(strings.ToLower(sql), "@@session.") {
				return errors.New("session variables unavailable in projected results")
			}
			return nil
		}
		count(t, context.WithValue(t.Context(), projectCountCheckKey{}, check))
	})
	t.Run("next transaction isolation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		tx, err := other.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		res, err := tx.ExecContext(ctx, "UPDATE issue_records SET archived=1 WHERE workspace_key=? AND id='scope-child' AND archived=0", query.Workspace)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("fixture rows=%d error=%v", n, err)
		}
		if _, err := db.ExecContext(ctx, "SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ UNCOMMITTED"); err != nil {
			t.Fatal(err)
		}
		count(t, ctx)
	})
	t.Run("autocommit off", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, "SET autocommit=0"); err != nil {
			t.Fatal(err)
		}
		defer db.SetMaxIdleConns(0)
		count(t, ctx)
		if _, err := db.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"); err != nil {
			t.Fatalf("count did not release the transaction: %v", err)
		}
	})
}

func TestProjectPageViewerWork(t *testing.T) {
	useProductionAggregateLookups(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	db, _, _ := candidatePools(repo, config.Driver)
	f := scaleSmallReadFixture(t, repo, 0)
	ws := f.data.Workspace
	client, user := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", f.data.Teams[0].ID)
	f.admin = client
	measure := func(grants int64, exhaust bool) int {
		t.Helper()
		if err := repo.RefreshInstalledMetadataSource(t.Context(), ws.URLKey); err != nil {
			t.Fatal(err)
		}
		roster := &projectRosterRows{}
		ctx := context.WithValue(t.Context(), candidateTraceKey{}, &candidateTrace{project: roster})
		var start, held, sizes int
		var attempt error
		h := f.service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var restore func()
			defer func() {
				if restore != nil {
					restore()
				}
			}()
			observed := store.WithSQLStatementObserver(r.Context(), func(q string) {
				switch {
				case strings.Contains(q, "AS row_count") && strings.Contains(q, "LEFT JOIN team_memberships"):
					// Native policy is already owned. Count only the additional work
					// still held at the first check after rollback.
					start = repo.MetadataWorkUsedForTesting()
				case projectViewerSize(q):
					sizes++
					if exhaust {
						restore = repo.SetMetadataWorkLimitForTesting(1)
					}
				case projectPageStamp(q) && start > 0 && held == 0:
					held = repo.MetadataWorkUsedForTesting() - start
				}
			})
			attempt = f.service.tryBoundedResourceConnection(w, r.WithContext(observed), ws.URLKey, "projects")
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, scaleSmallReadRequest(f, "/api/projects?first=5").WithContext(ctx))
		if used := repo.MetadataWorkUsedForTesting(); used != 0 || sizes != 1 || roster.members.Load() != 0 {
			t.Errorf("work left=%d sizes=%d member rows=%d", used, sizes, roster.members.Load())
		}
		if exhaust {
			if !errors.Is(attempt, store.ErrMetadataWorkBudget) || w.Body.Len() != 0 || roster.teams.Load() != 0 {
				t.Fatalf("exhausted: %v, bytes=%d rows=%d", attempt, w.Body.Len(), roster.teams.Load())
			}
		} else if attempt != nil || w.Code != 200 || held <= 0 || roster.teams.Load() != grants {
			t.Errorf("attempt=%v status=%d held=%d grants=%d want=%d", attempt, w.Code, held, roster.teams.Load(), grants)
		}
		return held
	}
	base := measure(1, false)
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, 256)
	prepareProjectPageFixture(t, repo, ws.URLKey)
	if more := measure(1, false); more != base {
		t.Errorf("unrelated members changed retained work from %d to %d", base, more)
	}
	for i := range 12 {
		if _, err := db.Exec("INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member','2026-01-01')", ws.ID, fmt.Sprintf("other-%02d", i), user.ID); err != nil {
			t.Fatal(err)
		}
	}
	prepareProjectPageFixture(t, repo, ws.URLKey)
	if more := measure(13, false); more-base < 12*(2*4096+32*(len(user.ID)+len(user.Email))) {
		t.Errorf("principal and team work grew by only %d", more-base)
	}
	measure(13, true)
	beforeApps := measure(13, false)
	projectPageSeedBuiltin(t, f)
	if held := measure(13, false); held-beforeApps < 256<<10 {
		t.Fatalf("installation work not held through rollback: before=%d after=%d", beforeApps, held)
	}
	measure(13, true)
}

func TestProjectPagePeerInstallation(t *testing.T) {
	useProductionAggregateLookups(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := scaleSmallReadFixture(t, writer, 0)
	ctx, ws, team := t.Context(), f.data.Workspace.URLKey, f.data.Teams[0].ID
	member, _ := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", team)
	projectPageSeedBuiltin(t, f)
	prepareProjectPageFixture(t, writer, ws)
	// The two servers share SQL but have no invalidation channel.
	replica := &server{store: openScaleServerTestStore(t, config), uploadPath: t.TempDir()}
	handler := newTestHandler(t, replica)
	if err := replica.stopDeliveryScheduler(ctx); err != nil {
		t.Fatal(err)
	}
	state := func(current bool) store.PeerWorkspaceState {
		t.Helper()
		st, err := replica.store.WorkspacePeerState(ctx, ws)
		if err != nil || st.Current != current {
			t.Fatalf("peer current=%t want=%t revision=%d installed=%d error=%v", st.Current, current, st.MetadataRevision, st.InstalledRevision, err)
		}
		return st
	}
	read := func(current bool, id string) string {
		t.Helper()
		var queries projectPageQueries
		observed := store.WithSQLStatementObserver(ctx, queries.observe)
		source := f
		source.admin = member
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, scaleSmallReadRequest(source, "/api/projects?first=100").WithContext(observed))
		var page connection[domain.Project]
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || !slices.ContainsFunc(page.Nodes, func(p domain.Project) bool { return p.ID == id }) {
			t.Fatalf("status=%d, expected project %q", w.Code, id)
		}
		want := projectPageQueries{sized: 1, full: 1}
		if current {
			want = projectPageQueries{viewer: 1, grants: 1}
		}
		if queries != want || replica.store.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("current=%t queries=%+v want=%+v", current, queries, want)
		}
		return w.Body.String()
	}
	read(true, "p03-target")
	before := state(true)
	created := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{"name": "Committed on writer", "teamIds": []string{team}}, ws, http.StatusCreated)
	lag := state(false)
	if lag.Head <= before.Head || lag.InstalledRevision != before.InstalledRevision || lag.MetadataRevision <= lag.InstalledRevision {
		t.Fatalf("journal head %d -> %d, installed %d -> %d, current revision %d", before.Head, lag.Head, before.InstalledRevision, lag.InstalledRevision, lag.MetadataRevision)
	}
	recovered := read(false, created.ID)
	state(false)
	if err := replica.store.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	state(true)
	if read(true, created.ID) != recovered {
		t.Fatal("installation changed the recovered project page")
	}
}
