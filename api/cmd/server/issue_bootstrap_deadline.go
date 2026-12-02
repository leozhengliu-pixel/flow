package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// The issue bootstrap sends its response status within a bound from the
// request's arrival, or answers 503 with Retry-After.
//
// Its steps before the first byte each had their own wait: the spool lease
// (5 s), the metadata read gate's queue and projection budget (20 s), the
// store's work admission (5 s per read, and a read is repeated up to three
// times when authorization changes under it), and the read itself. Together
// they outlasted the browser's 30 s deadline, so the browser cancelled a
// request that had not sent a single header, and the cached workspace it was
// confirming never became writable. The bound shortens the gate's waits to
// fit inside it, cancels the request's remaining work when it is reached,
// answers 503 + Retry-After, and logs and records (telemetry stage
// response.first_byte_deadline) the step the request was in.

// issueBootstrapFirstByteBudget is the bound, from the request's arrival.
// It stays well inside the web client's 30 s bootstrap deadline so the client
// can retry once within it.
var issueBootstrapFirstByteBudget = 12 * time.Second

// issueBootstrapDeadlineRetryAfter is the Retry-After of the deadline's 503.
const issueBootstrapDeadlineRetryAfter = 3 * time.Second

// firstByteGateMargin leaves the gate's own busy answer time to be written
// before the bound is reached.
const firstByteGateMargin = 500 * time.Millisecond

var errIssueBootstrapFirstByteDeadline = errors.New("issue bootstrap reached its first-byte deadline")

// requestStartedKey carries the request's arrival time (requestLog).
type requestStartedKey struct{}

type firstByteGuardKey struct{}

func requestArrival(r *http.Request) time.Time {
	if started, ok := r.Context().Value(requestStartedKey{}).(time.Time); ok && !started.IsZero() {
		return started
	}
	return time.Now()
}

// firstByteDeadline is the request's first-byte bound, when it has one.
func firstByteDeadline(ctx context.Context) (time.Time, bool) {
	guard, _ := ctx.Value(firstByteGuardKey{}).(*firstByteGuard)
	if guard == nil {
		return time.Time{}, false
	}
	return guard.deadline, true
}

// boundedGateWait is a gate's wait shortened to end before the request's
// first-byte bound.
func boundedGateWait(ctx context.Context, wait time.Duration) time.Duration {
	if deadline, ok := firstByteDeadline(ctx); ok {
		return max(0, min(wait, time.Until(deadline)-firstByteGateMargin))
	}
	return wait
}

// enterIssueBootstrapStage marks the step a bounded bootstrap is in. The
// step it leaves is recorded as telemetry.
func enterIssueBootstrapStage(ctx context.Context, stage telemetry.Stage) {
	guard, _ := ctx.Value(firstByteGuardKey{}).(*firstByteGuard)
	if guard == nil {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.committed || guard.expired {
		return
	}
	now := time.Now()
	telemetry.Record(guard.ctx, guard.pending, guard.since, now.Sub(guard.since))
	guard.pending, guard.since = stage, now
}

// firstByteGuard is the bootstrap's response writer until its status is
// written. Only the handler's goroutine writes the response: when the bound
// is reached first, the request's context is cancelled and whatever status
// the handler then writes becomes the deadline's 503.
type firstByteGuard struct {
	http.ResponseWriter
	ctx      context.Context
	arrived  time.Time
	deadline time.Time
	cancel   context.CancelCauseFunc
	timer    *time.Timer
	image    *telemetry.BootstrapImage

	mu        sync.Mutex
	pending   telemetry.Stage
	since     time.Time
	expired   bool
	committed bool // set only by the handler's goroutine, under mu
	dropped   bool // handler's goroutine only
}

// boundIssueBootstrapFirstByte bounds GET /api/issue-records/bootstrap. It
// wraps authentication too: the workspace authorization before the route
// admits metadata work and can wait for room in the work budget.
func boundIssueBootstrapFirstByte(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/issue-records/bootstrap" {
			next.ServeHTTP(w, r)
			return
		}
		arrived := requestArrival(r)
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		guard := &firstByteGuard{
			ResponseWriter: w, arrived: arrived, deadline: arrived.Add(issueBootstrapFirstByteBudget),
			cancel: cancel, pending: telemetry.Authentication, since: time.Now(),
		}
		ctx = context.WithValue(ctx, firstByteGuardKey{}, guard)
		// The resident image's use is recorded for telemetry and the 503's
		// Server-Timing. A wait for an in-flight image build ends halfway to
		// the bound, leaving the rest to the bounded projection.
		ctx, guard.image = telemetry.WithBootstrapImage(ctx)
		ctx = store.WithResidentImageWait(ctx, arrived.Add(issueBootstrapFirstByteBudget/2))
		guard.ctx = ctx
		guard.mu.Lock()
		guard.timer = time.AfterFunc(time.Until(guard.deadline), guard.expire)
		guard.mu.Unlock()
		defer guard.timer.Stop()
		next.ServeHTTP(guard, r.WithContext(ctx))
		guard.finish()
	})
}

