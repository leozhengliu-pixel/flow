//go:build loadtest

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A project event may contain a projection newer than the mutation.
// Use the echoed X-Client-ID of this PATCH, never its summary or the last
// send to the same project. Keep the same stream index across reconnects.
// Both sends and arrivals use the measured window. HTTP may finish in drain.
func (d *loadRigDriver) inProjectWindow(at time.Time) bool {
	start, end := d.startAt.Load(), d.endAt.Load()
	return start != 0 && at.UnixNano() >= start && (end == 0 || at.UnixNano() < end)
}

type loadRigProjectLag struct {
	prefix         string
	next           atomic.Uint64
	limit          int
	mu             sync.Mutex
	writes         map[string]*loadRigProjectSend
	additional     int
	unmatched      int
	duplicates     int
	overflowFrames int
	overflowWrites int
}

type loadRigProjectSend struct {
	project     string
	sent        time.Time
	ok          bool
	drained     bool
	first       time.Duration
	firstStream int
	others      map[int]time.Duration
}

func (p *loadRigProjectLag) nextID() string {
	return p.prefix + strconv.FormatUint(p.next.Add(1), 36)
}

func (p *loadRigProjectLag) begin(id, project string, sent time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.writes) >= p.limit {
		p.overflowWrites++
		return
	}
	if p.writes == nil {
		p.writes = make(map[string]*loadRigProjectSend)
	}
	p.writes[id] = &loadRigProjectSend{project: project, sent: sent, firstStream: -1}
}

func (p *loadRigProjectLag) finish(id string, ok bool, elapsed time.Duration, end int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w := p.writes[id]; w != nil {
		w.ok = ok
		// Use HTTP completion, before stats processing or waiting for this lock.
		w.drained = end != 0 && w.sent.Add(elapsed).UnixNano() >= end
	}
}

// A frame can precede the HTTP response. Resolve success only after drain.
// Bound sends and extra stream samples independently. Fan-out must not
// consume the space needed for first arrivals of later writes.
func (p *loadRigProjectLag) observe(event domain.RealtimeEvent, stream int, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.writes[event.ClientID]
	if w == nil || event.AggregateID != w.project || at.Before(w.sent) {
		p.unmatched++
		return
	}
	lag := at.Sub(w.sent)
	if w.firstStream < 0 {
		w.first, w.firstStream = lag, stream
		return
	}
	if _, seen := w.others[stream]; seen || stream == w.firstStream {
		p.duplicates++
		return
	}
	// Two stream goroutines can acquire mu in reverse timestamp order.
	if lag < w.first {
		w.first, lag = lag, w.first
		w.firstStream, stream = stream, w.firstStream
	}
	if p.additional >= p.limit {
		p.overflowFrames++
		return
	}
	if w.others == nil {
		w.others = make(map[int]time.Duration)
	}
	w.others[stream] = lag
	p.additional++
}

// One first sample per successful send with a match. Other samples are
// first arrivals on additional streams. Unobserved includes no-op edits,
// visibility filtering and writes that completed after the SSE window.
func (p *loadRigProjectLag) report() map[string]any {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var first, others []float64
	var failed, failedFrames, unobserved int
	var drainSuccesses, drainMatches int
	for _, w := range p.writes {
		if !w.ok {
			failed++
			if w.firstStream >= 0 {
				failedFrames += 1 + len(w.others)
			}
			continue
		}
		// A successful PATCH that finished during drain can still have a
		// first frame inside the original SSE window.
		if w.drained {
			drainSuccesses++
			if w.firstStream >= 0 {
				drainMatches++
			}
		}
		if w.firstStream < 0 {
			unobserved++
			continue
		}
		first = append(first, float64(w.first)/float64(time.Millisecond))
		for _, lag := range w.others {
			others = append(others, float64(lag)/float64(time.Millisecond))
		}
	}
	stats := func(ms []float64) map[string]any {
		out := map[string]any{"samples": len(ms)}
		if len(ms) > 0 {
			sort.Float64s(ms)
			out["p50Ms"], out["p95Ms"], out["p99Ms"] = loadRigPercentile(ms, 50), loadRigPercentile(ms, 95), loadRigPercentile(ms, 99)
		}
		return out
	}
	return map[string]any{
		"trackedWrites": len(p.writes), "failedWrites": failed, "unobservedSuccesses": unobserved,
		"windowSuccesses": len(p.writes) - failed - drainSuccesses, "windowMatches": len(first) - drainMatches,
		"drainSuccesses": drainSuccesses, "drainMatches": drainMatches,
		"firstStream": stats(first), "additionalStreams": stats(others),
		"unmatchedFrames": p.unmatched, "duplicateFrames": p.duplicates, "failedWriteFrames": failedFrames,
		"overflowWrites": p.overflowWrites, "overflowFrames": p.overflowFrames,
	}
}

