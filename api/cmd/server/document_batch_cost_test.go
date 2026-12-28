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
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func batchDocumentKey(i int) store.RecordKey {
	return store.RecordKey{Kind: "documents", ID: fmt.Sprintf("batch-document-%02d", i)}
}

func seedBatchResources(d *domain.Bootstrap) {
	for i := range 50 {
		id := batchDocumentKey(i).ID
		d.Documents = append(d.Documents, domain.Document{
			ID: id, Title: id, Content: "Body " + id, Creator: d.Viewer, TeamIDs: []string{d.Teams[0].ID},
			SlugID: fmt.Sprintf("document-%012x", i+1), PreviousSlugIDs: []string{"former-" + id}, Version: int64(i + 1),
			Revisions: []domain.DocumentRevision{{ID: "revision-" + id, DocumentID: id, Title: id, Content: "Earlier", Author: d.Viewer}},
		})
	}
	for i := range 101 {
		d.Projects[i].PreviousSlugIDs = []string{"shared-address"}
	}
	d.Projects[101].PreviousSlugIDs = []string{"single-address"}
}

func (f referenceFixture) documentRequest(t *testing.T, keys []store.RecordKey) *http.Request {
	t.Helper()
	const path = "/api/sync/batch?surface=resource-window"
	r := httptest.NewRequest("POST", path, bytes.NewReader(mustJSON(t, map[string]any{"keys": keys})))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, path).Header
	r.Header.Set("Content-Type", "application/json")
	return r
}

func resourceSQLGroup(q string) string {
	switch {
	case strings.Contains(q, "field='projects'") && strings.Contains(q, "'teamIds'") && strings.Contains(q, "FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key"):
		if strings.HasPrefix(q, "SELECT COUNT(*)") {
			return "teamSizes"
		}
		return "candidateTeams"
	case strings.HasSuffix(q, " ORDER BY lower(u.display_name),u.id") && strings.Contains(q, "workspace_memberships"):
		return "directory"
	case strings.HasSuffix(q, ") projection_work"):
		return "projectionSizes"
	case strings.HasPrefix(q, "SELECT m.team_id,m.user_id,m.role,m.joined_at,"):
		return "memberships"
	case strings.Contains(q, "workspace_authz_epochs"):
		return "authority"
	default:
		return "other"
	}
}

type resourceCounts struct {
	statements map[string]int
	candidates int
	tx         int64
}

func (f referenceFixture) readResources(t *testing.T, rec *telemetry.Recorder, r *http.Request, observe bool) (*httptest.ResponseRecorder, resourceCounts, time.Duration) {
	t.Helper()
	ctx := r.Context()
	if r.Method == "GET" {
		// Exercise SQL address resolution even with a current point index.
		ctx = context.WithValue(ctx, legacyPointRouteKey{}, true)
	}
	// Only the diagnostic request uses tracing, which affects admission.
	w := httptest.NewRecorder()
	if !observe {
		r = r.WithContext(ctx)
		start := time.Now()
		f.host.Config.Handler.ServeHTTP(w, r)
		return w, resourceCounts{}, time.Since(start)
	}
	ctx = rec.BeginRequest(ctx, r.URL.Path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	ctx, _ = store.StartMutationTrace(ctx, time.Now())
	trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
	var tx atomic.Int64
	var mu sync.Mutex
	count := resourceCounts{statements: map[string]int{}}
	driver := map[string]time.Duration{}
	group, last := "other", time.Duration(0)
	split := func() {
		next := elapsed(telemetry.SQL)
		driver[group] += next - last
		last = next
	}
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		mu.Lock()
		defer mu.Unlock()
		split()
		group = resourceSQLGroup(q)
		count.statements[group]++
		if group == "candidateTeams" {
			// One bound physical key per row, following the workspace.
			count.candidates += strings.Count(q, "?") - 1
		}
	})
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	wall := time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	mu.Lock()
	defer mu.Unlock()
	split()
	count.tx = tx.Load()
	var teams int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM team_memberships WHERE workspace_id=?", f.data.Workspace.ID).Scan(&teams); err != nil {
		t.Fatal(err)
	}
	rows := map[string]int{"directory": len(f.people) * count.statements["directory"], "memberships": teams * count.statements["memberships"], "candidateTeams": count.candidates, "teamSizes": count.statements["teamSizes"], "projectionSizes": count.statements["projectionSizes"]}
	wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
	t.Logf("diagnostic %s tx=%d statements=%v inferredRows=%v driverSQL=%v admissionWait=%s serverIncludingRowScans=%s wall=%s workspaceLockHeld=%s sqlLockHeld=%s",
		r.URL.Path, count.tx, count.statements, rows, driver, wait, wall-last-wait, wall,
		time.Duration(trace.FieldByName("lockHeld").Int()), elapsed(telemetry.SQLWriteLockHold))
	return w, count, wall
}

func resourceRecorder(t *testing.T) *telemetry.Recorder {
	t.Helper()
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return rec
}

// Run with -run '^TestDocumentBatchCost$' to time seven unobserved requests per size.
func TestDocumentBatchCost(t *testing.T) {
	useProductionAggregateLookups(t)
	issues, projects, people, runs := 12, 102, 4, 0
	if flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		issues, projects, people, runs = 20_000, 2_500, 800, 7
	}
	f := seedReferenceRows(t, issues, projects, people, referenceSeedOptions{afterProjects: seedBatchResources})
	rec := resourceRecorder(t)
	t.Logf("%s issues=%d projects=%d members=%d", f.db.driver, issues, projects, people)
	for _, tc := range []struct {
		ref  string
		size int
		want string
	}{
		{"", 1, ""}, {"", 50, ""}, {"single-address", 1, "reference-project-0101"}, {"shared-address", 101, "reference-project-0000"},
	} {
		t.Logf("address=%q size=%d", tc.ref, tc.size)
		var samples []time.Duration
		keys := make([]store.RecordKey, tc.size)
		for i := range keys {
			keys[i] = batchDocumentKey(tc.size - 1 - i)
		}
		for i := 0; i <= runs; i++ {
			var r *http.Request
			if tc.ref == "" {
				r = f.documentRequest(t, keys)
			} else {
				r = scaleSmallReadRequest(f.scalePlatformFixture, "/api/projects/"+tc.ref)
			}
			w, count, wall := f.readResources(t, rec, r, i == 0)
			if w.Code != 200 {
				t.Fatalf("HTTP %d", w.Code)
			}
			if tc.ref == "" {
				var batch store.RecordBatch
				if json.Unmarshal(w.Body.Bytes(), &batch) != nil || len(batch.Items) != tc.size || i == 0 && count.statements["directory"] == 0 {
					t.Fatalf("unexpected document window: %d items", len(batch.Items))
				}
				for j, item := range batch.Items {
					var doc domain.Document
					if item.Key != keys[j] || item.Version == "" || json.Unmarshal(item.Data, &doc) != nil || doc.ID != keys[j].ID {
						t.Fatalf("unexpected document at %d", j)
					}
				}
			} else {
				var project domain.Project
				if json.Unmarshal(w.Body.Bytes(), &project) != nil || project.ID != tc.want || i == 0 && count.candidates != tc.size {
					t.Fatalf("project %q, observed %d candidates", project.ID, count.candidates)
				}
			}
			if i > 0 {
				samples = append(samples, wall)
			}
		}
		if runs != 0 {
			slices.Sort(samples)
			t.Logf("address=%q size=%d n=%d request p50=%s", tc.ref, tc.size, runs, samples[runs/2])
		}
	}
}
