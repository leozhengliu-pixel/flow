//go:build loadtest

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/store"
)

var loadRigEnableBacklog = flag.Bool("loadrig.backlog", false, "sample shared post-commit jobs on the first replica at four load checkpoints")

const loadRigBacklogRecovery = 5 * time.Second

type loadRigBacklogPoint struct {
	*loadRigBacklogSample
	Failure string `json:"failure,omitempty"`
}

type loadRigBacklogReport struct {
	StartupPIDs    []int               `json:"startupPids"`
	RecoveryPIDs   []int               `json:"recoveryPids"`
	Before         loadRigBacklogPoint `json:"before"`
	Midpoint       loadRigBacklogPoint `json:"midpoint"`
	AfterRequests  loadRigBacklogPoint `json:"afterRequests"`
	Recovery       loadRigBacklogPoint `json:"recovery"`
	RecoveryWaitMs int64               `json:"recoveryWaitMs"`
	Status         string              `json:"status"`
}

type loadRigBacklogDriver struct {
	report   loadRigBacklogReport
	endpoint string
	client   http.Client
	middle   chan loadRigBacklogPoint
	recovery chan loadRigBacklogPoint
}

func newLoadRigBacklog(workspace string, urls []string) *loadRigBacklogDriver {
	b := &loadRigBacklogDriver{middle: make(chan loadRigBacklogPoint, 1)}
	// Do not reuse a VU cookie jar, ambient proxy or a connection on which
	// net/http could retry this GET. The database is shared by both replicas.
	b.client = http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if workspace == loadRigWorkspace && len(urls) > 0 {
		if endpoint := loadRigBacklogOrigin(urls[0]); endpoint != "" {
			b.endpoint = endpoint + loadRigBacklogPath
		}
	}
	return b
}

func loadRigBacklogOrigin(raw string) string {
	addr, err := netip.ParseAddrPort(strings.TrimPrefix(raw, "http://"))
	if err != nil || !strings.HasPrefix(raw, "http://") || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 {
		return ""
	}
	return "http://" + addr.String()
}

