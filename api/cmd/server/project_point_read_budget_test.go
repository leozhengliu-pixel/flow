package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// projectPointReadCost is one measured single-project request, averaged over a
// few warm runs. The request covers authorization and handler; the handler
// part is what each route does after authorization.
type projectPointReadCost struct {
	sql, handlerSQL         int
	allocs, handlerAllocs   uint64
	handlerDecodeAllocs     uint64 // handler allocations above projectPointRaceBufferBytes
	elapsed, handlerElapsed time.Duration
}

// projectPointRaceBufferBytes is the largest fixed read buffer of the installed
// source's framed reads: metadataLogicalCursor.child's 16-byte header (uint
// reads 8 bytes, byte 1).
//
// Under -race those buffers live on the heap. syscall.Pread reports what it
// read with internal/race.WriteRange, a bodyless linkname without
// //go:noescape, so escape analysis lets every buffer that can reach
// os.File.ReadAt escape, and the cursor's reads can (through
// metadataLogicalStorage.ReadAt). `go build -race -gcflags=-m` reports "moved
// to heap" for those three buffers; a plain build keeps them on the stack.
// The updates handler finds the selected project's list in the installed
// projectUpdates map by reading each entry's framed key and value headers
// (MapEntries, no decoding), so a race build adds about three such allocations
// per unrelated project (the windowed route visits the list twice: six) that
// a plain build does not have. Decoding a record allocates its value, the
// record struct, its strings and slices, in larger size classes.
const projectPointRaceBufferBytes = 16

// projectPointDecodeMallocs counts the allocations of the size classes above
// projectPointRaceBufferBytes. ReadMemStats flushes every mcache first, so the
// per-class counts are exact.
func projectPointDecodeMallocs(stats *runtime.MemStats) uint64 {
	var count uint64
	for _, class := range stats.BySize {
		if class.Size > projectPointRaceBufferBytes {
			count += class.Mallocs
		}
	}
	return count
}

