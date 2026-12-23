//go:build loadtest

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/store"
)

// The bounded-metadata load rig's metrics listener (scripts/loadrig). Only a
// -tags loadtest build has it, and only when FLOW_LOADRIG_METRICS_ADDR names
// a loopback address: a separate listener, never a route of the API. It
// serves /metrics (JSON) and /debug/pprof/ (goroutine, heap, CPU profiles).

type loadRigProcessMetrics struct {
	PID                         int               `json:"pid"`
	At                          time.Time         `json:"at"`
	HeapAllocBytes              uint64            `json:"heapAllocBytes"`
	HeapInuseBytes              uint64            `json:"heapInuseBytes"`
	HeapSysBytes                uint64            `json:"heapSysBytes"`
	SysBytes                    uint64            `json:"sysBytes"`
	NumGC                       uint32            `json:"numGC"`
	PauseTotalNanos             uint64            `json:"pauseTotalNanos"`
	Goroutines                  int               `json:"goroutines"`
	MaxRSSBytes                 int64             `json:"maxRSSBytes"`
	CPUUserSeconds              float64           `json:"cpuUserSeconds"`
	CPUSystemSeconds            float64           `json:"cpuSystemSeconds"`
	BoundedMetadata             bool              `json:"boundedMetadata"`
	Counters                    map[string]int64  `json:"counters"`
	GOMAXPROCS                  int               `json:"gomaxprocs"`
	MemoryLimitConfiguredString string            `json:"gomemlimit,omitempty"`
	Runtime                     map[string]uint64 `json:"runtimeMetrics"`
	LinuxMemory                 map[string]uint64 `json:"linuxMemory,omitempty"`
}

var (
	loadRigGates           atomic.Pointer[[2]*metadataReadGate]
	loadRigBoundedMetadata atomic.Bool
	loadRigListening       atomic.Bool
	// Workspace freshness refusals (503) by route.
	loadRigFreshnessRefusals sync.Map // route -> *atomic.Int64
)

// loadRigFreshnessRefusalPrefix starts the freshness refusal counters:
// "freshnessRefusal <route>".
const loadRigFreshnessRefusalPrefix = "freshnessRefusal "

func init() {
	recordLoadRigMetadataMode = loadRigBoundedMetadata.Store
	startLoadRigMetrics = serveLoadRigMetrics
	observeLoadRigGates = func(s *server) {
		loadRigGates.Store(&[2]*metadataReadGate{s.metadataGate, s.projectionGate})
		if loadRigListening.Load() {
			loadRigReplica.Store(s)
		}
	}
	diagnoseWorkspaceRefusal = loadRigWorkspaceRefusal
	diagnoseWorkspaceReload = func(start time.Time, versionWait time.Duration, trace store.WorkspaceReloadTrace, err error) {
		if loadRigListening.Load() {
			log.Printf("freshness reload=%d elapsed_ms=%d version_ms=%d build_wait_ms=%d delta_attempts=%d delta_races=%d delta_ms=%d full_attempts=%d full_ms=%d install_wait_ms=%d locked_reload_ms=%d project_recoveries=%d project_reasons=%d fallback=%s race_numbering=%d race_scan=%d race_install=%d race_revision=%d race_pending=%d race_head=%d race_boundary=%d ok=%t build_id=%d",
				start.UnixNano(), time.Since(start).Milliseconds(), versionWait.Milliseconds(), trace.BuildWait.Milliseconds(), trace.DeltaAttempts, trace.DeltaRaces, trace.DeltaBuild.Milliseconds(), trace.FullAttempts, trace.FullBuild.Milliseconds(), trace.InstallWait.Milliseconds(), trace.LockedReload.Milliseconds(), trace.ProjectRecoveries, trace.ProjectReasons, trace.Fallback,
				trace.RaceNumbering, trace.RaceScan, trace.RaceInstall, trace.RaceRevision, trace.RacePending, trace.RaceHead, trace.RaceBoundary, err == nil, trace.BuildID)
		}
	}
}

