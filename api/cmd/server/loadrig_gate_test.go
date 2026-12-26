//go:build loadtest

package main

// The single-workspace programme gate, as the load rig measures it. Every
// drive report carries a "gate" section (loadRigGate): write and read
// latency of the gate's routes, 503 refusals by cause, write-lock holds,
// full workspace reloads, Redis workspace-lock use by route and the source
// of issue reads. TestLoadRigGateSummary takes the medians of repeated runs
// and checks them against the gate's bounds.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// The gate's write and read operations (loadRigOps names). The delivery
// and revocation checks run only on a disposable probe database.
var (
	loadRigGateWrites = []string{"issue.update", "issue.comment", "issue.create", "issue.delete", "project.update", "document.create", "document.update", "document.delete", "integration.status"}
	loadRigGateReads  = []string{"issue.list", "issue.detail", "apikey.issue.list", "project.list", "document.list", "document.detail", "sync.changes", "search",
		"initiative.list", "label.list", "team.list", "user.list", "state.list", "issue-label.list"}
)

// Require enough successful observations to judge a percentile.
const loadRigGateMinRequests = 20

// A missing sample, a replica restart or a pre-instrumentation build
// must not appear as a run with zero reloads or refusals.
func loadRigGateCountersPresent(c map[string]int64) bool {
	for _, key := range []string{"reloadFulls", "reloadFullsLocked", "reloadFullsInstallOnly", "reloadIncrementals", "bootstrap.rejected", "resource.rejected"} {
		if _, ok := c[key]; !ok {
			return false
		}
	}
	return true
}

func loadRigGateTimeouts(s loadRigSummary) int64 {
	// Transport failures and HTTP response codes are disjoint in add.
	return s.Timeouts + s.Codes[strconv.Itoa(http.StatusRequestTimeout)] + s.Codes[strconv.Itoa(http.StatusGatewayTimeout)]
}

type loadRigGateOp struct {
	Requests  int64   `json:"requests"`
	OK        int64   `json:"ok"`
	P95Ms     float64 `json:"p95Ms"`
	P99Ms     float64 `json:"p99Ms"`
	Status4xx int64   `json:"status4xx"`
	Status5xx int64   `json:"status5xx"`
	Timeouts  int64   `json:"timeouts"`
}

type loadRigGateLockRoute struct {
	Acquisitions int64   `json:"acquisitions"`
	Waited       int64   `json:"waited"`
	WaitAvgMs    float64 `json:"waitAvgMs"`
	WaitMaxMs    float64 `json:"waitMaxMs"`
	Busy         int64   `json:"busy"`
	HoldAvgMs    float64 `json:"holdAvgMs"`
	HoldMaxMs    float64 `json:"holdMaxMs"`
}

type loadRigGateReadSource struct {
	ErrorOpenNanos     int64 `json:"errorOpenNanos"`
	SQLOpenNanos       int64 `json:"sqlOpenNanos"`
	InstalledOpenNanos int64 `json:"installedOpenNanos"`
	OpenErrors         int64 `json:"openErrors"`
	Requests           int64 `json:"requests"`
	SnapshotReads      int64 `json:"snapshotReads"`
	InstalledPolicy    int64 `json:"snapshotInstalledPolicy"`
	SQLPolicy          int64 `json:"snapshotSQLPolicy"`
}

type loadRigGateReport struct {
	backlog        *loadRigBacklogReport
	WarmupOverlap  map[string]loadRigWarmupStats `json:"warmupOverlap,omitempty"`
	RunCost        *loadRigRunCost               `json:"runCost"`
	Writes         map[string]loadRigGateOp      `json:"writes"`
	Reads          map[string]loadRigGateOp      `json:"reads"`
	ReplicaSamples int                           `json:"replicaSamples"`
	FailedRequests int64                         `json:"failedRequests"`
	// Response headers of GET /api/issue-records/bootstrap, null if undersampled.
	BootstrapFirstByteP95Ms *float64 `json:"bootstrapFirstByteP95Ms"`
	SuccessfulWrites        int64    `json:"successfulWrites"`
	// Refusals503 uses the write admission cause where present. The shared
	// busy message alone cannot identify which resource rejected a request.
	Refusals503     map[string]int64 `json:"refusals503"`
	Timeouts        int64            `json:"timeouts"`
	TransportErrors int64            `json:"transportErrors"`
	// Server-side refusal counts over the run (both replicas).
	FreshnessRefusals map[string]int64 `json:"serverFreshnessRefusals"`
	WorkspaceLockBusy int64            `json:"workspaceLockBusy"`
	ProjectionGate    map[string]int64 `json:"projectionGateRejected"`
	// writeMu holds over the run (both replicas): the longest and the 99th
	// percentile, read as histogram upper bounds, and the holds counted.
	WriteLockHolds     int64   `json:"writeLockHolds"`
	WriteLockMaxHoldMs float64 `json:"writeLockMaxHoldMs"`
	WriteLockP99HoldMs float64 `json:"writeLockP99HoldMs"`
	// Full workspace reloads: all of them, the ones built under writeMu,
	// the ones only installed under it, and incremental reloads.
	FullReloads         int64    `json:"fullReloads"`
	LockedFullReloads   int64    `json:"lockedFullReloads"`
	InstallOnlyReloads  int64    `json:"installOnlyFullReloads"`
	IncrementalReloads  int64    `json:"incrementalReloads"`
	FullReloadsPerWrite *float64 `json:"fullReloadsPerWrite"`
	// The Redis workspace lock by route, and the acquisitions made by the
	// gate's write routes ("hot writers").
	WorkspaceLock          map[string]loadRigGateLockRoute `json:"workspaceLock"`
	HotWriterLockAcquires  int64                           `json:"hotWriterLockAcquisitions"`
	WorkspaceLockAcquires  int64                           `json:"workspaceLockAcquisitions"`
	WorkspaceLockWaitMaxMs float64                         `json:"workspaceLockWaitMaxMs"`
	// Reads by source, for the routes that read from a SQL snapshot.
	ReadSources map[string]loadRigGateReadSource `json:"readSources"`
	// Null when this mix did not probe or did not collect enough samples.
	Probes                  *loadRigProbeCounts `json:"probes,omitempty"`
	DerivedStaleness        map[string]*float64 `json:"derivedStalenessP99Ms"`
	UnauthorisedOrTornReads *int64              `json:"unauthorisedOrTornReads"`
}