// TestScaleProjectPointReadBudget measures project detail, updates (plain and
// windowed) and history for one project as the workspace gains unrelated
// projects and then unrelated teams. Unrelated projects add no SQL to any
// request. Unrelated teams add only the authorization's paged team policy
// reads, the same for every route, and no handler SQL. The update and history
// handlers do no more decoding for the larger workspace: they read the
// selected project, its updates and the viewer's authority, never the
// workspace's other records.
func TestScaleProjectPointReadBudget(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_RECORD_ACCESS", "on")
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{41}, 32)))
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		workspace := f.data.Workspace.URLKey
		prefix := idgen.New("point-budget-")
		projectID := prefix + "project"
		team := f.data.Teams[0].ID
		at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
		if err := repo.MutateWorkspace(t.Context(), workspace, "scale_p21.point_budget_seed", "", nil, func(data *domain.Bootstrap) error {
			data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "Budget project", TeamIDs: []string{team}, Status: data.ProjectStatuses[0]})
			for index := range 6 {
				data.ProjectUpdates[projectID] = append(data.ProjectUpdates[projectID], domain.ProjectUpdate{
					ID: fmt.Sprintf("%supdate-%d", prefix, index), ProjectID: projectID, Body: strings.Repeat("Update body. ", 40), Health: "onTrack",
					User: data.Viewer, CreatedAt: at.Add(-time.Duration(index) * time.Hour),
					Snapshot: &domain.PulseSnapshot{Status: "Started", Lead: strings.Repeat("Snapshot lead. ", 400)},
				})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.AppendAuditEntries(t.Context(), f.data.Workspace.ID, domain.AuditLogEntry{ID: prefix + "audit", Actor: f.data.Viewer, Action: "updated", ResourceType: "project", ResourceID: projectID, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
		probe, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_, token, err := repo.Login(t.Context(), f.data.Viewer.Email, "p03-fixture-password")
		if err != nil {
			t.Fatal(err)
		}
		routes := []struct{ name, path string }{
			{"detail", "/api/projects/" + projectID},
			{"updates", "/api/projects/" + projectID + "/updates"},
			{"updates-window", "/api/projects/" + projectID + "/updates?window=1&limit=2"},
			{"history", "/api/projects/" + projectID + "/history"},
		}
		measure := func(t *testing.T, path string) projectPointReadCost {
			t.Helper()
			var cost projectPointReadCost
			const runs = 4
			for run := 0; run <= runs; run++ {
				request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
				request.Header.Set("X-Workspace-Key", workspace)
				request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
				request = request.WithContext(context.WithValue(store.ContextWithActor(request.Context(), f.data.Viewer), authUserContextKey{}, f.data.Viewer))
				request, release := beginRequestResourceReads(request)
				statements, handlerPhase, handlerStatements := 0, false, 0
				request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(string) {
					statements++
					if handlerPhase {
						handlerStatements++
					}
				}))
				service := &server{store: probe}
				mux := http.NewServeMux()
				mux.HandleFunc("GET /api/projects/{id}", service.getProjectRecord)
				mux.HandleFunc("GET /api/projects/{id}/updates", service.listProjectUpdates)
				mux.HandleFunc("GET /api/projects/{id}/history", service.projectHistory)
				w := httptest.NewRecorder()
				var start, authorized, done runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&start)
				began := time.Now()
				if !service.authorizeWorkspaceRequest(w, request, f.data.Viewer) {
					release()
					t.Fatalf("%s was not authorized: %d %s", path, w.Code, w.Body.String())
				}
				handlerBegan := time.Now()
				runtime.ReadMemStats(&authorized)
				handlerPhase = true
				mux.ServeHTTP(w, request)
				ended := time.Now()
				runtime.ReadMemStats(&done)
				release()
				if w.Code != http.StatusOK {
					t.Fatalf("%s returned %d: %.300s", path, w.Code, w.Body.String())
				}
				if probe.MetadataWorkUsedForTesting() != 0 || probe.WorkspaceMetadataDecodes() != 0 {
					t.Fatalf("%s retained metadata work or decoded the whole workspace", path)
				}
				if run == 0 {
					continue // Warm caches and prepared statements.
				}
				cost.sql += statements
				cost.handlerSQL += handlerStatements
				cost.allocs += done.Mallocs - start.Mallocs
				cost.handlerAllocs += done.Mallocs - authorized.Mallocs
				cost.handlerDecodeAllocs += projectPointDecodeMallocs(&done) - projectPointDecodeMallocs(&authorized)
				cost.elapsed += ended.Sub(began)
				cost.handlerElapsed += ended.Sub(handlerBegan)
			}
			cost.sql /= runs
			cost.handlerSQL /= runs
			cost.allocs /= runs
			cost.handlerAllocs /= runs
			cost.handlerDecodeAllocs /= runs
			cost.elapsed /= runs
			cost.handlerElapsed /= runs
			return cost
		}
		measureAll := func(t *testing.T) map[string]projectPointReadCost {
			costs := map[string]projectPointReadCost{}
			for _, route := range routes {
				costs[route.name] = measure(t, route.path)
			}
			return costs
		}
		grow := func(t *testing.T, event string, mutate func(*domain.Bootstrap)) {
			t.Helper()
			if err := repo.MutateWorkspace(t.Context(), workspace, event, "", nil, func(data *domain.Bootstrap) error {
				mutate(data)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
		}
		// The handler owns no work proportional to unrelated records; a small
		// constant slack absorbs runtime bookkeeping between runs. A plain
		// build counts every handler allocation. A race build counts those
		// above projectPointRaceBufferBytes: its framed-read buffers are heap
		// allocations only the race instrumentation makes, while any decoded
		// record still allocates above that size.
		flatHandler := func(t *testing.T, name string, small, large projectPointReadCost) {
			t.Helper()
			if large.handlerSQL != small.handlerSQL {
				t.Errorf("%s handler issued %d SQL statements, %d before", name, large.handlerSQL, small.handlerSQL)
			}
			before, after, kind := small.handlerAllocs, large.handlerAllocs, "allocations"
			if raceDetector {
				before, after, kind = small.handlerDecodeAllocs, large.handlerDecodeAllocs, fmt.Sprintf("allocations above %d bytes", projectPointRaceBufferBytes)
			}
			if name != "detail" && after > before+before/20+64 {
				t.Errorf("%s handler %s grew from %d to %d", name, kind, before, after)
			}
		}
		report := func(t *testing.T, phase, name string, small, large projectPointReadCost) {
			t.Logf("%s %s: request SQL %d -> %d, allocations %d -> %d, time %s -> %s; handler SQL %d -> %d, allocations %d -> %d (above %d bytes %d -> %d), time %s -> %s",
				phase, name, small.sql, large.sql, small.allocs, large.allocs, small.elapsed, large.elapsed,
				small.handlerSQL, large.handlerSQL, small.handlerAllocs, large.handlerAllocs,
				projectPointRaceBufferBytes, small.handlerDecodeAllocs, large.handlerDecodeAllocs, small.handlerElapsed, large.handlerElapsed)
		}
		baseline := measureAll(t)

		const unrelatedProjects, unrelatedTeams = 240, 240
		grow(t, "scale_p21.point_budget_projects", func(data *domain.Bootstrap) {
			for index := range unrelatedProjects {
				id := fmt.Sprintf("%sunrelated-%03d", prefix, index)
				data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Unrelated project " + id, Description: strings.Repeat("Unrelated description. ", 20),
					TeamIDs: []string{team}, Status: data.ProjectStatuses[0]})
				data.ProjectUpdates[id] = []domain.ProjectUpdate{{ID: id + "-update", ProjectID: id, Body: "Unrelated update", User: data.Viewer, CreatedAt: at,
					Snapshot: &domain.PulseSnapshot{Status: "Started", Lead: strings.Repeat("Unrelated snapshot. ", 100)}}}
			}
		})
		projects := measureAll(t)
		for _, route := range routes {
			t.Run("projects/"+route.name, func(t *testing.T) {
				small, large := baseline[route.name], projects[route.name]
				report(t, fmt.Sprintf("+%d projects", unrelatedProjects), route.name, small, large)
				if large.sql != small.sql {
					t.Errorf("%s issued %d SQL statements with unrelated projects, %d without", route.name, large.sql, small.sql)
				}
				flatHandler(t, route.name, small, large)
			})
		}

		// Public, private and nested teams the viewer does not belong to.
		grow(t, "scale_p21.point_budget_teams", func(data *domain.Bootstrap) {
			var parent string
			for index := range unrelatedTeams {
				id := fmt.Sprintf("%steam-%03d", prefix, index)
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("U%03d", index), Name: "Unrelated team " + id, Private: index%3 == 1})
				settings := domain.TeamSettings{TeamID: id}
				if index%3 == 2 {
					settings.ParentTeamID = parent
				}
				data.TeamSettings[id] = settings
				parent = id
			}
		})
		teams := measureAll(t)
		growth := -1
		for _, route := range routes {
			t.Run("teams/"+route.name, func(t *testing.T) {
				small, large := projects[route.name], teams[route.name]
				report(t, fmt.Sprintf("+%d teams", unrelatedTeams), route.name, small, large)
				flatHandler(t, route.name, small, large)
				// Authorization reads the team policy in pages; that is the
				// only SQL unrelated teams add, and every route shares it.
				if growth < 0 {
					growth = large.sql - small.sql
				} else if large.sql-small.sql != growth {
					t.Errorf("%s gained %d SQL statements with unrelated teams, other routes %d", route.name, large.sql-small.sql, growth)
				}
			})
		}
	}
}
