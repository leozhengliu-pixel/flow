package main

import (
	"cmp"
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

type slaProgressSample struct {
	driver                   string
	wall, wait, held, server time.Duration
	sql                      map[string]time.Duration
	statements, rows         map[string]int
}

func slaProgressGroup(q string) string {
	switch {
	case strings.Contains(q, "archived IN (0,1) AND priority IN ("):
		return "priority"
	case strings.Contains(q, "MIN(created_at) FROM issue_records WHERE workspace_key=? AND project_id=?"):
		return "start"
	case strings.HasPrefix(q, "SELECT i.id,i.created_at,i.state_id,i.state_type,i.team_id,"):
		return "issues"
	case strings.HasPrefix(q, "SELECT a.resource_id,a.data ") && strings.Contains(q, "a.kind='activity'"):
		return "activities"
	}
	return "other"
}

// Import after creating the empty project. Each sample needs its own first
// save, since the committed history serves subsequent writes to this project.
func sampleSLARuleProgress(t *testing.T, rec *telemetry.Recorder, n, match int) slaProgressSample {
	t.Helper()
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	var project domain.ProjectSummary
	f := seedReferenceRows(t, n, 1, 2, referenceSeedOptions{
		config: &cfg,
		afterProjects: func(d *domain.Bootstrap) {
			project = domain.ProjectSummary{ID: d.Projects[0].ID, Name: d.Projects[0].Name}
			d.Settings["sla"] = map[string]any{"enabled": true}
			d.SLARules = []domain.SLARule{{ID: "urgent", Name: "Urgent", Enabled: true, Filters: map[string]any{"priority": 1}, TargetMinutes: 60}}
		},
		editIssue: func(i int, issue *domain.Issue, _ []domain.User) {
			issue.Project, issue.Priority = &project, 3
			if i == match {
				issue.Priority = 1
			}
		},
	})
	cookie := outageCookie(f.data.Workspace.URLKey, sessionTokenOf(t, f.owner, f.host.URL))
	q := outageRequest{http.MethodPatch, "/api/sla-rules/urgent", `{"targetMinutes":120}`, cookie}
	ctx := rec.BeginRequest(t.Context(), "/api/sla-rules/{id}", q.method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	ctx, _ = store.StartMutationTrace(ctx, time.Now())
	trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
	s := slaProgressSample{driver: f.db.driver, sql: map[string]time.Duration{}, statements: map[string]int{}, rows: map[string]int{}}
	var mu sync.Mutex
	var reads []slaRuleRead
	var last time.Duration
	group := "other"
	finish := func() {
		total := elapsed(telemetry.SQL)
		s.sql[group] += total - last
		last = total
	}
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		finish()
		group = slaProgressGroup(query)
		s.statements[group]++
		if group != "other" {
			reads = append(reads, slaRuleRead{query, slices.Clone(args)})
		}
	})
	r, w := q.request(ctx), httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	s.wall = time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	if w.Code != http.StatusOK {
		t.Fatalf("rule PATCH returned HTTP %d", w.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	finish()
	s.held = time.Duration(trace.FieldByName("lockHeld").Int())
	s.wait = elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
	s.server = s.wall - last - s.wait
	// Replay the unchanged selections outside the timed interval. Driver
	// timers end before row iteration, which is included in server time.
	for _, read := range reads {
		query := "SELECT COUNT(*) FROM (" + read.query + ") selected_rows"
		s.rows[slaProgressGroup(read.query)] += countRows(t, f.db.DB, f.db.rebind(query), read.args...)
	}
	if s.rows["priority"] != 1 || s.rows["start"] != 1 || s.rows["issues"] != n || s.statements["activities"] == 0 {
		t.Fatalf("expected one scoped match and a first rebuild for %d issues, statements=%v rows=%v", n, s.statements, s.rows)
	}
	return s
}

func TestSLARuleProgressCost(t *testing.T) {
	if run := flag.Lookup("test.run").Value.String(); run != "^"+t.Name()+"$" && run != t.Name() {
		t.Skip("opt in by exact name")
	}
	useProductionAggregateLookups(t)
	rec := resourceRecorder(t)
	for _, n := range []int{10, 20_000} {
		var samples [7]slaProgressSample
		for i := range samples {
			if !t.Run(fmt.Sprintf("%d/round-%d", n, i+1), func(t *testing.T) {
				samples[i] = sampleSLARuleProgress(t, rec, n, n-1)
			}) {
				return
			}
		}
		slices.SortFunc(samples[:], func(a, b slaProgressSample) int { return cmp.Compare(a.wall, b.wall) })
		m := samples[3]
		t.Logf("%s issues=%d rounds=7 p50=%s statements=%v selectedRows=%v driverSQL=%v wait=%s serverIncludingScans=%s workspaceHeld=%s",
			m.driver, n, m.wall, m.statements, m.rows, m.sql, m.wait, m.server, m.held)
	}
}

func TestSLARuleProgressStatements(t *testing.T) {
	rec := resourceRecorder(t)
	for _, tc := range []struct{ size, match int }{{10, 0}, {501, 500}, {1001, 0}, {1001, 1000}} {
		t.Run(fmt.Sprintf("%d/match-%d", tc.size, tc.match), func(t *testing.T) {
			s := sampleSLARuleProgress(t, rec, tc.size, tc.match)
			for _, group := range []string{"priority", "start", "issues", "activities"} {
				if s.statements[group] != 1 {
					t.Errorf("want one %s query, got statements=%v rows=%v", group, s.statements, s.rows)
				}
			}
		})
	}
}