// loadRigGate builds a run's gate section from its operation summaries and
// the replicas' counter deltas over the measured window.
func loadRigGate(ops map[string]loadRigSummary, deltas []map[string]int64) loadRigGateReport {
	gate := loadRigGateReport{
		ReplicaSamples: len(deltas),
		Writes:         map[string]loadRigGateOp{}, Reads: map[string]loadRigGateOp{}, Refusals503: map[string]int64{},
		FreshnessRefusals: map[string]int64{}, ProjectionGate: map[string]int64{}, WorkspaceLock: map[string]loadRigGateLockRoute{},
		ReadSources:      map[string]loadRigGateReadSource{},
		DerivedStaleness: map[string]*float64{"projectProgress": nil, "search": nil},
	}
	gateOp := func(s loadRigSummary) loadRigGateOp {
		return loadRigGateOp{Requests: s.Count, OK: s.OK, P95Ms: s.P95Ms, P99Ms: s.P99Ms, Status4xx: s.Status4xx, Status5xx: s.Status5xx, Timeouts: loadRigGateTimeouts(s)}
	}
	writeRoutes := map[string]bool{}
	for _, name := range loadRigGateWrites {
		if request, exists := loadRigRequests[name]; exists {
			writeRoutes[request[1]] = true
		}
		if s, ok := ops[name]; ok {
			gate.Writes[name] = gateOp(s)
		}
	}
	for _, name := range loadRigGateReads {
		if s, ok := ops[name]; ok {
			gate.Reads[name] = gateOp(s)
		}
	}
	if s, ok := ops["page.bootstrap@ttfb"]; ok && s.OK >= loadRigGateMinRequests {
		p95 := s.P95Ms
		gate.BootstrapFirstByteP95Ms = &p95
	}
	requestsByRoute := map[string]int64{}
	for name, s := range ops {
		if strings.HasSuffix(name, "@ttfb") || name == "agent.loop-run.finish" {
			continue
		}
		requestsByRoute[s.Pattern] += s.Count
		for cause, n := range s.Busy503 {
			gate.Refusals503[cause] += n
		}
		if name == "probe.revoked" {
			// A 404, and only a 404, confirms the expected denial.
			gate.FailedRequests += s.Count - s.Codes["404"]
		} else {
			gate.FailedRequests += s.Count - s.OK
		}
		gate.Timeouts += loadRigGateTimeouts(s)
		gate.TransportErrors += s.Network
		if s.Class == "hot-write" || s.Class == "cold-write" {
			gate.SuccessfulWrites += s.OK
		}
	}
	holds := make([]int64, store.WriteLockHoldBuckets)
	lockRoutes := map[string]*[7]int64{} // acquisitions, waited, waitNanos, waitMax, busy, holdNanos, holdMax
	lockFields := []string{"acquisitions", "waited", "waitNanos", "waitMax", "busy", "holdNanos", "holdMax"}
	sources := map[string]*loadRigGateReadSource{}
	for _, c := range deltas {
		gate.FullReloads += c["reloadFulls"]
		gate.LockedFullReloads += c["reloadFullsLocked"]
		gate.InstallOnlyReloads += c["reloadFullsInstallOnly"]
		gate.IncrementalReloads += c["reloadIncrementals"]
		for _, gateName := range []string{"bootstrap", "resource"} {
			gate.ProjectionGate[gateName] += c[gateName+".rejected"]
		}
		for i := range holds {
			holds[i] += c[store.WriteLockHoldBucketKey(i)]
		}
		for key, value := range c {
			switch {
			case strings.HasPrefix(key, loadRigFreshnessRefusalPrefix):
				gate.FreshnessRefusals[strings.TrimPrefix(key, loadRigFreshnessRefusalPrefix)] += value
			case strings.HasPrefix(key, coordination.WorkspaceLockCounterPrefix):
				rest := strings.TrimPrefix(key, coordination.WorkspaceLockCounterPrefix)
				cut := strings.LastIndexByte(rest, ' ')
				if cut < 0 {
					continue
				}
				route, field := rest[:cut], rest[cut+1:]
				index := slices.Index(lockFields, field)
				if index < 0 {
					continue
				}
				entry := lockRoutes[route]
				if entry == nil {
					entry = &[7]int64{}
					lockRoutes[route] = entry
				}
				if strings.HasSuffix(field, "Max") {
					entry[index] = max(entry[index], value)
				} else {
					entry[index] += value
				}
			case strings.HasPrefix(key, store.IssueReadSnapshotCounterPrefix):
				rest := strings.TrimPrefix(key, store.IssueReadSnapshotCounterPrefix)
				cut := strings.LastIndexByte(rest, ' ')
				if cut < 0 {
					continue
				}
				route := rest[:cut]
				source := sources[route]
				if source == nil {
					source = &loadRigGateReadSource{}
					sources[route] = source
				}
				switch rest[cut+1:] {
				case "installedPolicy":
					source.InstalledPolicy += value
				case "openErrors":
					source.OpenErrors += value
				case "installedOpenNanos":
					source.InstalledOpenNanos += value
				case "sqlOpenNanos":
					source.SQLOpenNanos += value
				case "errorOpenNanos":
					source.ErrorOpenNanos += value
				case "sqlPolicy":
					source.SQLPolicy += value
				}
			}
		}
	}
	for route, entry := range lockRoutes {
		ms := func(nanos int64) float64 { return float64(nanos) / 1e6 }
		avg := func(nanos, n int64) float64 {
			if n == 0 {
				return 0
			}
			return ms(nanos) / float64(n)
		}
		lock := loadRigGateLockRoute{Acquisitions: entry[0], Waited: entry[1], WaitAvgMs: avg(entry[2], entry[1]), WaitMaxMs: ms(entry[3]), Busy: entry[4],
			HoldAvgMs: avg(entry[5], entry[0]), HoldMaxMs: ms(entry[6])}
		if lock.Acquisitions == 0 && lock.Busy == 0 {
			continue
		}
		gate.WorkspaceLock[route] = lock
		gate.WorkspaceLockAcquires += lock.Acquisitions
		gate.WorkspaceLockBusy += lock.Busy
		gate.WorkspaceLockWaitMaxMs = max(gate.WorkspaceLockWaitMaxMs, lock.WaitMaxMs)
		if writeRoutes[route] {
			gate.HotWriterLockAcquires += lock.Acquisitions
		}
	}
	for route, source := range sources {
		source.SnapshotReads = source.InstalledPolicy + source.SQLPolicy
		if source.SnapshotReads == 0 && source.OpenErrors == 0 {
			continue
		}
		source.Requests = requestsByRoute[route]
		gate.ReadSources[route] = *source
	}
	gate.WriteLockHolds, gate.WriteLockMaxHoldMs, gate.WriteLockP99HoldMs = loadRigHoldPercentiles(holds)
	if gate.SuccessfulWrites > 0 && gate.ReplicaSamples == 2 {
		ratio := float64(gate.FullReloads) / float64(gate.SuccessfulWrites)
		gate.FullReloadsPerWrite = &ratio
	}
	return gate
}

