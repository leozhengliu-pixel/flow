//go:build loadtest

package main

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/store"
)

// These are per-run totals across both processes. The sample interval includes
// draining in-flight work. CPU includes background work on the same replicas.
type loadRigRunCost struct {
	GCRuns            uint64           `json:"gcRuns"`
	GCPauseMs         float64          `json:"gcPauseMs"`
	PeakRSSMiB        float64          `json:"peakReplicaRSSMiB"`
	ResidentFallbacks map[string]int64 `json:"residentFallbackAttempts"`

	Successful      int64    `json:"successfulRequests"`
	CPUMsPerSuccess *float64 `json:"replicaCpuMsPerSuccess"`
	PoolWaits       int64    `json:"poolWaits"`
	PoolWaitMs      float64  `json:"poolWaitMs"`
	CriticalWaits   int64    `json:"criticalPoolWaits"`
	CriticalWaitMs  float64  `json:"criticalPoolWaitMs"`
}

func loadRigCost(first, last []loadRigProcessMetrics, ok int64) *loadRigRunCost {
	if len(first) != 2 || len(last) != 2 || first[0].PID == first[1].PID || ok < 0 {
		return nil
	}
	c := &loadRigRunCost{Successful: ok, ResidentFallbacks: map[string]int64{}}
	var cpu float64
	for i, a := range first {
		b := last[i]
		if a.PID <= 0 || a.PID != b.PID || !b.At.After(a.At) || b.CPUUserSeconds < a.CPUUserSeconds || b.CPUSystemSeconds < a.CPUSystemSeconds {
			return nil
		}
		if b.NumGC < a.NumGC || b.PauseTotalNanos < a.PauseTotalNanos || b.MaxRSSBytes < a.MaxRSSBytes {
			return nil
		}
		c.GCRuns += uint64(b.NumGC - a.NumGC)
		c.GCPauseMs += float64(b.PauseTotalNanos-a.PauseTotalNanos) / 1e6
		c.PeakRSSMiB = max(c.PeakRSSMiB, float64(b.MaxRSSBytes)/(1<<20))
		for key, end := range b.Counters {
			if reason, found := strings.CutPrefix(key, "residentWrite.fallback:"); found {
				delta := end - a.Counters[key]
				if delta < 0 {
					return nil
				}
				if delta > 0 {
					c.ResidentFallbacks[reason] += delta
				}
			}
		}
		cpu += b.CPUUserSeconds - a.CPUUserSeconds + b.CPUSystemSeconds - a.CPUSystemSeconds
		for _, k := range []string{"dbPoolWaits", "dbPoolWaitNanos", "criticalPoolWaits", "criticalPoolWaitNanos"} {
			start, hasStart := a.Counters[k]
			end, hasEnd := b.Counters[k]
			if !hasStart || !hasEnd || start < 0 || end < start {
				return nil
			}
			delta := end - start
			switch k {
			case "dbPoolWaits":
				c.PoolWaits += delta
			case "dbPoolWaitNanos":
				c.PoolWaitMs += float64(delta) / 1e6
			case "criticalPoolWaits":
				c.CriticalWaits += delta
			case "criticalPoolWaitNanos":
				c.CriticalWaitMs += float64(delta) / 1e6
			}
		}
	}
	if ok > 0 {
		perSuccess := cpu * 1000 / float64(ok)
		c.CPUMsPerSuccess = &perSuccess
	}
	return c
}

func (c *loadRigRunCost) markdown() string {
	if c == nil {
		return "- Replica CPU and database pool waits unavailable.\n"
	}
	cpu := "n/a"
	if c.CPUMsPerSuccess != nil {
		cpu = fmt.Sprintf("%.2f ms", *c.CPUMsPerSuccess)
	}
	line := fmt.Sprintf("- Replica CPU per 2xx response %s (%d responses, including background CPU and drain). Main pool %d waits, %.2f ms total. Critical pool %d waits, %.2f ms total.\n", cpu, c.Successful, c.PoolWaits, c.PoolWaitMs, c.CriticalWaits, c.CriticalWaitMs)
	line += fmt.Sprintf("- Both replicas ran %d GC cycles with %.2f ms of cumulative pauses. Largest process lifetime RSS %.1f MiB.\n", c.GCRuns, c.GCPauseMs, c.PeakRSSMiB)
	if len(c.ResidentFallbacks) > 0 {
		line += fmt.Sprintf("- Resident write fallback attempts (including retries) %s.\n", loadRigCauses(c.ResidentFallbacks))
	}
	return line
}