func (b *loadRigBacklogDriver) checkpoint(parent context.Context) loadRigBacklogPoint {
	if b.endpoint == "" {
		return loadRigBacklogPoint{Failure: "unavailable"}
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.endpoint, nil)
	if err != nil {
		return loadRigBacklogPoint{Failure: "invalid endpoint"}
	}
	req.Header.Set("X-Workspace-Key", loadRigWorkspace)
	resp, err := b.client.Do(req)
	if err != nil {
		return loadRigBacklogPoint{Failure: "request failed"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return loadRigBacklogPoint{Failure: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	const maxBytes = 2048
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || ctx.Err() != nil || len(raw) > maxBytes {
		return loadRigBacklogPoint{Failure: "incomplete response"}
	}
	return decodeLoadRigBacklog(raw)
}

// Missing or null fields must never turn into a zero-valued queue.
func decodeLoadRigBacklog(raw []byte) loadRigBacklogPoint {
	invalid := loadRigBacklogPoint{Failure: "invalid sample"}
	var sample loadRigBacklogSample
	if json.Unmarshal(raw, &sample) != nil || sample.PID <= 0 || sample.At.IsZero() || sample.Queue == nil {
		return invalid
	}
	var wire struct {
		Failure string                     `json:"failure"`
		Queue   map[string]json.RawMessage `json:"queue"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Failure != "" {
		return invalid
	}
	for _, key := range []string{"total", "due", "leased", "expiredLeases", "retryPending", "oldestOverdueMs", "truncated"} {
		if value := wire.Queue[key]; len(value) == 0 || string(value) == "null" {
			return invalid
		}
	}
	q := sample.Queue
	if q.Total < 0 || q.Due < 0 || q.Leased < 0 || q.ExpiredLeases < 0 || q.RetryPending < 0 || q.OldestOverdueMs < 0 ||
		q.Due > q.Total-q.Leased || q.ExpiredLeases > q.Due || q.RetryPending > q.Total-q.Leased-q.ExpiredLeases ||
		(q.Due == 0 && q.OldestOverdueMs != 0) {
		return invalid
	}
	return loadRigBacklogPoint{loadRigBacklogSample: &sample}
}

func (b *loadRigBacklogDriver) startMidpoint(window context.Context, start time.Time, duration time.Duration) {
	go func() {
		if !scalePause(window, time.Until(start.Add(duration/2))) || window.Err() != nil {
			b.middle <- loadRigBacklogPoint{Failure: "window ended"}
			return
		}
		b.middle <- b.checkpoint(window)
	}()
}

// Sample as soon as the last request returns. The final process metrics
// and the per-route report can take longer than the entire recovery window.
func (b *loadRigBacklogDriver) drained(ctx context.Context) {
	b.report.AfterRequests = b.checkpoint(ctx)
	b.report.RecoveryWaitMs = loadRigBacklogRecovery.Milliseconds()
	b.recovery = make(chan loadRigBacklogPoint, 1)
	deadline := time.Now().Add(loadRigBacklogRecovery)
	go func() {
		if !scalePause(ctx, time.Until(deadline)) || ctx.Err() != nil {
			b.recovery <- loadRigBacklogPoint{Failure: "cancelled"}
			return
		}
		b.recovery <- b.checkpoint(ctx)
	}()
}

func (b *loadRigBacklogDriver) finish(firstPID, lastPID int) *loadRigBacklogReport {
	r := &b.report
	r.Midpoint = <-b.middle
	r.Recovery = <-b.recovery
	r.Status = r.status(firstPID, lastPID)
	return r
}

// Compare the launcher, both measurement boundaries and a final process
// sample. Only the first replica queries the shared job table.
func (b *loadRigBacklogDriver) verifyReplicas(ctx context.Context, pids, urls []string, first, last []loadRigProcessMetrics) {
	r := &b.report
	r.Status = "unknown"
	r.StartupPIDs, r.RecoveryPIDs = nil, nil
	if len(pids) != len(first) || len(urls) != len(first) || len(last) != len(first) || len(first) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for i, raw := range pids {
		pid, err := strconv.Atoi(raw)
		if err != nil || pid <= 0 || first[i].PID != pid || last[i].PID != pid || slices.Contains(r.StartupPIDs, pid) {
			return
		}
		r.StartupPIDs = append(r.StartupPIDs, pid)
		endpoint := loadRigBacklogOrigin(urls[i])
		if endpoint == "" {
			return
		}
		sample, err := loadRigMetrics(ctx, &b.client, endpoint)
		if err != nil || sample.PID != pid {
			return
		}
		r.RecoveryPIDs = append(r.RecoveryPIDs, sample.PID)
	}
	r.Status = r.status(first[0].PID, last[0].PID)
}

func (r *loadRigBacklogReport) status(firstPID, lastPID int) string {
	if firstPID <= 0 || firstPID != lastPID {
		return "unknown"
	}
	for _, p := range []loadRigBacklogPoint{r.Before, r.Midpoint, r.AfterRequests, r.Recovery} {
		if p.Failure != "" || p.loadRigBacklogSample == nil || p.PID != firstPID || p.Queue == nil || p.Queue.Truncated {
			return "unknown"
		}
	}
	if r.RecoveryWaitMs != loadRigBacklogRecovery.Milliseconds() || r.Before.At.IsZero() ||
		!r.Before.At.Before(r.Midpoint.At) || !r.Midpoint.At.Before(r.AfterRequests.At) ||
		r.Recovery.At.Sub(r.AfterRequests.At) < loadRigBacklogRecovery {
		return "unknown"
	}
	if r.Recovery.Queue.Drained() {
		return "drained"
	}
	return "pending"
}

func (r *loadRigBacklogReport) markdown() string {
	var out strings.Builder
	fmt.Fprintf(&out, "\n## Post-commit backlog\n\nFirst replica only. Recovery after %d ms. Status %s. Truncated counts are lower bounds. Overdue time measures scheduling delay.\n\n", r.RecoveryWaitMs, r.Status)
	out.WriteString("| Checkpoint | PID | Total | Due | Leased | Expired leases | Retry pending | Oldest overdue ms | Truncated | Failure |\n|---|---|---|---|---|---|---|---|---|---|\n")
	for i, p := range []loadRigBacklogPoint{r.Before, r.Midpoint, r.AfterRequests, r.Recovery} {
		name := []string{"Before load", "Midpoint", "After requests", "Recovery"}[i]
		if p.loadRigBacklogSample == nil || p.Queue == nil {
			fmt.Fprintf(&out, "| %s | — | — | — | — | — | — | — | — | %s |\n", name, p.Failure)
			continue
		}
		q := p.Queue
		fmt.Fprintf(&out, "| %s | %d | %d | %d | %d | %d | %d | %d | %t | |\n", name, p.PID, q.Total, q.Due, q.Leased, q.ExpiredLeases, q.RetryPending, q.OldestOverdueMs, q.Truncated)
	}
	return out.String()
}

func TestLoadRigBacklogListener(t *testing.T) {
	t.Setenv("FLOW_LOADRIG_METRICS_ADDR", "127.0.0.1:0")
	old := loadRigReplica.Swap(nil)
	t.Cleanup(func() { loadRigReplica.Store(old) })
	addr, stop := startLoadRigMetrics()
	t.Cleanup(stop)
	if addr == "" {
		t.Fatal("no listener")
	}
	b := newLoadRigBacklog(loadRigWorkspace, []string{"http://" + addr})
	if p := b.checkpoint(t.Context()); p.Failure != "HTTP 503" {
		t.Fatal("startup returned a queue")
	}
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "backlog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	loadRigReplica.Store(&server{store: repo})
	point := b.checkpoint(t.Context())
	if point.Failure != "" || point.PID != os.Getpid() || point.Queue == nil {
		t.Fatalf("checkpoint failure %q", point.Failure)
	}
	// No body or caller-selected workspace on the diagnostic endpoint.
	statements := 0
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		statements++
		if !strings.Contains(q, "post_commit_jobs") {
			t.Error("unexpected statement")
		}
	})
	for _, test := range []struct {
		remote, path, workspace string
		status                  int
	}{
		{"127.0.0.1:80", loadRigBacklogPath, loadRigWorkspace, 200},
		{"127.0.0.1:80", loadRigBacklogPath, "other", 404},
		{"127.0.0.1:80", loadRigBacklogPath + "?workspace=other", loadRigWorkspace, 404},
		{"192.0.2.3:80", loadRigBacklogPath, loadRigWorkspace, 404},
	} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, test.path, nil)
		req.RemoteAddr = test.remote
		req.Host = addr
		req.Header.Set("X-Workspace-Key", test.workspace)
		w := httptest.NewRecorder()
		loadRigBacklog(w, req)
		if w.Code != test.status {
			t.Fatalf("got HTTP %d, want %d", w.Code, test.status)
		}
	}
	if statements != 1 {
		t.Fatalf("observed %d SQL statements, want one", statements)
	}
}

func TestLoadRigBacklogSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const first = "127.0.0.1:4501"
		const duration = 20 * time.Second
		const pid = 27
		b := newLoadRigBacklog(loadRigWorkspace, []string{"http://" + first, "http://127.0.0.1:4502"})
		var times []time.Time
		b.client.Transport = loadRigSnapshotTransport{first: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != loadRigBacklogPath || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Workspace-Key") != loadRigWorkspace {
				t.Error("wrong checkpoint request")
			}
			times = append(times, time.Now())
			q := &store.PostCommitBacklog{}
			if len(times) == 3 {
				q.Total = 1
			}
			_ = json.NewEncoder(w).Encode(loadRigBacklogSample{PID: pid, At: time.Now().UTC(), Queue: q})
		})}
		before := time.Now()
		b.report.Before = b.checkpoint(t.Context())
		time.Sleep(time.Second)
		start := time.Now()
		run, stop := context.WithCancel(t.Context())
		b.startMidpoint(run, start, duration)
		time.Sleep(duration)
		synctest.Wait() // Finish recording the midpoint before the next checkpoint.
		stop()
		time.Sleep(time.Second)
		after := time.Now()
		b.drained(t.Context())
		time.Sleep(7 * time.Second) // A slow final metrics sample must not shift recovery.
		report := b.finish(pid, pid)
		if len(times) != 4 || report.Status != "drained" || report.AfterRequests.Queue.Total != 1 {
			t.Fatalf("calls=%d status=%s", len(times), report.Status)
		}
		for i, want := range []time.Time{before, start.Add(duration / 2), after, after.Add(loadRigBacklogRecovery)} {
			if !times[i].Equal(want) {
				t.Fatalf("unexpected checkpoint %d", i)
			}
		}
		if report.status(pid, pid+1) != "unknown" {
			t.Fatal("replica restart accepted")
		}
		report.Midpoint.Queue.Truncated = true
		if report.status(pid, pid) != "unknown" {
			t.Fatal("truncation accepted")
		}
		report.Midpoint.Queue.Truncated = false
		for _, q := range []store.PostCommitBacklog{{Total: 1}, {Total: 1, Leased: 1}, {Total: 1, RetryPending: 1}} {
			report.Recovery.Queue = &q
			if report.status(pid, pid) != "pending" {
				t.Fatal("outstanding work reported drained")
			}
		}
		report.Before = loadRigBacklogPoint{Failure: "request failed"}
		report.Status = report.status(pid, pid)
		if report.Status != "unknown" || !strings.Contains(report.markdown(), "request failed") {
			t.Fatal("missing sample not reported")
		}
	})
}

func TestLoadRigBacklogFailures(t *testing.T) {
	const first = "127.0.0.1:4501"
	const base = "http://" + first
	for _, raw := range []string{"", "http://example.invalid:4501", "http://127.0.0.1:4501?token=1", "http://name@127.0.0.1:4501", "https://127.0.0.1:4501"} {
		if newLoadRigBacklog(loadRigWorkspace, []string{raw, base}).endpoint != "" {
			t.Fatal("invalid first address accepted")
		}
	}
	b := newLoadRigBacklog(loadRigWorkspace, []string{base})
	if b.client.Jar != nil || b.client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("probe can inherit credentials or a proxy")
	}
	wire, err := json.Marshal(loadRigBacklogSample{PID: 1, At: time.Now(), Queue: &store.PostCommitBacklog{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"total", "due", "leased", "expiredLeases", "retryPending", "oldestOverdueMs", "truncated"} {
		var envelope struct {
			PID   int            `json:"pid"`
			At    time.Time      `json:"at"`
			Queue map[string]any `json:"queue"`
		}
		if err := json.Unmarshal(wire, &envelope); err != nil {
			t.Fatal(err)
		}
		for _, remove := range []bool{false, true} {
			envelope.Queue[key] = nil
			if remove {
				delete(envelope.Queue, key)
			}
			encoded, err := json.Marshal(envelope)
			if err != nil || decodeLoadRigBacklog(encoded).Failure == "" {
				t.Fatalf("missing or null %s accepted", key)
			}
		}
	}
	for _, tc := range []struct {
		code int
		body string
	}{
		{200, ""}, {200, "null"}, {200, "{}"}, {200, string(wire) + " junk"}, {204, string(wire)}, {500, "private failure"}, {302, string(wire)},
	} {
		calls := 0
		b.client.Transport = loadRigSnapshotTransport{first: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Location", base+"/other")
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.body)
		})}
		p := b.checkpoint(t.Context())
		if calls != 1 || p.Failure == "" || strings.Contains(p.Failure, "private") || p.loadRigBacklogSample != nil {
			t.Errorf("invalid response accepted or retried for HTTP %d", tc.code)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		slow := newLoadRigBacklog(loadRigWorkspace, []string{base})
		slow.client.Transport = loadRigSnapshotTransport{first: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			_, _ = w.Write(wire)
		})}
		if slow.checkpoint(t.Context()).Failure == "" {
			t.Fatal("late response accepted")
		}
	})
}

// Revalidate persisted samples when combining runs. A missing count in an
// old or partial report must not turn into a drained queue on unmarshalling.
func loadRigBacklogForGate(raw json.RawMessage, pids ...int) *loadRigBacklogReport {
	var wire struct {
		StartupPIDs, RecoveryPIDs []int
		Before                    json.RawMessage
		Midpoint                  json.RawMessage
		AfterRequests             json.RawMessage
		Recovery                  json.RawMessage
		RecoveryWaitMs            int64
		Status                    string
	}
	r := &loadRigBacklogReport{Status: "unknown"}
	if json.Unmarshal(raw, &wire) != nil || wire.RecoveryWaitMs != loadRigBacklogRecovery.Milliseconds() {
		return r
	}
	if len(pids) == 0 || !slices.Equal(wire.StartupPIDs, pids) || !slices.Equal(wire.RecoveryPIDs, pids) {
		return r
	}
	r.StartupPIDs, r.RecoveryPIDs = wire.StartupPIDs, wire.RecoveryPIDs
	r.RecoveryWaitMs = wire.RecoveryWaitMs
	r.Before = decodeLoadRigBacklog(wire.Before)
	r.Midpoint = decodeLoadRigBacklog(wire.Midpoint)
	r.AfterRequests = decodeLoadRigBacklog(wire.AfterRequests)
	r.Recovery = decodeLoadRigBacklog(wire.Recovery)
	status := r.status(pids[0], pids[0])
	if status == wire.Status {
		r.Status = status
	}
	return r
}

func TestLoadRigBacklogGate(t *testing.T) {
	const pid = 51
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	point := func(offset time.Duration) loadRigBacklogPoint {
		return loadRigBacklogPoint{loadRigBacklogSample: &loadRigBacklogSample{PID: pid, At: start.Add(offset), Queue: &store.PostCommitBacklog{}}}
	}
	report := loadRigBacklogReport{StartupPIDs: []int{pid}, RecoveryPIDs: []int{pid}, Before: point(0), Midpoint: point(30 * time.Second), AfterRequests: point(time.Minute), Recovery: point(65 * time.Second), RecoveryWaitMs: 5000, Status: "drained"}
	encode := func() []byte {
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	valid := encode()
	if loadRigBacklogForGate(valid, pid).Status != "drained" {
		t.Fatal("valid report lost")
	}
	for _, sample := range []string{
		"", "null",
		strings.Replace(string(valid), `"pid":51`, `"pid":51,"failure":"unavailable"`, 1),
		strings.Replace(string(valid), `"total":0,`, "", 1),
		strings.Replace(string(valid), `"truncated":false`, `"truncated":true`, 1),
		strings.Replace(string(valid), `"pid":51`, `"pid":52`, 1),
		strings.Replace(string(valid), `"recoveryWaitMs":5000`, `"recoveryWaitMs":0`, 1),
	} {
		if got := loadRigBacklogForGate([]byte(sample), pid); got.Status != "unknown" {
			t.Fatalf("incomplete input passed as %q", got.Status)
		}
	}
	if loadRigBacklogForGate(valid, pid+1).Status != "unknown" {
		t.Fatal("mismatched replica accepted")
	}
	urls := []string{"http://127.0.0.1:4511", "http://127.0.0.1:4512"}
	metrics := []loadRigProcessMetrics{{PID: pid}, {PID: 52}}
	for _, test := range []struct {
		startup string
		final   int
		want    string
	}{
		{"52", 52, "drained"}, {"53", 52, "unknown"}, {"52", 53, "unknown"},
	} {
		driver := newLoadRigBacklog(loadRigWorkspace, urls)
		driver.report = report
		observe := func(id int) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/metrics" {
					t.Fatal("unexpected shared queue sample")
				}
				_ = json.NewEncoder(w).Encode(loadRigProcessMetrics{PID: id})
			}
		}
		driver.client.Transport = loadRigSnapshotTransport{"127.0.0.1:4511": observe(pid), "127.0.0.1:4512": observe(test.final)}
		driver.verifyReplicas(t.Context(), []string{"51", test.startup}, urls, metrics, metrics)
		wire, err := json.Marshal(driver.report)
		if err != nil || driver.report.Status != test.want || loadRigBacklogForGate(wire, pid, 52).Status != test.want {
			t.Fatalf("startup=%s recovery=%d status=%s err=%v", test.startup, test.final, driver.report.Status, err)
		}
	}
	report.Recovery.Queue.Total = 1
	if loadRigBacklogForGate(encode(), pid).Status != "unknown" {
		t.Fatal("inconsistent drained status accepted")
	}
	report.Status = "pending"
	if loadRigBacklogForGate(encode(), pid).Status != "pending" {
		t.Fatal("lost pending sample")
	}
	report.Recovery.At = report.AfterRequests.At.Add(time.Millisecond)
	if report.status(pid, pid) != "unknown" || loadRigBacklogForGate(encode(), pid).Status != "unknown" {
		t.Fatal("one millisecond of recovery accepted")
	}
	report.Recovery.At = report.AfterRequests.At
	unknown := loadRigBacklogForGate(encode(), pid)
	if unknown.Status != "unknown" {
		t.Fatal("duplicate sample accepted")
	}

}
