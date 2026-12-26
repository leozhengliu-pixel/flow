package store

import (
	"context"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/telemetry"
)

// Slow workspace writes are logged with their stage timings so a regression
// (a write that scales with the workspace instead of the change) is visible
// in production logs. FLOW_SLOW_MUTATION_MS sets the threshold (default 500;
// 0 disables the log).
var slowMutationThreshold = sync.OnceValue(func() time.Duration {
	value := strings.TrimSpace(os.Getenv("FLOW_SLOW_MUTATION_MS"))
	if value == "" {
		return 500 * time.Millisecond
	}
	ms, err := strconv.Atoi(value)
	if err != nil || ms < 0 {
		return 500 * time.Millisecond
	}
	return time.Duration(ms) * time.Millisecond
})

type mutationTraceKey struct{}

type mutationStage struct {
	name     string
	duration time.Duration
}

type mutationTrace struct {
	sqliteWriters atomic.Int32
	mu            sync.Mutex
	// outer: a write started inside a request's trace (StartMutationTrace)
	// marks its stages in that trace, which reports them.
	outer          *mutationTrace
	attrs          []any
	path           string
	fallbackReason string
	ctx            context.Context
	start          time.Time
	last           time.Time
	locked         time.Time
	lockHeld       time.Duration
	stages         []mutationStage
	loadLast       time.Time
	loadStages     []mutationStage
}

func startMutationTrace(ctx context.Context) (context.Context, *mutationTrace) {
	if outer := mutationTraceFrom(ctx); outer != nil {
		return ctx, &mutationTrace{outer: outer}
	}
	return newMutationTrace(ctx, time.Now())
}

func newMutationTrace(ctx context.Context, began time.Time, attrs ...any) (context.Context, *mutationTrace) {
	trace := &mutationTrace{start: began, last: began, attrs: attrs}
	if telemetry.Enabled() {
		trace.ctx = ctx
	}
	return context.WithValue(ctx, mutationTraceKey{}, trace), trace
}

// StartMutationTrace traces a write request that arrived at began: the
// workspace writes it makes mark their stages in its trace, the handler marks
// its own around them (TraceMutationStage), and report logs the request as
// one slow workspace mutation (its stages from arrival to report) when it
// took longer than the threshold. attrs are logged with it.
func StartMutationTrace(ctx context.Context, began time.Time, attrs ...any) (context.Context, func(workspace, eventType string, err error)) {
	ctx, trace := newMutationTrace(ctx, began, attrs...)
	return ctx, trace.report
}

// TraceMutationStage ends the current stage of the request traced by ctx.
func TraceMutationStage(ctx context.Context, stage string) {
	traceMark(ctx, stage)
}

func mutationTraceFrom(ctx context.Context) *mutationTrace {
	trace, _ := ctx.Value(mutationTraceKey{}).(*mutationTrace)
	return trace
}

// traceMark ends the current stage of the mutation traced by ctx.
func traceMark(ctx context.Context, stage string) {
	if trace := mutationTraceFrom(ctx); trace != nil {
		trace.mark(stage)
	}
}

// traceLoadMark breaks down load in slow logs without counting its duration
// again in the request's mutation-load metric.
func traceLoadMark(ctx context.Context, stage string) {
	if trace := mutationTraceFrom(ctx); trace != nil {
		trace.mu.Lock()
		defer trace.mu.Unlock()
		now := time.Now()
		from := trace.loadLast
		if from.IsZero() {
			from = trace.last
		}
		trace.loadStages = append(trace.loadStages, mutationStage{stage, now.Sub(from)})
		trace.loadLast = now
	}
}

func traceStart(ctx context.Context, path string) {
	if trace := mutationTraceFrom(ctx); trace != nil {
		trace.mu.Lock()
		trace.path = path
		trace.mu.Unlock()
	}
}

func traceDocumentFallback(ctx context.Context, reason, disposition string) {
	label := strings.ReplaceAll(reason, " ", "-")
	if trace := mutationTraceFrom(ctx); trace != nil {
		trace.mark("fallback:" + label)
		trace.mu.Lock()
		trace.fallbackReason = label
		trace.mu.Unlock()
	}
	if recorder := telemetry.FromContext(ctx); recorder != nil {
		recorder.DocumentPointFallback(label, disposition)
	}
}

// traceLocked records that the workspace lock was acquired (the time since
// the previous mark is lock wait); traceUnlocked accumulates the hold time.
func traceLocked(ctx context.Context) {
	if trace := mutationTraceFrom(ctx); trace != nil {
		trace.mark("lock_wait")
		trace.mu.Lock()
		trace.locked = time.Now()
		trace.mu.Unlock()
	}
}

func traceUnlocked(ctx context.Context) {
	if trace := mutationTraceFrom(ctx); trace != nil {
		trace.mu.Lock()
		if !trace.locked.IsZero() {
			trace.lockHeld += time.Since(trace.locked)
			trace.locked = time.Time{}
		}
		trace.mu.Unlock()
	}
}

// holdsLock reports whether the traced mutation holds the write lock
// (between traceLocked and traceUnlocked).
func (t *mutationTrace) holdsLock() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.locked.IsZero()
}

func (t *mutationTrace) mark(stage string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	t.stages = append(t.stages, mutationStage{stage, now.Sub(t.last)})
	t.last = now
	t.loadLast = time.Time{}
}

func (t *mutationTrace) report(workspace, eventType string, err error) {
	if t.outer != nil {
		return
	}
	if t.ctx != nil {
		t.mu.Lock()
		at := t.start
		for _, stage := range t.stages {
			telemetry.MutationStage(t.ctx, stage.name, eventType, at, stage.duration)
			at = at.Add(stage.duration)
		}
		if eventType == "document.updated" {
			if recorder := telemetry.FromContext(t.ctx); recorder != nil {
				recorder.DocumentWorkspaceLockHeld(t.path, t.lockHeld)
			}
		}
		t.mu.Unlock()
	}
	threshold := slowMutationThreshold()
	if threshold <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	total := time.Since(t.start)
	if total < threshold && t.lockHeld < threshold {
		return
	}
	stages := make([]string, 0, len(t.stages)+1)
	for _, stage := range t.stages {
		stages = append(stages, stage.name+"="+strconv.FormatInt(stage.duration.Milliseconds(), 10)+"ms")
	}
	if rest := time.Since(t.last); rest >= time.Millisecond {
		stages = append(stages, "rest="+strconv.FormatInt(rest.Milliseconds(), 10)+"ms")
	}
	attrs := []any{"event", eventType, "workspace", workspace, "path", t.path, "total_ms", total.Milliseconds(), "lock_held_ms", t.lockHeld.Milliseconds(), "stages", strings.Join(stages, " ")}
	if len(t.loadStages) != 0 {
		load := make([]string, 0, len(t.loadStages))
		for _, stage := range t.loadStages {
			load = append(load, stage.name+"="+stage.duration.Round(time.Microsecond).String())
		}
		attrs = append(attrs, "load_detail", strings.Join(load, " "))
	}
	if t.fallbackReason != "" {
		attrs = append(attrs, "point_fallback_reason", t.fallbackReason)
	}
	attrs = append(attrs, t.attrs...)
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	slog.Warn("slow workspace mutation", attrs...)
}