func TestLoadRigGateRunCost(t *testing.T) {
	sample := func(pid int, n int64) loadRigProcessMetrics {
		return loadRigProcessMetrics{PID: pid, At: time.Unix(n, 0), CPUUserSeconds: float64(n), CPUSystemSeconds: float64(n) / 2, Counters: map[string]int64{"dbPoolWaits": n, "dbPoolWaitNanos": n * 1000000, "criticalPoolWaits": n * 2, "criticalPoolWaitNanos": n * 500000}}
	}
	a := []loadRigProcessMetrics{sample(1, 1), sample(2, 3)}
	b := []loadRigProcessMetrics{sample(1, 2), sample(2, 6)}
	b[0].Counters["residentWrite.fallback:concurrent commit"] = 3
	b[1].Counters["residentWrite.fallback:concurrent commit"] = 2
	b[0].NumGC = 4
	b[1].NumGC = 3
	b[0].PauseTotalNanos = 1250000
	b[1].MaxRSSBytes = 33 << 20
	c := loadRigCost(a, b, 120)
	if c == nil || c.ResidentFallbacks["concurrent commit"] != 5 || c.GCRuns != 7 || c.GCPauseMs != 1.25 || c.PeakRSSMiB != 33 {
		t.Fatalf("missing resource deltas %+v", c)
	}
	if c == nil || c.CPUMsPerSuccess == nil || *c.CPUMsPerSuccess != 50 || c.PoolWaits != 4 || c.PoolWaitMs != 4 || c.CriticalWaits != 8 || c.CriticalWaitMs != 2 {
		t.Fatalf("cost %+v", c)
	}
	if c = loadRigCost(a, b, 0); c == nil || c.CPUMsPerSuccess != nil || !strings.Contains(c.markdown(), "n/a") {
		t.Fatal("zero successes must not yield a rate")
	}
	if loadRigCost(a, b[:1], 5) != nil || loadRigCost(a, []loadRigProcessMetrics{b[0], sample(4, 5)}, 5) != nil {
		t.Fatal("missing or restarted process accepted")
	}
	b[1].Counters["dbPoolWaits"] = 1
	if loadRigCost(a, b, 5) != nil {
		t.Fatal("counter reset accepted")
	}
	delete(b[1].Counters, "dbPoolWaits")
	if loadRigCost(a, b, 5) != nil {
		t.Fatal("missing counter accepted")
	}
}

func TestLoadRigGateSnapshotCost(t *testing.T) {
	const route = "GET /api/issue-records"
	p := store.IssueReadSnapshotCounterPrefix + route + " "
	g := loadRigGate(nil, []map[string]int64{
		{p + "installedPolicy": 3, p + "installedOpenNanos": 6000000, p + "openErrors": 1, p + "errorOpenNanos": 4000000},
		{p + "sqlPolicy": 1, p + "sqlOpenNanos": 10000000},
	})
	s := g.ReadSources[route]
	if s.SnapshotReads != 4 || s.OpenErrors != 1 || s.InstalledOpenNanos != 6000000 || s.SQLOpenNanos != 10000000 || s.ErrorOpenNanos != 4000000 {
		t.Fatalf("snapshot accounting %+v", s)
	}
	if !strings.Contains(loadRigGateMarkdown(g), "25.0% | 2.00 | 10.00 | 1 | 4.00") {
		t.Fatal("incorrect per-path snapshot costs")
	}
	g = loadRigGate(nil, []map[string]int64{{p + "openErrors": 2, p + "errorOpenNanos": 8000000}, {}})
	if g.ReadSources[route].OpenErrors != 2 || !strings.Contains(loadRigGateMarkdown(g), "n/a | n/a | n/a | 2 | 4.00") {
		t.Fatal("failure-only route was lost or shown as zero")
	}
}

func (g loadRigGateReport) costMarkdown() string {
	var b strings.Builder
	b.WriteString(g.RunCost.markdown())
	for _, op := range slices.Sorted(maps.Keys(g.WarmupOverlap)) {
		w := g.WarmupOverlap[op]
		fmt.Fprintf(&b, "- Warm-up %s requests still in flight at measurement start %d, including %d timeouts and %d HTTP 503 responses. Last finished %.2f ms after the start. Excluded from measured request percentiles.\n", op, w.Count, w.Timeouts, w.Busy, w.LastFinishMs)
	}
	if len(g.ReadSources) == 0 {
		return b.String()
	}
	avg := func(ns, n int64) string {
		if n <= 0 || ns <= 0 {
			return "n/a"
		}
		return fmt.Sprintf("%.2f", float64(ns)/float64(n)/1e6)
	}
	b.WriteString("\nAll issue rows come from a SQL snapshot. The policy source affects snapshot opening time. SQL share excludes failed opens. Times are wall-clock means.\n\n| read route | requests | opened (installed / SQL) | SQL share | installed ms | SQL ms | failures | failed ms |\n|---|---:|---|---:|---:|---:|---:|---:|\n")
	for _, route := range slices.Sorted(maps.Keys(g.ReadSources)) {
		s := g.ReadSources[route]
		share := "n/a"
		if s.SnapshotReads > 0 {
			share = fmt.Sprintf("%.1f%%", 100*float64(s.SQLPolicy)/float64(s.SnapshotReads))
		}
		fmt.Fprintf(&b, "| `%s` | %d | %d (%d / %d) | %s | %s | %s | %d | %s |\n", route, s.Requests, s.SnapshotReads, s.InstalledPolicy, s.SQLPolicy, share, avg(s.InstalledOpenNanos, s.InstalledPolicy), avg(s.SQLOpenNanos, s.SQLPolicy), s.OpenErrors, avg(s.ErrorOpenNanos, s.OpenErrors))
	}
	return b.String()
}