// loadRigHoldPercentiles reads the hold count, the longest hold and the 99th
// percentile (bucket upper bounds, ms) from a write-lock hold histogram.
func loadRigHoldPercentiles(buckets []int64) (int64, float64, float64) {
	total := int64(0)
	for _, n := range buckets {
		total += max(n, 0)
	}
	if total == 0 {
		return 0, 0, 0
	}
	bound := func(i int) float64 { return float64(store.WriteLockHoldBucketBoundNanos(i)) / 1e6 }
	longest, p99 := 0.0, 0.0
	for i := len(buckets) - 1; i >= 0; i-- {
		if buckets[i] > 0 {
			longest = bound(i)
			break
		}
	}
	rank := (total*99 + 99) / 100 // the ceil(0.99 * total)-th hold
	seen := int64(0)
	for i, n := range buckets {
		seen += max(n, 0)
		if seen >= rank {
			p99 = bound(i)
			break
		}
	}
	return total, longest, p99
}

func loadRigGateMarkdown(g loadRigGateReport) string {
	var b strings.Builder
	b.WriteString("\n## Gate counters\n\n")
	if g.ReplicaSamples != 2 {
		fmt.Fprintf(&b, "- Incomplete server counters (%d/2 replicas). The counts below are partial.\n", g.ReplicaSamples)
	}
	ratio := "n/a"
	if g.FullReloadsPerWrite != nil {
		ratio = loadRigGateNumber(*g.FullReloadsPerWrite)
	}
	fmt.Fprintf(&b, "- writeMu: %d holds, max ≤ %.0f ms, p99 ≤ %.1f ms (histogram bounds)\n", g.WriteLockHolds, g.WriteLockMaxHoldMs, g.WriteLockP99HoldMs)
	fmt.Fprintf(&b, "- full reloads: %d (built under writeMu %d, install only %d), incremental %d; %d successful writes, %s full reloads per write\n",
		g.FullReloads, g.LockedFullReloads, g.InstallOnlyReloads, g.IncrementalReloads, g.SuccessfulWrites, ratio)
	fmt.Fprintf(&b, "- Redis workspace lock: %d acquisitions (%d by gate write routes), %d busy, process lifetime peak wait %.0f ms\n", g.WorkspaceLockAcquires, g.HotWriterLockAcquires, g.WorkspaceLockBusy, g.WorkspaceLockWaitMaxMs)
	fmt.Fprintf(&b, "- 503 by cause (driver): %s; timeouts %d, transport errors %d\n", loadRigCauses(g.Refusals503), g.Timeouts, g.TransportErrors)
	fmt.Fprintf(&b, "- server freshness refusals by route: %s; projection gates rejected: %s\n", loadRigCauses(g.FreshnessRefusals), loadRigCauses(g.ProjectionGate))
	if len(g.WorkspaceLock) > 0 {
		b.WriteString("\n| workspace lock route | acquisitions | waited | wait avg ms | wait lifetime max ms | busy | hold avg ms | hold lifetime max ms |\n|---|---:|---:|---:|---:|---:|---:|---:|\n")
		routes := slices.Sorted(maps.Keys(g.WorkspaceLock))
		for _, route := range routes {
			l := g.WorkspaceLock[route]
			fmt.Fprintf(&b, "| `%s` | %d | %d | %.0f | %.0f | %d | %.0f | %.0f |\n", route, l.Acquisitions, l.Waited, l.WaitAvgMs, l.WaitMaxMs, l.Busy, l.HoldAvgMs, l.HoldMaxMs)
		}
	}
	b.WriteString(g.costMarkdown())
	if p := g.Probes; p != nil {
		fmt.Fprintf(&b, "\nDerived samples — progress %d, search %d. Revocations %d, paired reads %d, unauthorised %d, torn %d, incomplete %d.\n", p.ProjectSamples, p.SearchSamples, p.Revocations, p.PairedReads, p.Leaked, p.Torn, p.Incomplete)
	}
	return b.String()
}

// loadRigGateBound is one row of the gate: a value taken from every run's
// gate section and the bound it must not exceed.
type loadRigGateBound struct {
	name  string
	bound float64
	unit  string
	value func(g loadRigGateReport) (float64, bool)
}

