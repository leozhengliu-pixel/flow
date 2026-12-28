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

func detailBatchKeys(kind string, n int) []store.RecordKey {
	keys := make([]store.RecordKey, n)
	for i := range keys {
		id := detailProjectID(i + 2)
		if kind == "initiatives" {
			id = fmt.Sprintf("batch-initiative-%02d", i)
		}
		keys[i] = store.RecordKey{Kind: kind, ID: id}
	}
	return keys
}

func detailBatchLinks() []string {
	ids := make([]string, 50)
	for i := range ids {
		ids[i] = detailProjectID(i + 52)
	}
	return ids
}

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
		batch := make(map[string]bool)
		for _, key := range detailBatchKeys("projects", 50) {
			batch[key.ID] = true
		}
		for i := range d.Projects {
			if batch[d.Projects[i].ID] {
				d.Projects[i].DependencyIDs = detailBatchLinks()
			}
		}
		for _, key := range detailBatchKeys("initiatives", 50) {
			d.Initiatives = append(d.Initiatives, domain.Initiative{ID: key.ID, Name: key.ID, Creator: d.Viewer, LeadTeamID: d.Teams[0].ID, ProjectIDs: detailBatchLinks()})
		}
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
	if report, err := f.repository.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !f.repository.RecordJournalReady() {
		t.Fatalf("detail fixture not ready: %v", err)
	}
	if err := f.repository.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"projects", "initiatives"} {
		status, err := f.repository.MetadataCatalogStatus(ctx, ws, kind)
		if err != nil || !status.Complete {
			t.Fatalf("%s catalog incomplete: %+v err=%v", kind, status, err)
		}
		t.Logf("%s catalog complete=%t shadow=%t ready=%t", kind, status.Complete, status.Shadow, status.Ready)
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
	return f.batchRequest(t, detailBatchKeys("projects", n))
}

func (f detailReferenceFixture) batchRequest(t *testing.T, keys []store.RecordKey) *http.Request {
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

func (f detailReferenceFixture) measureDetail(t *testing.T, rec *telemetry.Recorder, r *http.Request, observe bool, keys ...store.RecordKey) (detailSQL, time.Duration, time.Duration, time.Duration) {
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
			if r.Method == http.MethodPost {
				switch {
				case group == "coverage" && stats.count["catalog"] == 0:
					group = "accessCoverage"
				case group == "canonical" && len(args) == 4:
					group = fmt.Sprint(args[2])
				}
			}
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
			case "status", "coverage", "accessCoverage", "version", "catalog", "projects", "initiatives", "references", "favorites":
				stats.rows[group]++
			}
		})
	}
	w := httptest.NewRecorder()
	handler := f.handler
	if r.Method == http.MethodPost {
		handler = f.host.Config.Handler
	}
	start := time.Now()
	handler.ServeHTTP(w, r.WithContext(ctx))
	wall := time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	mu.Lock()
	defer mu.Unlock()
	split()
	if w.Code != http.StatusOK {
		t.Fatalf("%s %s HTTP %d: %s (statements=%v)", r.Method, r.URL.Path, w.Code, w.Body.String(), stats.count)
	}
	if r.Method == http.MethodPost {
		checkDetailBatch(t, w.Body.Bytes(), keys, stats, observe)
	} else {
		want := f.links[r.URL.Path]
		var body struct {
			DependencyIDs []string `json:"dependencyIds"`
			ProjectIDs    []string `json:"projectIds"`
		}
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || len(want) == 0 || !slices.Equal(slices.Concat(body.DependencyIDs, body.ProjectIDs), want) {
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

func checkDetailBatch(t *testing.T, raw []byte, keys []store.RecordKey, stats detailSQL, observe bool) {
	t.Helper()
	var batch store.RecordBatch
	n := len(keys)
	if err := json.Unmarshal(raw, &batch); err != nil || n == 0 || len(batch.Items) != n || batch.AuthzEpoch == "" {
		t.Fatalf("batch items=%d want=%d err=%v", len(batch.Items), n, err)
	}
	links := detailBatchLinks()
	for i, item := range batch.Items {
		var body struct {
			ID                        string
			DependencyIDs, ProjectIDs []string
		}
		if item.Key != keys[i] || item.Missing || item.Omitted || item.Version == "" || json.Unmarshal(item.Data, &body) != nil || body.ID != keys[i].ID {
			t.Fatalf("incomplete detail for %v", keys[i])
		}
		got := body.DependencyIDs
		if keys[i].Kind == "initiatives" {
			got = body.ProjectIDs
		}
		if !slices.Equal(got, links) {
			t.Fatalf("%v returned %d links, want %d in order", keys[i], len(got), len(links))
		}
	}
	if observe {
		// Summary authorization and detail projection each resolve every link.
		want := map[string]int{
			"status": 2, "catalog": n, "coverage": n, "version": n,
			"projects": 0, "initiatives": 0, "references": 2 * n * len(links),
			"relations": 0, "favorites": 0,
		}
		want[keys[0].Kind] = n
		if keys[0].Kind == "initiatives" {
			want["relations"], want["favorites"] = 2*n, 2*n
		}
		for group, total := range want {
			if stats.count[group] != total {
				t.Errorf("%s statements=%d want %d", group, stats.count[group], total)
			}
		}
	}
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
	for _, path := range []string{
		"/api/projects/" + detailProjectID(0), "/api/projects/" + detailProjectID(1),
		"/api/initiatives/detail-initiative-5", "/api/initiatives/detail-initiative-2499",
	} {
		f.samples(t, rec, runs, path, nil)
	}
	f.measureBatches(t, rec, runs)
}

func (f detailReferenceFixture) measureBatches(t *testing.T, rec *telemetry.Recorder, runs int) {
	for _, kind := range []string{"projects", "initiatives"} {
		for _, n := range []int{5, 50} {
			t.Run(fmt.Sprintf("batch/%s/%d", kind, n), func(t *testing.T) {
				f.samples(t, rec, runs, "/api/sync/batch", detailBatchKeys(kind, n))
			})
		}
	}
}

func (f detailReferenceFixture) samples(t *testing.T, rec *telemetry.Recorder, runs int, path string, keys []store.RecordKey) {
	n := len(keys)
	if keys == nil {
		n = len(f.links[path])
	}
	var walls, locks, sqlLocks []time.Duration
	t.Logf("%s size=%d", path, n)
	for i := 0; i <= runs; i++ {
		var r *http.Request
		if keys == nil {
			r = scaleSmallReadRequest(f.scalePlatformFixture, path)
		} else {
			r = f.batchRequest(t, keys)
		}
		_, wall, held, sqlHeld := f.measureDetail(t, rec, r, i == 0, keys...)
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
		t.Logf("%s size=%d n=%d request p50=%s workspace lock held p50=%s instrumented SQL locks held p50=%s", path, n, runs, walls[runs/2], locks[runs/2], sqlLocks[runs/2])
	}
}
