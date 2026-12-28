package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type detailReferenceFixture struct {
	referenceFixture
	handler http.Handler
	links   map[string][]string
}

func detailProjectID(i int) string { return fmt.Sprintf("reference-project-%04d", i) }

func seedDetailReferences(t *testing.T, issues, projects, members int) detailReferenceFixture {
	t.Helper()
	enableLocalStoreShadowTest(t)
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := seedReferenceRows(t, issues, projects, members, referenceSeedOptions{config: &cfg})
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Keep this server at the preceding revision. A current initiative
	// reads its installed graph and would measure no SQL references.
	reader := &server{store: openScaleServerTestStore(t, cfg), uploadPath: t.TempDir()}
	handler := newTestHandler(t, reader)
	if err := reader.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	links := map[string][]string{}
	ws := f.data.Workspace.URLKey
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	err := f.repository.MutateWorkspace(ctx, ws, "test.detail", "", nil, func(d *domain.Bootstrap) error {
		for i, n := range []int{5, 50, 200} {
			// Link to other projects in reverse key order.
			ids := make([]string, n)
			for j := range ids {
				ids[j] = detailProjectID(projects - 1 - j)
			}
			id := detailProjectID(i)
			for j := range d.Projects {
				if d.Projects[j].ID == id {
					d.Projects[j].DependencyIDs = ids
				}
			}
			links["/api/projects/"+id] = ids
			initiative := fmt.Sprintf("detail-initiative-%d", n)
			d.Initiatives = append(d.Initiatives, domain.Initiative{ID: initiative, Name: initiative, Creator: d.Viewer, LeadTeamID: d.Teams[0].ID, ProjectIDs: ids})
			links["/api/initiatives/"+initiative] = ids
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if report, err := f.repository.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !f.repository.RecordJournalReady() {
		t.Fatalf("detail fixture not ready: %v", err)
	}
	if err := f.repository.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if f.db.driver == "postgres" {
		if _, err := f.db.Exec("ANALYZE workspace_metadata_records, record_versions"); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'", ws).Scan(&count); err != nil || count != projects {
		t.Fatalf("project rows=%d want=%d err=%v", count, projects, err)
	}
	if state, err := reader.store.WorkspacePeerState(ctx, ws); err != nil || state.Current {
		t.Fatalf("expected preceding revision: %v", err)
	}
	return detailReferenceFixture{f, handler, links}
}

type detailSQL struct {
	count, rows, keyBytes, keys map[string]int
	driver                      map[string]time.Duration
}

func detailGroup(q string, args []any) string {
	switch {
	case strings.Contains(q, "field='projects'") && strings.Contains(q, "teamIds"):
		return "references"
	case strings.Contains(q, "field='initiativeRelations'"):
		return "relations"
	case strings.Contains(q, "field='favorites'"):
		return "favorites"
	case strings.HasPrefix(q, "SELECT LENGTH(data),CASE WHEN LENGTH(data)<=") && strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?"):
		return "canonical"
	case strings.HasPrefix(q, "SELECT CASE WHEN EXISTS(SELECT 1 FROM record_journal_coverage"):
		return "coverage"
	case strings.Contains(q, " FROM record_versions WHERE "):
		return "version"
	case strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND ") && len(args) > 2 && args[1] == "projects" && strings.Contains(q, "teamIds"):
		if strings.HasPrefix(q, "SELECT COUNT(*),COALESCE(SUM(") {
			return "preflight"
		}
		return "links"
	}
	return "other"
}

func (f detailReferenceFixture) checkDetail(t *testing.T, path string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s HTTP %d: %s", path, w.Code, w.Body)
	}
	var body struct {
		DependencyIDs []string `json:"dependencyIds"`
		ProjectIDs    []string `json:"projectIds"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	got := body.DependencyIDs
	if strings.HasPrefix(path, "/api/initiatives/") {
		got = body.ProjectIDs
	}
	if want := f.links[path]; len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("%s: expected %d links in order, got %d", path, len(want), len(got))
	}
}

func (f detailReferenceFixture) observeDetail(t *testing.T, path string) detailSQL {
	t.Helper()
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())
	r := scaleSmallReadRequest(f.scalePlatformFixture, path)
	ctx := rec.BeginRequest(t.Context(), r.URL.Path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	ctx, _ = store.StartMutationTrace(ctx, time.Now())
	trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
	stats := detailSQL{count: map[string]int{}, rows: map[string]int{}, keys: map[string]int{}, keyBytes: map[string]int{}, driver: map[string]time.Duration{}}
	var mu sync.Mutex
	group := "other"
	var last time.Duration
	split := func() {
		next := elapsed(telemetry.SQL)
		stats.driver[group] += next - last
		last = next
	}
	var returned []string
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		split()
		group = detailGroup(q, args)
		stats.count[group]++
		switch group {
		case "links", "preflight":
			size := 0
			for _, arg := range args[2:] {
				id := arg.(string)
				size += len(id)
				if group == "links" {
					returned = append(returned, id)
				}
			}
			stats.keys[group] = max(stats.keys[group], len(args)-2)
			stats.keyBytes[group] = max(stats.keyBytes[group], size)
			if group == "preflight" {
				stats.rows[group]++
			}
		case "coverage":
			stats.rows[group]++
		}
	})
	w := httptest.NewRecorder()
	r = r.WithContext(ctx)
	start := time.Now()
	f.handler.ServeHTTP(w, r)
	wall := time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	mu.Lock()
	defer mu.Unlock()
	split()
	f.checkDetail(t, path, w)
	// Each key is present once and every row must survive projection.
	sorted := slices.Clone(f.links[path])
	slices.Sort(sorted)
	slices.Sort(returned)
	if !slices.Equal(returned, sorted) || stats.count["preflight"] == 0 || stats.count["links"] == 0 {
		t.Fatalf("%s incomplete link read: %v, %d keys", path, stats.count, len(returned))
	}
	stats.rows["links"] = len(returned)
	wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
	t.Logf("%s size=%d HTTP %d statements=%v rows=%v driverSQL=%v admissionWait=%s serverLessSQLAndWait=%s observedWall=%s workspaceLockHeld=%s sqlLockHeld=%s",
		path, len(sorted), w.Code, stats.count, stats.rows, stats.driver, wait, wall-last-wait, wall, time.Duration(trace.FieldByName("lockHeld").Int()), elapsed(telemetry.SQLWriteLockHold))
	return stats
}

// Only -run '^TestDetailReferenceCost$' adds the seven unobserved samples.
func TestDetailReferenceCost(t *testing.T) {
	useProductionAggregateLookups(t)
	issues, members, runs := 10, 4, 0
	if flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		issues, members, runs = 20_000, 800, 7
	}
	f := seedDetailReferences(t, issues, 2500, members)
	t.Logf("%s issues=%d projects=2500 members=%d", f.db.driver, issues, members)
	for _, path := range slices.Sorted(maps.Keys(f.links)) {
		f.observeDetail(t, path)
		if runs == 0 {
			continue
		}
		walls := make([]time.Duration, runs)
		for i := range walls {
			r := scaleSmallReadRequest(f.scalePlatformFixture, path)
			w := httptest.NewRecorder()
			start := time.Now()
			f.handler.ServeHTTP(w, r)
			walls[i] = time.Since(start)
			f.checkDetail(t, path, w)
		}
		slices.Sort(walls)
		t.Logf("%s size=%d n=%d request p50=%s", path, len(f.links[path]), runs, walls[runs/2])
	}
}