func loadRigGateBounds() []loadRigGateBound {
	op := func(set func(loadRigGateReport) map[string]loadRigGateOp, name string, p99 bool) func(loadRigGateReport) (float64, bool) {
		return func(g loadRigGateReport) (float64, bool) {
			s, ok := set(g)[name]
			if !ok || s.OK < loadRigGateMinRequests || s.OK > s.Requests || s.P95Ms <= 0 || p99 && s.P99Ms <= 0 {
				return 0, false
			}
			if p99 {
				return s.P99Ms, true
			}
			return s.P95Ms, true
		}
	}
	writes := func(g loadRigGateReport) map[string]loadRigGateOp { return g.Writes }
	reads := func(g loadRigGateReport) map[string]loadRigGateOp { return g.Reads }
	bounds := []loadRigGateBound{}
	for _, name := range loadRigGateWrites {
		bounds = append(bounds,
			loadRigGateBound{name + " p95", 1000, "ms", op(writes, name, false)},
			loadRigGateBound{name + " p99", 2000, "ms", op(writes, name, true)})
	}
	for _, name := range loadRigGateReads {
		bounds = append(bounds, loadRigGateBound{name + " p95", 500, "ms", op(reads, name, false)})
	}
	count := func(get func(loadRigGateReport) int64) func(loadRigGateReport) (float64, bool) {
		return func(g loadRigGateReport) (float64, bool) { return float64(get(g)), true }
	}
	server := func(get func(loadRigGateReport) int64) func(loadRigGateReport) (float64, bool) {
		return func(g loadRigGateReport) (float64, bool) { return float64(get(g)), g.ReplicaSamples == 2 }
	}
	return append(bounds,
		loadRigGateBound{"bootstrap first byte p95", 1000, "ms", func(g loadRigGateReport) (float64, bool) {
			if g.BootstrapFirstByteP95Ms == nil {
				return 0, false
			}
			return *g.BootstrapFirstByteP95Ms, true
		}},
		loadRigGateBound{"503 workspace freshness", 0, "", count(func(g loadRigGateReport) int64 {
			return g.Refusals503["workspace-freshness"] + g.Refusals503["sync-changes"]
		})},
		loadRigGateBound{"503 projection gate", 0, "", count(func(g loadRigGateReport) int64 { return g.Refusals503["projection-gate"] })},
		loadRigGateBound{"503 unspecified busy response", 0, "", count(func(g loadRigGateReport) int64 { return g.Refusals503["busy-unspecified"] })},
		loadRigGateBound{"freshness refusals (server)", 0, "", server(func(g loadRigGateReport) int64 {
			var n int64
			for _, count := range g.FreshnessRefusals {
				n += count
			}
			return n
		})},
		loadRigGateBound{"projection gate rejections (server)", 0, "", server(func(g loadRigGateReport) int64 {
			return g.ProjectionGate["bootstrap"] + g.ProjectionGate["resource"]
		})},
		loadRigGateBound{"workspace lock busy (server)", 0, "", server(func(g loadRigGateReport) int64 { return g.WorkspaceLockBusy })},
		loadRigGateBound{"503 database busy", 0, "", count(func(g loadRigGateReport) int64 { return g.Refusals503["database-busy"] })},
		loadRigGateBound{"503 workspace lock", 0, "", count(func(g loadRigGateReport) int64 { return g.Refusals503["workspace-lock"] })},
		loadRigGateBound{"503 write lock / other", 0, "", count(func(g loadRigGateReport) int64 {
			var n int64
			for cause, v := range g.Refusals503 {
				switch cause {
				case "database-busy", "workspace-lock", "projection-gate", "busy-unspecified", "workspace-freshness", "sync-changes":
					continue
				}
				n += v
			}
			return n
		})},
		loadRigGateBound{"failed requests", 0, "", count(func(g loadRigGateReport) int64 { return g.FailedRequests })},
		loadRigGateBound{"transport errors", 0, "", count(func(g loadRigGateReport) int64 { return g.TransportErrors })},
		loadRigGateBound{"timeouts", 0, "", count(func(g loadRigGateReport) int64 { return g.Timeouts })},
		loadRigGateBound{"writeMu max hold", 1000, "ms", func(g loadRigGateReport) (float64, bool) {
			return g.WriteLockMaxHoldMs, g.ReplicaSamples == 2 && g.WriteLockHolds > 0
		}},
		loadRigGateBound{"writeMu p99 hold", 250, "ms", func(g loadRigGateReport) (float64, bool) {
			return g.WriteLockP99HoldMs, g.ReplicaSamples == 2 && g.WriteLockHolds > 0
		}},
		loadRigGateBound{"full reloads built under writeMu", 0, "", server(func(g loadRigGateReport) int64 { return g.LockedFullReloads })},
		loadRigGateBound{"full reloads per write", 0.01, "", func(g loadRigGateReport) (float64, bool) {
			if g.FullReloadsPerWrite == nil || g.ReplicaSamples != 2 || g.SuccessfulWrites == 0 {
				return 0, false
			}
			return *g.FullReloadsPerWrite, true
		}},
		loadRigGateBound{"Redis workspace-lock acquisitions by hot writers", 0, "", server(func(g loadRigGateReport) int64 { return g.HotWriterLockAcquires })},
		loadRigGateBound{"project progress staleness p99", 5000, "ms", func(g loadRigGateReport) (float64, bool) {
			return loadRigGateOptional(g.DerivedStaleness["projectProgress"])
		}},
		loadRigGateBound{"search staleness p99", 2000, "ms", func(g loadRigGateReport) (float64, bool) {
			return loadRigGateOptional(g.DerivedStaleness["search"])
		}},
		loadRigGateBound{"unauthorised or torn reads", 0, "", func(g loadRigGateReport) (float64, bool) {
			return loadRigGateOptional(g.UnauthorisedOrTornReads)
		}},
	)
}

func loadRigGateOptional[T int64 | float64](v *T) (float64, bool) {
	if v == nil {
		return 0, false
	}
	return float64(*v), true
}