// Several write refusals use the same user-facing message as a projection
// refusal. Prefer the server's fixed, typed cause over the response text.
func loadRigRefusal(h http.Header, message string) string {
	for _, line := range h.Values("Server-Timing") {
		for _, metric := range strings.Split(line, ",") {
			raw, ok := strings.CutPrefix(strings.TrimSpace(metric), "write-refused;desc=\"")
			if !ok {
				continue
			}
			desc, ok := strings.CutSuffix(raw, "\"")
			if !ok {
				continue
			}
			_, cause, ok := strings.Cut(desc, " ")
			if !ok {
				continue
			}
			switch cause {
			case "database_busy":
				return "database-busy"
			case "projection_gate_busy":
				return "projection-gate"
			case "workspace_lock_busy":
				return "workspace-lock"
			case "cold_slot_busy":
				return "cold-queue"
			case "write_lock_busy":
				return "write-lock"
			case "work_budget":
				return "work-budget"
			case "deadline":
				return "deadline"
			case "scratch_busy":
				return "scratch-busy"
			case "access_changed":
				return "access-changed"
			default:
				return "other-503"
			}
		}
	}
	switch {
	case strings.Contains(message, "busy with other requests"):
		return "cold-queue"
	case strings.Contains(message, "busy loading for other people"):
		return "busy-unspecified"
	case strings.Contains(message, "busy saving other changes"):
		return "write-lock"
	case strings.Contains(message, "Workspace is temporarily unavailable"):
		return "workspace-freshness"
	case strings.Contains(message, "Changes are temporarily unavailable"):
		return "sync-changes"
	default:
		return "other-503"
	}
}

func TestLoadRigGateRefusalCause(t *testing.T) {
	const msg = "The workspace is busy loading for other people"
	for key, want := range map[string]string{"database_busy": "database-busy", "workspace_lock_busy": "workspace-lock", "work_budget": "work-budget", "cold_slot_busy": "cold-queue", "write_lock_busy": "write-lock", "deadline": "deadline", "scratch_busy": "scratch-busy", "access_changed": "access-changed", "unrecognized": "other-503"} {
		h := http.Header{}
		h.Add("Server-Timing", "write-lock;dur=13")
		h.Add("Server-Timing", `write-work;dur=0, write-refused;desc="mutation.commit `+key+`"`)
		if got := loadRigRefusal(h, msg); got != want {
			t.Fatalf("%s got %s want %s", key, got, want)
		}
	}
	if got := loadRigRefusal(nil, msg); got != "busy-unspecified" {
		t.Fatal("ambiguous 503 classified without evidence")
	}
}

type loadRigWarmupStats struct {
	Count        int64   `json:"count"`
	Timeouts     int64   `json:"timeouts"`
	Busy         int64   `json:"status503"`
	LastFinishMs float64 `json:"lastFinishMs"`
}

type loadRigOverlap struct {
	mu    sync.Mutex
	stats loadRigWarmupStats
}

// A timed-out warm-up request can occupy a virtual user well into the
// measured window. Track it separately without moving the window boundary.
func (d *loadRigDriver) recordWarmupOverlap(op string, start int64, began time.Time, elapsed time.Duration, timeout bool, code int) {
	finish := began.Add(elapsed).UnixNano()
	if start == 0 || began.UnixNano() >= start || finish <= start {
		return
	}
	v, _ := d.warmupOverlap.LoadOrStore(op, &loadRigOverlap{})
	e := v.(*loadRigOverlap)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stats.Count++
	if timeout {
		e.stats.Timeouts++
	}
	if code == http.StatusServiceUnavailable {
		e.stats.Busy++
	}
	e.stats.LastFinishMs = max(e.stats.LastFinishMs, float64(finish-start)/1e6)
}

func TestLoadRigGateWarmupOverlap(t *testing.T) {
	d := loadRigDriver{}
	start := time.Unix(10, 0)
	before := start.Add(-time.Second)
	const op = "project.update"
	d.recordWarmupOverlap(op, start.UnixNano(), before, time.Second, false, 200)
	d.recordWarmupOverlap(op, start.UnixNano(), start, time.Second, true, 0)
	d.recordWarmupOverlap(op, start.UnixNano(), before, 30*time.Second, true, 0)
	d.recordWarmupOverlap(op, start.UnixNano(), before, 2*time.Second, false, 503)
	g := d.report("test", time.Second, 1, 0, nil, nil, nil, nil)["gate"].(loadRigGateReport)
	if len(g.Writes) != 0 || g.Timeouts != 0 || g.FailedRequests != 0 || g.WarmupOverlap[op] != (loadRigWarmupStats{Count: 2, Timeouts: 1, Busy: 1, LastFinishMs: 29000}) {
		t.Fatalf("warm-up crossed into measured results %+v", g)
	}
}