func (g *firstByteGuard) expire() {
	g.mu.Lock()
	if g.committed || g.expired {
		g.mu.Unlock()
		return
	}
	g.expired = true
	pending, since := g.pending, g.since
	g.mu.Unlock()
	now := time.Now()
	telemetry.Record(g.ctx, pending, since, now.Sub(since))
	telemetry.RecordDeadline(g.ctx, g.arrived, now.Sub(g.arrived), pending)
	image := g.image.Sample()
	requestLoggerFrom(g.ctx).Warn("issue bootstrap reached its first-byte deadline; answering 503",
		"stage", pending.String(), "stage_ms", now.Sub(since).Milliseconds(),
		"elapsed_ms", now.Sub(g.arrived).Milliseconds(), "budget_ms", issueBootstrapFirstByteBudget.Milliseconds(),
		"image_lookup", image.Lookup, "image_build", image.Build, "image_refusal", image.Refusal,
		"image_bytes", image.ImageBytes, "image_budget_bytes", image.BudgetBytes,
		"image_wait_ms", image.Wait.Milliseconds(), "image_decode_ms", image.Decode.Milliseconds(),
		"served", image.Served, "projection_ms", image.Projection.Milliseconds(), "image_collections", image.Collections)
	g.cancel(errIssueBootstrapFirstByteDeadline)
}

// commit lets the handler's status through unless the bound was reached.
func (g *firstByteGuard) commit() bool {
	if g.committed {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.expired {
		return false
	}
	g.committed = true
	g.timer.Stop()
	now := time.Now()
	telemetry.Record(g.ctx, g.pending, g.since, now.Sub(g.since))
	telemetry.Record(g.ctx, telemetry.FirstByte, g.arrived, now.Sub(g.arrived))
	return true
}

func (g *firstByteGuard) answerBusy() {
	g.dropped = true
	g.mu.Lock()
	pending := g.pending
	g.mu.Unlock()
	header := g.Header()
	header.Del("Content-Length")
	header.Del("Content-Encoding")
	header.Del("Content-Type")
	header.Add("Server-Timing", fmt.Sprintf("first-byte-deadline;desc=%q;dur=%.2f", pending.String(), float64(time.Since(g.arrived).Microseconds())/1000))
	if timing := g.image.Sample().ServerTiming(); timing != "" {
		header.Add("Server-Timing", timing)
	}
	header.Set("Retry-After", strconv.Itoa(int(issueBootstrapDeadlineRetryAfter/time.Second)))
	writeError(g.ResponseWriter, http.StatusServiceUnavailable, "The workspace is taking too long to load; retry in a moment")
}

// finish answers a request whose bound was reached while its handler wrote
// nothing (a wait that ended with the cancelled context).
func (g *firstByteGuard) finish() {
	g.mu.Lock()
	expired := g.expired
	g.mu.Unlock()
	if expired && !g.committed && !g.dropped {
		g.answerBusy()
	}
}

func (g *firstByteGuard) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func (g *firstByteGuard) WriteHeader(status int) {
	if status >= 100 && status < 200 {
		g.ResponseWriter.WriteHeader(status)
		return
	}
	if g.dropped {
		return
	}
	if g.commit() {
		g.ResponseWriter.WriteHeader(status)
		return
	}
	g.answerBusy()
}

func (g *firstByteGuard) Write(p []byte) (int, error) {
	if !g.committed && !g.dropped {
		g.WriteHeader(http.StatusOK)
	}
	if g.dropped {
		return len(p), nil
	}
	return g.ResponseWriter.Write(p)
}

func (g *firstByteGuard) Flush() {
	if !g.committed && !g.dropped {
		g.WriteHeader(http.StatusOK)
	}
	if !g.dropped {
		_ = http.NewResponseController(g.ResponseWriter).Flush()
	}
}