func loadRigMedian(values []float64) float64 {
	sorted := slices.Clone(values)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

var loadRigRunSuffix = regexp.MustCompile(`-r\d+$`)

// Percentiles use the median of three runs. Counts, maxima and the
// reload ratio must respect their bounds on every run.
func loadRigGateSummary(title string, reports map[string]loadRigGateReport) (string, bool) {
	scenarios := map[string][]string{}
	for label := range reports {
		scenario := loadRigRunSuffix.ReplaceAllString(label, "")
		scenarios[scenario] = append(scenarios[scenario], label)
	}
	names := slices.Sorted(maps.Keys(scenarios))
	var b strings.Builder
	fmt.Fprintf(&b, "# Gate: %s\n\nRuns per scenario: ", title)
	for i, name := range names {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s %d", name, len(scenarios[name]))
	}
	b.WriteString(". Percentiles use the median of three runs. Other bounds use the worst run. A question mark means incomplete data.\n\n")
	fmt.Fprintf(&b, "| metric | bound | %s | worst | pass |\n|---|---:|%s---:|---|\n", strings.Join(names, " | "), strings.Repeat("---:|", len(names)))
	passed := len(names) != 0
	validRounds := map[string]bool{}
	for _, name := range names {
		labels := scenarios[name]
		slices.Sort(labels)
		hasBacklog := slices.ContainsFunc(labels, func(label string) bool { return reports[label].backlog != nil })
		if hasBacklog && slices.ContainsFunc(labels, func(label string) bool { return reports[label].backlog == nil }) {
			fmt.Fprintf(&b, "| %s post-commit checkpoints | all runs |%s | unknown |\n", name, strings.Repeat(" |", len(names)))
			passed = false
		}
		validRounds[name] = name != "" && slices.Equal(labels, []string{name + "-r1", name + "-r2", name + "-r3"})
		if !validRounds[name] {
			passed = false
		}
	}
	for _, g := range reports {
		missingCost := g.RunCost == nil || g.RunCost.CPUMsPerSuccess == nil || g.RunCost.Successful <= 0
		if g.backlog != nil && g.backlog.Status == "unknown" {
			passed = false
		}
		if missingCost || g.ReplicaSamples != 2 || len(g.Writes)+len(g.Reads) == 0 || g.Probes != nil && !g.Probes.complete() {
			passed = false
		}
	}
	for _, bound := range loadRigGateBounds() {
		cells, worst, measured := []string{}, 0.0, false
		incomplete := false
		for _, name := range names {
			values := []float64{}
			for _, label := range scenarios[name] {
				if value, ok := bound.value(reports[label]); ok {
					values = append(values, value)
				}
			}
			if len(values) == 0 {
				cells = append(cells, "")
				continue
			}
			value := slices.Max(values)
			cell := loadRigGateNumber(value)
			percentile := strings.Contains(bound.name, "p95") || strings.Contains(bound.name, "p99")
			if len(values) != 3 || !validRounds[name] {
				cell += " ?"
				incomplete = true
				if percentile {
					cells = append(cells, cell)
					continue
				}
			} else if percentile {
				value = loadRigMedian(values)
				cell = loadRigGateNumber(value)
			}
			cells = append(cells, cell)
			worst, measured = max(worst, value), true
		}
		verdict := "yes"
		switch {
		case measured && worst > bound.bound:
			verdict, passed = "**no**", false
		case !measured || incomplete:
			verdict, passed = "unknown", false
		}
		worstCell := ""
		if measured {
			worstCell = loadRigGateNumber(worst)
		}
		fmt.Fprintf(&b, "| %s | ≤ %s%s | %s | %s | %s |\n", bound.name, loadRigGateNumber(bound.bound), bound.unit, strings.Join(cells, " | "), worstCell, verdict)
	}
	if passed {
		b.WriteString("\n**Gate passed.**\n")
	} else {
		b.WriteString("\n**Gate failed or incomplete.**\n")
	}
	for _, label := range slices.Sorted(maps.Keys(reports)) {
		fmt.Fprintf(&b, "\n### %s\n\n", label)
		g := reports[label]
		if !validRounds[loadRigRunSuffix.ReplaceAllString(label, "")] {
			b.WriteString("- Incomplete repetitions. Each scenario requires r1, r2 and r3.\n")
		}
		b.WriteString(g.costMarkdown())
		if g.backlog != nil {
			b.WriteString(g.backlog.markdown())
		}
		if len(g.Refusals503) > 0 {
			fmt.Fprintf(&b, "- HTTP 503 responses by cause %s.\n", loadRigCauses(g.Refusals503))
		}
	}
	return b.String(), passed
}

func loadRigGateNumber(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

var (
	loadRigGateOut   = flag.String("loadrig.gate-out", "", "gate markdown output path")
	loadRigGateTitle = flag.String("loadrig.gate-title", "load rig gate", "gate report title")
)

// TestLoadRigGateSummary accepts drive reports as positional arguments.
// Preserve the diagnostic report even when a required measure is missing.
func TestLoadRigGateSummary(t *testing.T) {
	if *loadRigGateOut == "" {
		t.Skip("run through scripts/loadrig/loadrig.sh gate")
	}
	reports := map[string]loadRigGateReport{}
	topology := ""
	for _, path := range flag.Args() {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var report struct {
			Backlog  json.RawMessage `json:"postCommitBacklog"`
			Replicas []struct {
				PID int `json:"pid"`
			} `json:"replicas"`
			Label    string             `json:"label"`
			Gate     *loadRigGateReport `json:"gate"`
			Settings struct {
				Topology        string  `json:"topology"`
				VUs             int     `json:"vus"`
				ThinkMs         int     `json:"thinkMs"`
				Issues          int     `json:"issues"`
				DurationSeconds float64 `json:"durationSeconds"`
			} `json:"settings"`
		}
		if err := json.Unmarshal(raw, &report); err != nil || report.Label == "" || report.Gate == nil {
			t.Fatalf("%s: missing drive report or gate section", filepath.Base(path))
		}
		if _, duplicate := reports[report.Label]; duplicate {
			t.Fatalf("duplicate report label %q", report.Label)
		}
		settings := report.Settings
		if settings.Topology != "pg2" && settings.Topology != "mysql2" || topology != "" && topology != settings.Topology ||
			settings.VUs != 50 || settings.ThinkMs != 300 || settings.Issues != 50000 || settings.DurationSeconds != 60 {
			t.Fatalf("%s: expected one database, 50k issues, 50 VUs, 300 ms think time and a 60 s run", filepath.Base(path))
		}
		if *loadRigEnableBacklog || report.Backlog != nil {
			var pids []int
			if len(report.Replicas) == 2 && report.Replicas[1].PID > 0 && report.Replicas[0].PID != report.Replicas[1].PID {
				pids = []int{report.Replicas[0].PID, report.Replicas[1].PID}
			}
			report.Gate.backlog = loadRigBacklogForGate(report.Backlog, pids...)
		}
		topology = settings.Topology
		reports[report.Label] = *report.Gate
	}
	markdown, passed := loadRigGateSummary(*loadRigGateTitle, reports)
	if err := os.WriteFile(*loadRigGateOut, []byte(markdown), 0o644); err != nil {
		t.Fatal(err)
	}
	if !passed {
		t.Fatalf("gate failed or incomplete; see %s", *loadRigGateOut)
	}
}

// TestLoadRigGateFromCounters checks the gate section built from operation
// summaries and two replicas' counter deltas, and the medians and verdicts
// of the summary.
func TestLoadRigGateFromCounters(t *testing.T) {
	ops := map[string]loadRigSummary{
		"issue.update": {Count: 100, OK: 90, P95Ms: 400, P99Ms: 900, Class: "hot-write", Pattern: "PATCH /api/issue-records/{id}",
			Busy503: map[string]int64{"busy-unspecified": 2}, Status5xx: 2},
		"issue.detail":        {Count: 50, OK: 50, P95Ms: 80, Class: "hot-read", Pattern: "GET /api/issue-records/{id}"},
		"page.bootstrap@ttfb": {Count: 20, OK: 20, P95Ms: 120},
	}
	hold := func(d time.Duration) int { // the bucket a hold of d falls in
		for i := range store.WriteLockHoldBuckets {
			if store.WriteLockHoldBucketBoundNanos(i) >= d.Nanoseconds() {
				return i
			}
		}
		return store.WriteLockHoldBuckets - 1
	}
	route := "PATCH /api/issue-records/{id}"
	first := map[string]int64{
		"reloadFulls": 2, "reloadFullsLocked": 1, "reloadFullsInstallOnly": 1, "reloadIncrementals": 5, "bootstrap.rejected": 1,
		store.WriteLockHoldBucketKey(hold(time.Millisecond)): 98, store.WriteLockHoldBucketKey(hold(300 * time.Millisecond)): 1,
		coordination.WorkspaceLockCounterPrefix + route + " acquisitions": 3, coordination.WorkspaceLockCounterPrefix + route + " waitMax": int64(40 * time.Millisecond),
		coordination.WorkspaceLockCounterPrefix + "background busy":                          1,
		store.IssueReadSnapshotCounterPrefix + "GET /api/issue-records/{id} installedPolicy": 30,
		loadRigFreshnessRefusalPrefix + "GET /api/search":                                    4,
	}
	second := map[string]int64{
		"reloadFulls": 1, "reloadFullsInstallOnly": 1, store.WriteLockHoldBucketKey(hold(2 * time.Second)): 1,
		coordination.WorkspaceLockCounterPrefix + route + " waitMax":                   int64(70 * time.Millisecond),
		store.IssueReadSnapshotCounterPrefix + "GET /api/issue-records/{id} sqlPolicy": 5,
	}
	gate := loadRigGate(ops, []map[string]int64{first, second})
	if gate.SuccessfulWrites != 90 || gate.FullReloads != 3 || gate.LockedFullReloads != 1 || gate.InstallOnlyReloads != 2 || gate.IncrementalReloads != 5 {
		t.Fatalf("writes/reloads = %d %d %d %d %d", gate.SuccessfulWrites, gate.FullReloads, gate.LockedFullReloads, gate.InstallOnlyReloads, gate.IncrementalReloads)
	}
	if want := 3.0 / 90; gate.FullReloadsPerWrite == nil || *gate.FullReloadsPerWrite != want {
		t.Fatalf("full reloads per write = %v, want %v", gate.FullReloadsPerWrite, want)
	}
	if gate.WriteLockHolds != 100 || gate.WriteLockMaxHoldMs < 2000 || gate.WriteLockMaxHoldMs > 2000*1.19 {
		t.Fatalf("holds = %d, max %v ms", gate.WriteLockHolds, gate.WriteLockMaxHoldMs)
	}
	// The 99th of 100 holds is the 300 ms one.
	if gate.WriteLockP99HoldMs < 300 || gate.WriteLockP99HoldMs > 300*1.19 {
		t.Fatalf("p99 hold = %v ms", gate.WriteLockP99HoldMs)
	}
	lock := gate.WorkspaceLock[route]
	if lock.Acquisitions != 3 || lock.WaitMaxMs != 70 || gate.HotWriterLockAcquires != 3 || gate.WorkspaceLockBusy != 1 || gate.WorkspaceLock["background"].Busy != 1 {
		t.Fatalf("workspace lock = %+v, hot %d, busy %d", lock, gate.HotWriterLockAcquires, gate.WorkspaceLockBusy)
	}
	source := gate.ReadSources["GET /api/issue-records/{id}"]
	if source != (loadRigGateReadSource{Requests: 50, SnapshotReads: 35, InstalledPolicy: 30, SQLPolicy: 5}) {
		t.Fatalf("read source = %+v", source)
	}
	if gate.Refusals503["busy-unspecified"] != 2 || gate.ProjectionGate["bootstrap"] != 1 || gate.FreshnessRefusals["GET /api/search"] != 4 {
		t.Fatalf("refusals = %v %v %v", gate.Refusals503, gate.ProjectionGate, gate.FreshnessRefusals)
	}
	if gate.BootstrapFirstByteP95Ms == nil || *gate.BootstrapFirstByteP95Ms != 120 {
		t.Fatalf("bootstrap first byte = %v", gate.BootstrapFirstByteP95Ms)
	}

}

type loadRigTimeoutTransport struct{}

func (loadRigTimeoutTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))}, nil
}