// Exercise the actual operation, HTTP path and stream scanner with a frame
// before the PATCH response. An unrelated payload must not affect matching.
func TestLoadRigProjectLagDrive(t *testing.T) {
	d := &loadRigDriver{stats: map[string]*loadRigOpStats{}, projectLag: &loadRigProjectLag{prefix: "probe-", limit: 10}}
	d.startAt.Store(time.Now().UnixNano())
	d.recording.Store(true)
	const base = "http://replica"
	var id string
	var cancel context.CancelFunc
	client := &http.Client{}
	client.Transport = loadRigSnapshotTransport{"replica": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/projects/p":
			key := r.Header.Get("X-Client-ID")
			if r.Method != http.MethodPatch || key == "" || key == id {
				t.Fatal("expected a different client ID on each project PATCH")
			}
			id = key
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			cancel = stop
			d.stream(ctx, client, base, 0)
			if len(d.projectLag.writes) == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/api/realtime/events":
			cancel() // return a single finite response
			fmt.Fprintf(w, "data: {\"type\":\"project.updated\",\"aggregateId\":\"p\",\"clientId\":%q}\n\n", id)
		default:
			t.Fatal("unexpected request")
		}
	})}
	vu := &loadRigVU{base: base, client: client, projects: []loadRigRef{{ID: "p"}}, random: rand.New(rand.NewPCG(1, 2))}
	for _, op := range loadRigOps() {
		if op.name == "project.update" {
			op.run(t.Context(), d, vu)
			op.run(t.Context(), d, vu)
		}
	}
	report := d.report("test", time.Second, 1, 1, nil, nil, nil, nil)
	rt := report["realtime"].(map[string]any)
	p := rt["projectUpdate"].(map[string]any)
	if rt["events"] != int64(2) || rt["lagSamples"] != 0 || p["trackedWrites"] != 2 || p["failedWrites"] != 1 || p["failedWriteFrames"] != 1 || p["firstStream"].(map[string]any)["samples"] != 1 {
		t.Fatalf("realtime report: %v", rt)
	}
	if p["windowSuccesses"] != 1 || p["windowMatches"] != 1 || p["drainSuccesses"] != 0 || p["drainMatches"] != 0 {
		t.Fatalf("incorrect open-window counts: %v", p)
	}
	if gate := report["gate"].(loadRigGateReport); gate.FailedRequests != 1 || gate.Writes["project.update"].OK != 1 {
		t.Fatal("changed HTTP gate outcomes")
	}
	if raw, err := json.Marshal(rt); err != nil || strings.Contains(string(raw), "probe-") {
		t.Fatal("report must contain only aggregate statistics")
	}
}

func TestLoadRigProjectLagStreamCounts(t *testing.T) {
	d := &loadRigDriver{projectLag: &loadRigProjectLag{limit: 2}}
	start := time.Now().Add(-time.Millisecond)
	d.startAt.Store(start.UnixNano())
	d.recording.Store(true)
	d.projectLag.begin("write", "p", start)
	d.projectLag.finish("write", true, time.Millisecond, 0)
	d.projectLag.begin("unseen", "p", start)
	d.projectLag.finish("unseen", true, time.Millisecond, 0)
	// Replay the same two frames across streams and on a new connection
	// with the original stream index. Only project matches deduplicate.
	for _, stream := range []int{0, 1, 0} {
		ctx, stop := context.WithCancel(t.Context())
		client := &http.Client{Transport: loadRigSnapshotTransport{"replica": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			stop()
			fmt.Fprint(w, "data: {\"id\":\"marker\",\"type\":\"workspace.resync_required\",\"clientId\":\"unseen\"}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"event\",\"type\":\"project.updated\",\"aggregateId\":\"p\",\"clientId\":\"write\"}\n\n")
		})}}
		d.stream(ctx, client, "http://replica", stream)
		stop()
	}
	rt := d.report("test", time.Second, 1, 2, nil, nil, nil, nil)["realtime"].(map[string]any)
	kinds := rt["eventTypes"].(map[string]int64)
	if rt["connects"] != int64(3) || rt["dropsOrFailures"] != int64(0) || kinds["workspace.resync_required"] != 3 || kinds["project.updated"] != 3 {
		t.Fatalf("incorrect connection or raw frame counts: %v", rt)
	}
	p := rt["projectUpdate"].(map[string]any)
	if p["windowSuccesses"] != 2 || p["windowMatches"] != 1 || p["unobservedSuccesses"] != 1 || p["unmatchedFrames"] != 0 ||
		p["firstStream"].(map[string]any)["samples"] != 1 || p["additionalStreams"].(map[string]any)["samples"] != 1 || p["duplicateFrames"] != 1 {
		t.Fatalf("incorrect per-write or per-stream counts: %v", p)
	}
}

