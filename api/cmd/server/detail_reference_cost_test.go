package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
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
	f := seedReferenceDatabase(t, cfg, issues, projects, members)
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
		for i, n := range []int{5, projects - 1} {
			ids := make([]string, 0, n)
			for j := 0; len(ids) < n; j++ {
				if i != j {
					ids = append(ids, detailProjectID(j))
				}
			}
			slices.Reverse(ids)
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
	if report, err := f.repository.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("detail fixture not ready: %v", err)
	}
	if err := f.repository.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if f.db.driver == "postgres" {
		if _, err := f.db.Exec("ANALYZE workspace_metadata_records, metadata_catalog, metadata_catalog_collections, record_versions"); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	for table, want := range map[string]int{"workspace_metadata_records": projects, "metadata_catalog_collections": 1} {
		if err := f.db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE workspace_key=? AND field='projects'", ws).Scan(&count); err != nil || count != want {
			t.Fatalf("%s rows=%d want=%d err=%v", table, count, want, err)
		}
	}
	if state, err := reader.store.WorkspacePeerState(ctx, ws); err != nil || state.Current {
		t.Fatalf("expected preceding revision: %v", err)
	}
	return detailReferenceFixture{f, handler, links}
}

func (f detailReferenceFixture) batch(t *testing.T, n int) *http.Request {
	keys := make([]store.RecordKey, n)
	for i := range keys {
		keys[i] = store.RecordKey{Kind: "projects", ID: detailProjectID(i + 2)}
	}
	const path = "/api/sync/batch"
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(mustJSON(t, map[string]any{"projection": "detail", "keys": keys})))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, path).Header
	r.Header.Set("Content-Type", "application/json")
	return r
}

type detailSQL struct {
	count, rows, keyBytes, keys map[string]int
	driver                      map[string]time.Duration
}

func detailGroup(q string, args []any) string {
	switch {
	case strings.HasPrefix(q, "SELECT phase,revision,omissions FROM metadata_catalog_collections"):
		return "status"
	case strings.Contains(q, " FROM metadata_catalog WHERE "):
		return "catalog"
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

func (f detailReferenceFixture) measureDetail(t *testing.T, rec *telemetry.Recorder, r *http.Request, observe bool) (detailSQL, time.Duration, time.Duration, time.Duration) {
	t.Helper()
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
	if observe {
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
			case "status", "coverage":
				stats.rows[group]++
			}
		})
	}
	w := httptest.NewRecorder()
	start := time.Now()
	f.handler.ServeHTTP(w, r.WithContext(ctx))
	wall := time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	mu.Lock()
	defer mu.Unlock()
	split()
	want := f.links[r.URL.Path]
	if r.Method == http.MethodPost {
		// The catalog is shadow-only even after a complete backfill.
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "Sync records are not ready") {
			t.Fatalf("batch HTTP %d: expected catalog refusal", w.Code)
		}
		if observe && (stats.count["status"] != 1 || stats.count["catalog"]+stats.count["canonical"]+stats.count["links"] != 0) {
			t.Fatalf("batch statements %v", stats.count)
		}
	} else {
		var body struct {
			DependencyIDs []string `json:"dependencyIds"`
			ProjectIDs    []string `json:"projectIds"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(want) == 0 || !slices.Equal(slices.Concat(body.DependencyIDs, body.ProjectIDs), want) {
			t.Fatalf("%s HTTP %d: expected %d links, got %d", r.URL.Path, w.Code, len(want), len(body.DependencyIDs)+len(body.ProjectIDs))
		}
		if observe {
			// Each key is present once and every row must survive projection.
			sorted := slices.Clone(want)
			slices.Sort(sorted)
			slices.Sort(returned)
			if !slices.Equal(returned, sorted) || stats.count["preflight"] == 0 || stats.count["links"] == 0 {
				t.Fatalf("incomplete link read: %v, %d keys", stats.count, len(returned))
			}
			stats.rows["links"] = len(returned)
		}
	}
	if observe {
		wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
		t.Logf("%s HTTP %d statements=%v rows=%v driverSQL=%v admissionWait=%s serverLessSQLAndWait=%s observedWall=%s", r.URL.Path, w.Code, stats.count, stats.rows, stats.driver, wait, wall-last-wait, wall)
	}
	return stats, wall, time.Duration(trace.FieldByName("lockHeld").Int()), elapsed(telemetry.SQLWriteLockHold)
}

func detailRecorder(t *testing.T) *telemetry.Recorder {
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return rec
}

// Only -run '^TestDetailReferenceCost$' adds the seven unobserved samples.
func TestDetailReferenceCost(t *testing.T) {
	useProductionAggregateLookups(t)
	issues, members, runs := 10, 4, 0
	if flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		issues, members, runs = 20_000, 800, 7
	}
	f := seedDetailReferences(t, issues, 2500, members)
	rec := detailRecorder(t)
	t.Logf("%s issues=%d projects=2500 members=%d", f.db.driver, issues, members)
	for _, test := range []struct {
		path string
		n    int
	}{
		{"/api/projects/" + detailProjectID(0), 5}, {"/api/projects/" + detailProjectID(1), 2499},
		{"/api/initiatives/detail-initiative-5", 5}, {"/api/initiatives/detail-initiative-2499", 2499},
		{"/api/sync/batch", 5}, {"/api/sync/batch", 50},
	} {
		var walls, locks, sqlLocks []time.Duration
		t.Logf("%s size=%d", test.path, test.n)
		for i := 0; i <= runs; i++ {
			r := scaleSmallReadRequest(f.scalePlatformFixture, test.path)
			if test.path == "/api/sync/batch" {
				r = f.batch(t, test.n)
			}
			_, wall, held, sqlHeld := f.measureDetail(t, rec, r, i == 0)
			if i > 0 {
				walls = append(walls, wall)
				locks = append(locks, held)
				sqlLocks = append(sqlLocks, sqlHeld)
			}
		}
		if runs > 0 {
			slices.Sort(walls)
			slices.Sort(locks)
			slices.Sort(sqlLocks)
			t.Logf("%s size=%d n=%d request p50=%s workspace lock held p50=%s instrumented SQL locks held p50=%s", test.path, test.n, runs, walls[runs/2], locks[runs/2], sqlLocks[runs/2])
		}
	}
}