func TestLoadRigGateErrorBodyTimeout(t *testing.T) {
	driver := loadRigDriver{stats: map[string]*loadRigOpStats{}}
	driver.startAt.Store(1)
	client := &http.Client{Transport: loadRigTimeoutTransport{}}
	vu := &loadRigVU{base: "http://localhost"}
	driver.request(t.Context(), vu, client, "page.bootstrap", http.MethodGet, "/", nil, nil)
	report := driver.report("test", time.Second, 1, 0, nil, nil, nil, nil)
	gate := report["gate"].(loadRigGateReport)
	if gate.Timeouts != 1 || gate.FailedRequests != 1 || gate.Refusals503["other-503"] != 1 ||
		gate.TransportErrors != 0 || gate.BootstrapFirstByteP95Ms != nil {
		t.Fatalf("error body timeout must be counted once: %+v", gate)
	}
}

func TestLoadRigGateRejectsIncompleteRuns(t *testing.T) {
	ops := map[string]loadRigSummary{
		"issue.update":        {Class: "hot-write", Count: 25, Timeouts: 2, Network: 1, Codes: map[string]int64{"408": 1, "504": 1, "403": 20}},
		"page.bootstrap@ttfb": {Count: 25, Timeouts: 25, P95Ms: 5},
	}
	g := loadRigGate(ops, nil)
	if g.Timeouts != 4 || g.TransportErrors != 1 || g.FailedRequests != 25 || g.FullReloadsPerWrite != nil || g.BootstrapFirstByteP95Ms != nil {
		t.Fatalf("gate: %+v", g)
	}
	reports := map[string]loadRigGateReport{"realtime-r1": g, "realtime-r2": g, "realtime-r3": g}
	md, passed := loadRigGateSummary("test", reports)
	if passed || !strings.Contains(md, "| issue.update p95 | ≤ 1000ms |  |  | unknown |") || !strings.Contains(md, "| full reloads built under writeMu | ≤ 0 |  |  | unknown |") {
		t.Fatalf("missing samples judged as successful:\n%s", md)
	}
}