func serveLoadRigMetrics() (string, func()) {
	noop := func() {}
	addr := os.Getenv("FLOW_LOADRIG_METRICS_ADDR")
	if addr == "" {
		return "", noop
	}
	host, _, err := net.SplitHostPort(addr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		log.Printf("load rig: FLOW_LOADRIG_METRICS_ADDR must be a loopback host:port; metrics listener off")
		return "", noop
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("load rig: metrics listener: %v", err)
		return "", noop
	}
	if rate, _ := strconv.Atoi(os.Getenv("FLOW_LOADRIG_MUTEX_PROFILE_FRACTION")); rate > 0 {
		runtime.SetMutexProfileFraction(rate)
	}
	if rate, _ := strconv.Atoi(os.Getenv("FLOW_LOADRIG_BLOCK_PROFILE_RATE")); rate > 0 {
		runtime.SetBlockProfileRate(rate)
	}
	stopBuilds := store.EnableLoadRigBuilds()
	loadRigListening.Store(true)
	// One function handler, so the listener adds no API route binding.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == loadRigDeliveryPath:
			loadRigDelivery(w, r)
		case r.Method != http.MethodGet:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		case r.URL.Path == loadRigBacklogPath:
			loadRigBacklog(w, r)
		case r.URL.Path == "/build-slots":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(store.LoadRigBuildSnapshot())
		case r.URL.Path == "/stream-counts":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(streamCountSnapshot())
		case r.URL.Path == "/open-transactions":
			since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
			store.WriteOpenLog(w, since)
		case r.URL.Path == "/metrics":
			if r.URL.Query().Get("gc") == "1" {
				runtime.GC()
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(loadRigSnapshot())
		// Profiles of the replica under load (loopback, load-test builds only).
		case r.URL.Path == "/debug/pprof/profile":
			pprof.Profile(w, r)
		case r.URL.Path == "/debug/pprof/trace":
			pprof.Trace(w, r)
		case strings.HasPrefix(r.URL.Path, "/debug/pprof/"):
			pprof.Index(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	httpServer := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = httpServer.Serve(listener)
	}()
	return listener.Addr().String(), func() {
		stopBuilds()
		loadRigListening.Store(false)
		loadRigReplica.Store(nil)
		_ = httpServer.Close()
		<-done
	}
}

func loadRigWorkspaceRefusal(s *server, r *http.Request, workspace string, err error, waited time.Duration) {
	if !loadRigListening.Load() {
		return
	}
	pattern := "unmatched"
	if mux, ok := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux); ok {
		if _, matched := mux.Handler(r); matched != "" {
			pattern = matched
		}
	}
	counter, _ := loadRigFreshnessRefusals.LoadOrStore(pattern, new(atomic.Int64))
	counter.(*atomic.Int64).Add(1)
	s.workspaceVersions.mu.Lock()
	load := s.workspaceVersions.loading[workspace]
	applied := s.workspaceVersions.applied[workspace]
	s.workspaceVersions.mu.Unlock()
	var reload, elapsed int64
	if load != nil {
		reload, elapsed = load.started.UnixNano(), time.Since(load.started).Milliseconds()
	}
	ctx, cancel := context.WithTimeout(s.store.WorkerContext(), workspaceFreshnessProbeTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	sqlStart := time.Now()
	state, stateErr := s.store.WorkspacePeerState(ctx, workspace)
	sqlElapsed := time.Since(sqlStart)
	lookup := s.sharedWorkspaceVersion
	if s.coordinator == nil {
		lookup = nil
	}
	redis := loadRigProbeRedis(ctx, workspace, lookup)
	log.Printf("freshness refusal route=%q deadline=%t wait_ms=%d reload=%d reload_elapsed_ms=%d sql=%t journal_head=%d policy_head=%d revision=%d installed_revision=%d redis=%t redis_version=%d applied_version=%d sql_remaining_ms=%.3f sql_elapsed_ms=%.3f redis_remaining_ms=%.3f redis_skipped=%t redis_elapsed_ms=%.3f",
		pattern, errors.Is(err, context.DeadlineExceeded), waited.Milliseconds(), reload, elapsed, stateErr == nil, state.Head, state.InstalledPolicyHead, state.MetadataRevision, state.InstalledRevision, redis.ok, redis.version, applied,
		max(0, deadline.Sub(sqlStart)).Seconds()*1000, sqlElapsed.Seconds()*1000, redis.remaining.Seconds()*1000, redis.skipped, redis.elapsed.Seconds()*1000)
}

type loadRigRedisProbe struct {
	version            int64
	remaining, elapsed time.Duration
	skipped, ok        bool
}

// SQL can exhaust the shared deadline before Redis gets a turn. A non-skipped
// probe means we called the client. It cannot establish delivery on the wire.
func loadRigProbeRedis(ctx context.Context, workspace string, lookup func(context.Context, string) (int64, error)) loadRigRedisProbe {
	deadline, limited := ctx.Deadline()
	start := time.Now()
	probe := loadRigRedisProbe{remaining: max(0, deadline.Sub(start))}
	if lookup == nil || ctx.Err() != nil || (limited && probe.remaining == 0) {
		probe.skipped = true
		return probe
	}
	version, err := lookup(ctx, workspace)
	probe.elapsed = time.Since(start)
	probe.version, probe.ok = version, err == nil
	return probe
}

func loadRigSnapshot() loadRigProcessMetrics {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	var usage syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
	maxRSS := usage.Maxrss
	if runtime.GOOS != "darwin" {
		maxRSS *= 1024
	}
	counters := store.LoadRigColdCounters()
	if counters == nil {
		counters = map[string]int64{}
	}
	loadRigIssueDetailCounters(counters)
	counters["bootstrapEncodingHits"] = bootstrapEncodingHits.Load()
	counters["bootstrapEncodingStores"] = bootstrapEncodingStores.Load()
	if gates := loadRigGates.Load(); gates != nil {
		for i, name := range []string{"bootstrap", "resource"} {
			gate := gates[i]
			counters[name+".slots"] = int64(len(gate.slots))
			counters[name+".limit"] = int64(cap(gate.slots))
			counters[name+".queued"] = gate.queued.Load()
			counters[name+".active"] = gate.active.Load()
			counters[name+".served"] = gate.served.Load()
			counters[name+".rejected"] = gate.rejected.Load()
		}
	}
	// The shared Redis cache tier (docs/redis-cache.md).
	for name, value := range coordination.SharedCacheCounters() {
		counters[name] = value
	}
	// The Redis workspace lock by route.
	for name, value := range coordination.WorkspaceLockCounters() {
		counters[name] = value
	}
	loadRigFreshnessRefusals.Range(func(key, value any) bool {
		counters[loadRigFreshnessRefusalPrefix+key.(string)] = value.(*atomic.Int64).Load()
		return true
	})
	return loadRigProcessMetrics{
		PID: os.Getpid(), At: time.Now().UTC(),
		HeapAllocBytes: memory.HeapAlloc, HeapInuseBytes: memory.HeapInuse, HeapSysBytes: memory.HeapSys, SysBytes: memory.Sys,
		NumGC: memory.NumGC, PauseTotalNanos: memory.PauseTotalNs, Goroutines: runtime.NumGoroutine(), MaxRSSBytes: maxRSS,
		CPUUserSeconds:              float64(usage.Utime.Sec) + float64(usage.Utime.Usec)/1e6,
		CPUSystemSeconds:            float64(usage.Stime.Sec) + float64(usage.Stime.Usec)/1e6,
		BoundedMetadata:             loadRigBoundedMetadata.Load(),
		Counters:                    counters,
		GOMAXPROCS:                  runtime.GOMAXPROCS(0),
		MemoryLimitConfiguredString: os.Getenv("GOMEMLIMIT"),
		Runtime:                     loadRigRuntimeMetrics(),
		LinuxMemory:                 loadRigLinuxMemory(),
	}
}

func loadRigRuntimeMetrics() map[string]uint64 {
	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:bytes"}, {Name: "/gc/heap/live:bytes"}, {Name: "/gc/heap/goal:bytes"},
		{Name: "/gc/gomemlimit:bytes"}, {Name: "/gc/limiter/last-enabled:gc-cycle"},
		{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(samples)
	result := make(map[string]uint64, len(samples))
	for _, sample := range samples {
		result[sample.Name] = sample.Value.Uint64()
	}
	return result
}

func loadRigLinuxMemory() map[string]uint64 {
	if runtime.GOOS != "linux" {
		return nil
	}
	result := map[string]uint64{}
	for _, name := range []string{"memory.current", "memory.peak", "memory.max"} {
		raw, _ := os.ReadFile("/sys/fs/cgroup/" + name)
		if value, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil {
			result[name] = value
		}
	}
	for _, file := range []struct {
		path, prefix string
		fields       []string
		scale        uint64
	}{
		{"/proc/self/status", "", []string{"VmRSS:", "VmHWM:"}, 1024},
		{"/sys/fs/cgroup/memory.stat", "stat.", []string{"anon", "file", "kernel"}, 1},
		{"/sys/fs/cgroup/memory.events", "events.", []string{"oom", "oom_kill", "max"}, 1},
	} {
		raw, _ := os.ReadFile(file.path)
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && slices.Contains(file.fields, fields[0]) {
				if value, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					result[file.prefix+strings.TrimSuffix(fields[0], ":")] = value * file.scale
				}
			}
		}
	}
	return result
}
