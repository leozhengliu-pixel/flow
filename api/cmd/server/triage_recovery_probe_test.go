package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
)

func TestTriageRecoveryProbe(t *testing.T) {
	// The first 20,000 entries are fresh and sort before the fifth team's
	// single entry. An unrelated due date on every issue sorts before both.
	f := seedRecovery(t, 20_001, 5, 2, recoveryLateHit)
	key := f.ws.URLKey
	var fresh int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM issue_attribute_records WHERE workspace_key=? AND field=?", key, "triagePending:"+f.teams[0].ID).Scan(&fresh); err != nil || fresh != 20_000 {
		t.Fatalf("fresh entries=%d: %v", fresh, err)
	}
	m := f.sweep(t, recoveryRecorder(t), 5, false, true)
	if m.counts["probe"] != 1 || m.probeEntries != 64 || m.counts["page"] != 2 {
		t.Fatalf("fresh sweep: statements=%v probe entries=%d", m.counts, m.probeEntries)
	}
	checkRecoveryVisits(t, f.db, m)
	// Put the last field exactly on the inclusive pending cutoff.
	now := f.at.Add(-time.Minute).Add(f.s.triageIntelligenceTimeout() + 30*time.Second)
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	if err := f.s.queueTriageRecovery(ctx, key, f.enabled(5), now); err != nil {
		t.Fatal(err)
	}
	var data []byte
	var count int
	if err := f.db.QueryRow("SELECT data,COUNT(*) OVER () FROM post_commit_jobs WHERE workspace_key=? AND kind=?", key, store.PostCommitTriage).Scan(&data, &count); err != nil || count != 1 {
		t.Fatalf("late sweep queued %d jobs: %v", count, err)
	}
	var job store.PostCommitJob
	if err := json.Unmarshal(data, &job); err != nil || job.Subject != "recovery-20000" || job.RecoveryTeamID != f.teams[4].ID || !job.FirstOnly {
		t.Fatalf("late job %q for %q: %v", job.Subject, job.RecoveryTeamID, err)
	}
}

// Replay the captured probe outside measurement. Check the scan below the
// aggregate and limit, since a single result can hide a full range scan.
func checkRecoveryVisits(t *testing.T, db scaleDB, m recoverySample) {
	t.Helper()
	switch db.driver {
	case "sqlite":
		plan := exportReadPlan(t, &scaleDatabase{config: store.DatabaseConfig{Driver: db.driver}, reader: db.DB}, m.probeSQL, m.probeArgs)
		if !strings.Contains(plan, "field>? AND field<?") || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("expected ordered range search: %s", plan)
		}
		// SQLite has no actual row count in its plan. Evaluate a failing
		// expression at a chosen input row in the same covering index scan.
		// The 64th key must be visited and the 65th must not be touched.
		for _, n := range []int{63, 64} {
			guard := fmt.Sprintf("workspace_key=? AND CASE WHEN issue_id='recovery-%05d' THEN abs(-9223372036854775808) ELSE 1 END", n)
			q := strings.Replace(m.probeSQL, "workspace_key=?", guard, 1)
			var count int
			err := db.QueryRow(q, m.probeArgs...).Scan(&count)
			if n == 63 {
				if err == nil || !strings.Contains(err.Error(), "integer overflow") {
					t.Fatalf("missing visit to entry 64: %v", err)
				}
			} else if err != nil || count != 64 {
				t.Fatalf("entry 65: count=%d err=%v", count, err)
			}
		}
	case "mysql":
		var plan string
		if err := db.QueryRow("EXPLAIN ANALYZE "+m.probeSQL, m.probeArgs...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(plan, "\n") {
			if strings.Contains(line, "issue_attributes_value_idx") && strings.Contains(line, " rows=64 loops=1)") {
				return
			}
		}
		t.Fatalf("expected 64 index entries: %s", plan)
	case "postgres":
		var raw []byte
		if err := db.QueryRow("EXPLAIN (ANALYZE, FORMAT JSON) "+m.probeSQL, m.probeArgs...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		type node struct {
			Table   string  `json:"Relation Name"`
			Kind    string  `json:"Node Type"`
			Rows    float64 `json:"Actual Rows"`
			Removed float64 `json:"Rows Removed by Filter"`
			Loops   float64 `json:"Actual Loops"`
			Plans   []node
		}
		var plans []struct{ Plan node }
		if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
			t.Fatalf("invalid probe plan: %v", err)
		}
		scan := plans[0].Plan
		for len(scan.Plans) == 1 && scan.Table == "" {
			scan = scan.Plans[0]
		}
		if scan.Table != "issue_attribute_records" || (scan.Kind != "Index Only Scan" && scan.Kind != "Index Scan") || scan.Rows != 64 || scan.Removed != 0 || scan.Loops != 1 {
			t.Fatalf("expected 64 index entries: %s", raw)
		}
	default:
		t.Fatalf("unknown database %s", db.driver)
	}
}