func TestLoadRigGateCompleteAndMissingCounters(t *testing.T) {
	// Synthetic observations model a future run with all producers.
	zero, violations := 0.0, int64(0)
	g := loadRigGateReport{
		Writes: map[string]loadRigGateOp{}, Reads: map[string]loadRigGateOp{}, ReplicaSamples: 2,
		RunCost: &loadRigRunCost{Successful: 250, CPUMsPerSuccess: &zero}, BootstrapFirstByteP95Ms: &zero, WriteLockHolds: 20, FullReloadsPerWrite: &zero,
		DerivedStaleness: map[string]*float64{"projectProgress": &zero, "search": &zero}, UnauthorisedOrTornReads: &violations,
	}
	op := loadRigGateOp{Requests: 25, OK: 25, P95Ms: 100, P99Ms: 200}
	for _, name := range loadRigGateWrites {
		g.Writes[name] = op
		g.SuccessfulWrites += op.OK
	}
	for _, name := range loadRigGateReads {
		g.Reads[name] = op
	}
	reports := map[string]loadRigGateReport{"mix-r1": g, "mix-r2": g, "mix-r3": g}
	if md, passed := loadRigGateSummary("test", reports); !passed {
		t.Fatalf("complete measurements failed:\n%s", md)
	}
	partial := g
	partial.backlog = &loadRigBacklogReport{Status: "unknown"}
	reports["mix-r2"] = partial
	if md, ok := loadRigGateSummary("test", reports); ok || !strings.Contains(md, "Status unknown") {
		t.Fatal("invalid backlog accepted")
	}
	partial.backlog.Status = "pending"
	if _, ok := loadRigGateSummary("test", reports); ok {
		t.Fatal("missing backlog rounds accepted")
	}
	reports["mix-r1"], reports["mix-r3"] = partial, partial
	if _, ok := loadRigGateSummary("test", reports); !ok {
		t.Fatal("pending jobs treated as missing observations")
	}
	partial.backlog.Status = "unknown"
	if _, ok := loadRigGateSummary("test", reports); ok {
		t.Fatal("unknown backlog accepted")
	}
	reports["mix-r1"], reports["mix-r2"], reports["mix-r3"] = g, g, g
	delete(reports, "mix-r3")
	reports["mix-r4"] = g
	if _, passed := loadRigGateSummary("test", reports); passed {
		t.Fatal("missing third repetition accepted")
	}
	delete(reports, "mix-r4")
	missing := g
	missing.RunCost = nil
	reports["mix-r3"] = missing
	if _, passed := loadRigGateSummary("test", reports); passed {
		t.Fatal("missing replica cost accepted")
	}
	g.UnauthorisedOrTornReads = nil
	reports["mix-r3"] = g
	if _, passed := loadRigGateSummary("test", reports); passed {
		t.Fatal("a missing observation passed as zero")
	}
}

func TestLoadRigGateRepetitions(t *testing.T) {
	run := func(p95 float64) loadRigGateReport {
		return loadRigGateReport{
			Writes:         map[string]loadRigGateOp{"issue.update": {Requests: 100, OK: 100, P95Ms: p95, P99Ms: 1800}},
			ReplicaSamples: 2, WriteLockHolds: 10, WriteLockMaxHoldMs: 800,
		}
	}
	clean, slow := run(300), run(1500)
	slow.Timeouts = 1
	slow.WriteLockMaxHoldMs = 1010
	reports := map[string]loadRigGateReport{"realtime-r1": clean, "realtime-r2": slow, "realtime-r3": clean}
	md, passed := loadRigGateSummary("test", reports)
	if passed || !strings.Contains(md, "| issue.update p95 | ≤ 1000ms | 300 | 300 | yes |") ||
		!strings.Contains(md, "| timeouts | ≤ 0 | 1 | 1 | **no** |") ||
		!strings.Contains(md, "| writeMu max hold | ≤ 1000ms | 1010 | 1010 | **no** |") {
		t.Fatalf("one slow run:\n%s", md)
	}
	reports["realtime-r3"] = slow
	md, _ = loadRigGateSummary("test", reports)
	if !strings.Contains(md, "| issue.update p95 | ≤ 1000ms | 1500 | 1500 | **no** |") {
		t.Fatalf("two slow runs:\n%s", md)
	}
	delete(reports, "realtime-r3")
	md, passed = loadRigGateSummary("test", reports)
	if passed || !strings.Contains(md, "| issue.update p95 | ≤ 1000ms | 1500 ? |  | unknown |") {
		t.Fatalf("only two runs:\n%s", md)
	}
}

