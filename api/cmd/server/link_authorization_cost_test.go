package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func linkFixture(t *testing.T, issues, projects, members int) referenceFixture {
	t.Helper()
	f := seedReferenceLists(t, issues, projects, members)
	ws := f.data.Workspace.URLKey
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	if err := f.repository.MutateWorkspace(ctx, ws, "test.link.seed", "", nil, func(d *domain.Bootstrap) error {
		at := d.Projects[0].CreatedAt
		d.Initiatives = []domain.Initiative{{ID: "link-initiative", Name: "Links", Status: "active", Creator: f.viewer, LeadTeamID: d.Teams[0].ID, CreatedAt: at, UpdatedAt: at}}
		d.SavedViews = []domain.SavedView{{ID: "link-view", Name: "Links", Scope: "personal", Resource: "issues", OwnerID: f.viewer.ID, CreatedAt: at, UpdatedAt: at}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.repository.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !f.repository.RecordJournalReady() {
		t.Fatalf("link fixture not ready: %v", err)
	}
	if err := f.repository.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if f.db.driver == "postgres" {
		if _, err := f.db.Exec("ANALYZE workspace_metadata_records, metadata_catalog, metadata_catalog_collections, record_versions"); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func linkIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("reference-project-%04d", i+1)
	}
	return ids
}

func linkPatch(kind string, ids []string) (string, map[string]any) {
	switch kind {
	case "projects":
		return "/api/projects/reference-project-0000", map[string]any{"dependencyIds": ids}
	case "initiatives":
		return "/api/initiatives/link-initiative", map[string]any{"projectIds": ids}
	default:
		// Only projectId is an authority input. The values in a chip are content.
		return "/api/views/link-view", map[string]any{"projectId": ids[0], "filters": []any{map[string]any{"field": "project", "operator": "is", "values": ids}}}
	}
}

func linkSQLGroup(q string) string {
	epoch := strings.Contains(q, "COALESCE((SELECT epoch FROM workspace_authz_epochs") && strings.Contains(q, "FROM workspace_states w CROSS JOIN record_journal_mode")
	source := strings.Contains(q, "FROM workspace_metadata_records")
	if epoch || source {
		point := false
		var pcs [64]uintptr
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
		for {
			frame, more := frames.Next()
			point = point || strings.HasSuffix(frame.Function, ".boundedProjectAllowed")
			if strings.HasSuffix(frame.Function, ".boundedAllProjectsAllowed") {
				if epoch {
					return "projectEpoch"
				}
				return "projectSource"
			}
			if !more {
				break
			}
		}
		if point && epoch {
			return "pointEpoch"
		}
		if epoch {
			return "otherEpoch"
		}
		return "metadata"
	}
	return "other"
}

// Opt in with -run '^TestLinkAuthorizationCost$'. The observer runs separately
// so stack inspection does not contribute to any of the seven samples.
func TestLinkAuthorizationCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		t.Skip("opt in by exact name")
	}
	useProductionAggregateLookups(t)
	f := linkFixture(t, 20_000, 2_500, 800)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	for _, kind := range []string{"projects", "initiatives", "views"} {
		for _, n := range []int{5, 2499} {
			ids := linkIDs(n)
			var wall, held, sqlHeld [7]time.Duration
			for i := -1; i < len(wall); i++ {
				slices.Reverse(ids)
				path, body := linkPatch(kind, ids)
				r := f.request(t, "PATCH", path, body)
				ctx := rec.BeginRequest(t.Context(), path, r.Method)
				stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
				elapsed := func(stage telemetry.Stage) time.Duration {
					return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
				}
				ctx, _ = store.StartMutationTrace(ctx, time.Now())
				trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
				counts, driver := map[string]int{}, map[string]time.Duration{}
				var mu sync.Mutex
				var last time.Duration
				group := "other"
				split := func() { now := elapsed(telemetry.SQL); driver[group] += now - last; last = now }
				if i < 0 {
					ctx = store.WithSQLStatementObserver(ctx, func(q string) {
						mu.Lock()
						defer mu.Unlock()
						split()
						group = linkSQLGroup(q)
						counts[group]++
					})
				}
				w, start := httptest.NewRecorder(), time.Now()
				f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
				duration := time.Since(start)
				rec.EndRequest(ctx, w.Code, false, 0)
				if i < 0 {
					mu.Lock()
					split()
					wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
					rows := func(stage telemetry.Stage) int64 { return stages.Index(int(stage)).FieldByName("rows").Int() }
					t.Logf("%s PATCH %s links=%d statements=%v projectEpochRows=%d allEpochRows=%d authorizationMetadataRows=%d driverSQL=%v wait=%s serverLessSQLAndWait=%s observedWall=%s", f.db.driver, path, n, counts, counts["projectEpoch"], rows(telemetry.AuthorizationEpoch), rows(telemetry.AuthorizationMetadataRows), driver, wait, duration-last-wait, duration)
					want := "projectEpoch"
					if kind == "views" {
						want = "pointEpoch"
					}
					if counts[want] == 0 || rows(telemetry.AuthorizationEpoch) < int64(counts["projectEpoch"]+counts["pointEpoch"]) {
						t.Error("missing live project authority reads")
					}
					mu.Unlock()
				} else {
					wall[i], held[i], sqlHeld[i] = duration, time.Duration(trace.FieldByName("lockHeld").Int()), elapsed(telemetry.SQLWriteLockHold)
				}
				var result struct {
					ID                        string
					DependencyIDs, ProjectIDs []string
					Filters                   []struct{ Values []string }
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == "" || !strings.HasSuffix(path, "/"+result.ID) {
					t.Fatalf("%s size=%d HTTP %d", path, n, w.Code)
				}
				got := result.DependencyIDs
				if kind == "initiatives" {
					got = result.ProjectIDs
				}
				if kind == "views" && len(result.Filters) == 1 {
					got = result.Filters[0].Values
				}
				if !slices.Equal(got, ids) {
					t.Fatalf("%s size=%d returned %d links or changed order", path, n, len(got))
				}
			}
			for _, values := range [][]time.Duration{wall[:], held[:], sqlHeld[:]} {
				slices.Sort(values)
			}
			t.Logf("%s %s links=%d n=7 request p50=%s workspace lock held p50=%s instrumented SQL locks held p50=%s", f.db.driver, kind, n, wall[3], held[3], sqlHeld[3])
		}
	}
}
