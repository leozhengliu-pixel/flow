package main

import (
	"context"
	"flag"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// Opt in with -run '^TestCycleRolloverCost$'. Each trial uses a new workspace
// so that even field history, journal versions and actor indexes start fresh.
func TestCycleRolloverCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		t.Skip("opt in by exact name")
	}
	useProductionAggregateLookups(t)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())
	now := time.Now().UTC()
	var details []string
	for _, n := range []int{10, 300, 1000} {
		var load, records, commit, lock []time.Duration
		var statements []int
		for trial := 1; trial <= 5; trial++ {
			if !t.Run(fmt.Sprintf("%d/%d", n, trial), func(t *testing.T) {
				f := seedRollover(t, n, now)
				// The filler is outside all selected cycles. Only the N live
				// records go through the ordinary fixture writer and its indexes.
				recurringOccurrenceSeedArchivedChildren(t, f, 20_000-n)
				repairFixtureJournal(t, f.repository)
				check := func(before, after int) {
					rows := f.reader.query(t, `SELECT COUNT(*),SUM(CASE WHEN cycle_id='previous' THEN 1 ELSE 0 END),
						SUM(CASE WHEN cycle_id='next' THEN 1 ELSE 0 END) FROM issue_records WHERE workspace_key=?`, f.data.Workspace.URLKey)
					defer rows.Close()
					var total, old, next int
					if !rows.Next() || rows.Scan(&total, &old, &next) != nil || total != 20_000 || old != before || next != after {
						t.Fatal("fixture counts", total, old, next, rows.Err())
					}
				}
				check(n, 0)
				ctx := rec.BeginRequest(t.Context(), "/api/issue-records", "PATCH")
				defer rec.EndRequest(ctx, 200, false, 0)
				samples := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
				elapsed := func(stage telemetry.Stage) time.Duration {
					return time.Duration(samples.Index(int(stage)).FieldByName("total").Int())
				}
				// The observer runs before BeginSQL. Attribute the completed
				// driver call at the next boundary, excluding row iteration.
				counts, times := map[string]int{}, map[string]time.Duration{}
				var mu sync.Mutex
				var total int
				var prior time.Duration
				shape := "other"
				finish := func() {
					current := elapsed(telemetry.SQL)
					times[shape] += current - prior
					prior = current
				}
				ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					mu.Lock()
					defer mu.Unlock()
					finish()
					shape = rolloverShape(q, args)
					if shape == "other" {
						for _, table := range []string{"record_journal", "workspace_content_records", "issue_records", "workspace_metadata_records", "workspace_states"} {
							if strings.Contains(q, table) {
								shape = table
								break
							}
						}
					}
					counts[shape]++
					total++
				})
				f.repository.MetadataWorkPeakForTesting()
				start := time.Now()
				traced, _ := store.StartMutationTrace(ctx, start)
				err := (&server{store: f.repository}).maintainCycleSchedule(traced, f.data.Workspace.URLKey, now)
				wall := time.Since(start)
				finish()
				// Read the completed request trace directly so fast trials have
				// the same precision and coverage as slow ones, without changing
				// the process log threshold or adding a production observer.
				trace := reflect.ValueOf(traced).Elem().FieldByName("val").Elem().Elem()
				held := time.Duration(trace.FieldByName("lockHeld").Int())
				stages := trace.FieldByName("stages")
				stage := map[string]time.Duration{}
				for i := range stages.Len() {
					s := stages.Index(i)
					stage[s.FieldByName("name").String()] += time.Duration(s.FieldByName("duration").Int())
				}
				if err != nil || trace.FieldByName("path").String() != "scoped" || counts["event"] != 1 || held <= 0 || stage["load"] <= 0 || stage["records"] <= 0 || stage["commit"] <= 0 {
					t.Fatalf("maintenance err=%v held=%s stages=%v counts=%v", err, held, stage, counts)
				}
				details = append(details, fmt.Sprintf("%s moves=%d trial=%d wall=%s lock=%s stages=%v statements=%d shapes=%v driverSQL=%v writeLockWait=%s coldWait=%s wallLessDriverSQL=%s peakBytes=%d",
					f.reader.config.Driver, n, trial, wall, held, stage, total, counts, times, elapsed(telemetry.WriteLockWait), elapsed(telemetry.ColdSlotWait), wall-prior, f.repository.MetadataWorkPeakForTesting()))
				load, records, commit, lock = append(load, stage["load"]), append(records, stage["records"]), append(commit, stage["commit"]), append(lock, held)
				statements = append(statements, total)
				check(0, n)
			}) {
				t.FailNow()
			}
		}
		for _, v := range [][]time.Duration{load, records, commit, lock} {
			slices.Sort(v)
		}
		slices.Sort(statements)
		t.Logf("issues=20000 moves=%d runs=5 median load=%s records=%s commit=%s lock=%s statements=%d", n, load[2], records[2], commit[2], lock[2], statements[2])
	}
	for _, line := range details {
		t.Log(line)
	}
}