func TestLoadRigGateWriteRefusalHeaders(t *testing.T) {
	for _, tc := range []struct {
		cause, retry, message string
		err                   error
	}{
		{"workspace-lock", "1", writeLockBusyMessage, fmt.Errorf("busy: %w", coordination.ErrWorkspaceLockBusy)},
		{"write-lock", "2", writeLockBusyMessage, store.ErrWriteLockBusy},
		{"projection-gate", "1", metadataReadBusyMessage, nil},
	} {
		t.Run(tc.cause, func(t *testing.T) {
			handler := markInteractiveWrites(apiErrorEnvelope(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.err != nil {
					respondMutation(w, tc.err, http.StatusOK, nil)
					return
				}
				store.WriteAdmissionFrom(r.Context()).Refuse(telemetry.Authorization, "projection_gate_busy")
				(&metadataReadGate{}).busy(w, time.Second)
			})))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/projects/example", nil))
			res := w.Result()
			defer res.Body.Close()
			if res.StatusCode != 503 || res.Header.Get("Retry-After") != tc.retry {
				t.Fatalf("status %d, Retry-After %q", res.StatusCode, res.Header.Get("Retry-After"))
			}
			if !strings.Contains(w.Body.String(), tc.message) {
				t.Fatalf("expected busy message %q, got %s", tc.message, w.Body)
			}
			if got := loadRigRefusal(nil, w.Body.String()); got != "busy-unspecified" {
				t.Fatalf("shared response text classified as %q", got)
			}
			if got := loadRigRefusal(res.Header, w.Body.String()); got != tc.cause {
				t.Fatalf("Server-Timing %q classified as %q, want %q", res.Header.Values("Server-Timing"), got, tc.cause)
			}
		})
	}
}

func TestLoadRigGateOutcomeLatency(t *testing.T) {
	const op = "project.update"
	d := loadRigDriver{stats: map[string]*loadRigOpStats{}}
	s := d.opStats(op)
	s.add(200, time.Millisecond, "", false, false, "", nil)
	s.add(200, 3*time.Millisecond, "", false, false, "", nil)
	s.add(503, 8*time.Millisecond, "workspace-lock", false, false, "", nil)
	// The 503 headers arrived but reading the body timed out.
	s.add(503, 31*time.Millisecond, "projection-gate", true, true, "", nil)
	s.add(0, 12*time.Millisecond, "", true, false, "", nil)
	report := d.report("test", time.Second, 1, 0, nil, nil, nil, nil)
	gate := report["gate"].(loadRigGateReport)
	if gate.Writes[op].P95Ms != 31 || gate.Writes[op].OK != 2 || gate.FailedRequests != 3 || gate.Refusals503["projection-gate"] != 1 {
		t.Fatalf("aggregate changed: %+v", gate)
	}
	groups := loadRigReportedOutcomes(t, report, op)
	if len(groups) != 4 {
		t.Fatalf("outcome groups = %+v", groups)
	}
	for label, want := range map[string]float64{"200": 3, "503": 8, "timeout": 31, "transport": 12} {
		entry := groups[label]
		n := 1
		if label == "200" {
			n = 2
		}
		if entry.Count != n || entry.Samples != n || entry.P95Ms == nil || *entry.P95Ms != want {
			t.Fatalf("%s = %+v, want %d samples, p95 %g", label, entry, n, want)
		}
	}
}

func TestLoadRigGateOutcomeReservoir(t *testing.T) {
	const op = "project.update"
	d := loadRigDriver{stats: map[string]*loadRigOpStats{}}
	s := d.opStats(op)
	// Place one rare outcome at the slot the next sample will replace.
	rng := func() *rand.Rand { return rand.New(rand.NewPCG(41, 29)) }
	probe, random := rng(), rng()
	slot := int(probe.Int64N(loadRigReservoir + 1))
	for slot >= loadRigReservoir {
		random.Int64N(loadRigReservoir + 1)
		slot = int(probe.Int64N(loadRigReservoir + 1))
	}
	for i := range loadRigReservoir {
		if i == slot {
			s.add(503, 5*time.Millisecond, "workspace-lock", false, false, "", nil)
		} else {
			s.add(200, time.Millisecond, "", false, false, "", nil)
		}
	}
	s.add(0, 30*time.Millisecond, "", true, true, "", random)
	groups := loadRigReportedOutcomes(t, d.report("test", time.Second, 1, 0, nil, nil, nil, nil), op)
	ok, busy, timeout := groups["200"], groups["503"], groups["timeout"]
	if len(groups) != 3 || busy.Count != 1 || busy.Samples != 0 || busy.P95Ms != nil ||
		ok.Count != loadRigReservoir-1 || ok.Samples != ok.Count || ok.P95Ms == nil || *ok.P95Ms != 1 ||
		timeout.Count != 1 || timeout.Samples != 1 || timeout.P95Ms == nil || *timeout.P95Ms != 30 {
		t.Fatalf("reservoir outcomes = %+v", groups)
	}
}

type loadRigReportedLatency struct {
	Count   int
	Samples int
	P95Ms   *float64
}

func loadRigReportedOutcomes(t *testing.T, report map[string]any, op string) map[string]loadRigReportedLatency {
	t.Helper()
	data, err := json.Marshal(report["ops"])
	if err != nil {
		t.Fatal(err)
	}
	var ops map[string]struct {
		LatencyByOutcome map[string]loadRigReportedLatency `json:"latencyByOutcome"`
	}
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatal(err)
	}
	return ops[op].LatencyByOutcome
}
