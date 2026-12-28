package store

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"
)

// Only the read view uses the driver meter. Keep seeding, ANALYZE and
// workspace cleanup on the fixture's original connections.
func historyCostStore(t *testing.T) (scaleFixture, *SQLiteStore) {
	t.Helper()
	cfg := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, cfg)
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	view.db = taskCostDatabase(t, cfg, f.db)
	return f, view
}

func analyzeHistory(t *testing.T, f scaleFixture, tables ...string) {
	t.Helper()
	if f.dialect == "postgres" {
		for _, table := range tables {
			if _, err := f.db.ExecContext(t.Context(), "ANALYZE "+table); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func historyPoolWait(db *sqlDatabase) time.Duration {
	var wait time.Duration
	for _, pool := range []*sql.DB{db.DB, db.sqliteReads, db.snapshots, db.critical} {
		if pool != nil {
			wait += pool.Stats().WaitDuration
		}
	}
	return wait
}

// Each reader drains one SELECT before starting the next. Split the
// cumulative driver time at those boundaries, including fetch and close.
// Bytes are logical driver values, excluding protocol framing.
func compareHistoryCost[T any](t *testing.T, view *SQLiteStore, name string, groups [2][]string,
	read func(context.Context, bool) (T, error), check func(old, current T)) {
	t.Helper()
	const rounds = 15
	type sample struct {
		wall, wait, tx, store time.Duration
		total                 taskCostSQL
		queries               []time.Duration
	}
	var samples [2][]sample
	arms := [2]string{"old", "new"}
	// Warm both connections and plans, then alternate the first reader.
	for round := 0; round <= rounds; round++ {
		var results [2]T
		for step := range arms {
			arm := (round + step) % 2
			var cost taskCostSample
			ctx := context.WithValue(t.Context(), taskCostKey{}, &cost)
			var starts []time.Duration
			ctx = WithSQLStatementObserver(ctx, func(string) {
				starts = append(starts, cost.sql().elapsed)
			})
			wait := historyPoolWait(view.db)
			start := time.Now()
			result, err := read(ctx, arm == 0)
			wall := time.Since(start)
			wait = historyPoolWait(view.db) - wait
			if err != nil {
				t.Fatalf("%s %s round %d: %v", name, arms[arm], round, err)
			}
			results[arm] = result
			total := cost.sql()
			if total.calls != len(groups[arm]) || total.calls != len(starts) || total.bytes == 0 {
				t.Fatalf("%s %s: %d observed statements, driver %+v, want %v", name, arms[arm], len(starts), total, groups[arm])
			}
			if round != 0 {
				ends := append(starts, total.elapsed)
				for i := range starts {
					starts[i] = ends[i+1] - starts[i]
				}
				samples[arm] = append(samples[arm], sample{wall, wait, cost.tx, wall - wait - cost.tx - total.elapsed, total, starts})
			}
		}
		check(results[0], results[1])
	}
	for arm, series := range samples {
		median := func(metric func(sample) time.Duration) time.Duration {
			values := make([]time.Duration, len(series))
			for i, point := range series {
				values[i] = metric(point)
			}
			slices.Sort(values)
			return values[len(values)/2]
		}
		// Counts are fixed for a given query and cursor.
		total := series[0].total
		for _, point := range series {
			if point.total.bytes != total.bytes || point.total.rows != total.rows {
				t.Fatalf("%s %s: inconsistent result size", name, arms[arm])
			}
		}
		t.Logf("%s %s %s n=%d statements=%d rows=%d bytes=%d p50 wall=%s sql=%s tx=%s pool_wait=%s store=%s",
			view.dialect, name, arms[arm], rounds, total.calls, total.rows, total.bytes,
			median(func(s sample) time.Duration { return s.wall }),
			median(func(s sample) time.Duration { return s.total.elapsed }),
			median(func(s sample) time.Duration { return s.tx }),
			median(func(s sample) time.Duration { return s.wait }),
			median(func(s sample) time.Duration { return s.store }))
		for i, group := range groups[arm] {
			t.Logf("%s %s %s p50 %s=%s", view.dialect, name, arms[arm], group, median(func(s sample) time.Duration { return s.queries[i] }))
		}
	}
}