func TestLoadRigProjectLagInterleaving(t *testing.T) {
	start := time.Unix(100, 0)
	d := loadRigDriver{}
	d.startAt.Store(start.UnixNano())
	d.endAt.Store(start.Add(time.Second).UnixNano())
	if d.inProjectWindow(start.Add(-1)) || !d.inProjectWindow(start) || !d.inProjectWindow(start.Add(time.Second-1)) || d.inProjectWindow(start.Add(time.Second)) {
		t.Fatal("measurement interval must be half open")
	}
	p := &loadRigProjectLag{limit: 5}
	for i, key := range []string{"a", "b", "c", "d", "e", "overflow"} {
		p.begin(key, "p", start.Add(time.Duration(i)*time.Millisecond))
	}
	frame := func(id, project string, stream, ms int) {
		p.observe(domain.RealtimeEvent{Type: "project.updated", ClientID: id, AggregateID: project}, stream, start.Add(time.Duration(ms)*time.Millisecond))
	}
	frame("b", "p", 1, 10)
	frame("a", "p", 0, 20)
	frame("a", "p", 1, 16)
	frame("a", "p", 1, 30)
	frame("b", "wrong", 0, 12)
	frame("warmup", "p", 0, 20)
	frame("b", "p", 0, 0)
	frame("d", "p", 1, 30)
	// c completes one nanosecond before the cutoff, a exactly at it.
	// Both matched writes finish in drain, and the failed one is excluded.
	end := d.endAt.Load()
	p.finish("d", false, time.Second, end)
	p.finish("b", true, time.Second, end)
	p.finish("c", true, time.Second-2*time.Millisecond-time.Nanosecond, end)
	p.finish("a", true, time.Second, end)
	p.finish("e", true, time.Second, end)
	p.finish("overflow", true, time.Second, end)
	r := p.report()
	if r["windowSuccesses"] != 1 || r["windowMatches"] != 0 || r["drainSuccesses"] != 3 || r["drainMatches"] != 2 {
		t.Fatalf("incorrect HTTP completion split: %v", r)
	}
	first := r["firstStream"].(map[string]any)
	others := r["additionalStreams"].(map[string]any)
	if first["samples"] != 2 || first["p50Ms"] != float64(9) || first["p95Ms"] != float64(16) || others["samples"] != 1 || others["p95Ms"] != float64(20) ||
		r["duplicateFrames"] != 1 || r["unmatchedFrames"] != 3 || r["failedWriteFrames"] != 1 || r["unobservedSuccesses"] != 2 || r["overflowWrites"] != 1 {
		t.Fatalf("incorrect attribution: %v", r)
	}
}

func TestLoadRigProjectLagCapacity(t *testing.T) {
	p := &loadRigProjectLag{limit: 2}
	start := time.Unix(100, 0)
	for _, key := range []string{"a", "b"} {
		p.begin(key, "p", start)
		p.finish(key, true, time.Millisecond, 0)
	}
	if _, ok := p.report()["firstStream"].(map[string]any)["p95Ms"]; ok {
		t.Fatal("missing samples reported as a latency")
	}
	for stream, key := range []string{"a", "a", "a", "a", "b"} {
		p.observe(domain.RealtimeEvent{Type: "project.updated", ClientID: key, AggregateID: "p"}, stream, start.Add(time.Second))
	}
	r := p.report()
	if r["overflowFrames"] != 1 || r["firstStream"].(map[string]any)["samples"] != 2 || r["additionalStreams"].(map[string]any)["samples"] != 2 {
		t.Fatalf("fan-out consumed first arrivals: %v", r)
	}
}
