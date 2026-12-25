package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// metadataReadGate bounds how many requests build and encode a viewer's
// workspace metadata projection at the same time on this server.
//
// One projection of a large workspace is tens of MiB of Go objects plus its
// JSON encoding. Without a bound, every concurrent page load (and every
// client retrying a slow one) adds another projection, and a replica runs out
// of memory under a burst it could have served a few at a time. Waiting
// requests hold no metadata; they leave the queue as soon as their client
// disconnects, and give up with 503 + Retry-After after a bounded wait or when
// the queue is full, so a burst degrades into retries instead of an OOM kill.
type metadataReadGate struct {
	slots chan struct{}
	wait  time.Duration
	// Legacy resource reads and issue bootstrap share their workspace-copy budget.
	projectionBudget *legacyProjectionBudget
	// write bounds how long a response may take to reach the client, so a
	// stalled reader cannot hold a slot and its projection indefinitely.
	write          time.Duration
	maxQueue       int64
	queued, active atomic.Int64
	service        atomic.Int64 // smoothed slot hold time in nanoseconds
	// Totals for logs and tests.
	served, rejected, cancelled atomic.Int64
}

var observeLoadRigGates = func(bootstrap, resource *metadataReadGate) {}

const (
	defaultReadService    = time.Second
	bootstrapMaxQueueWait = 2 * time.Second
	maxReadGateRetryAfter = 5 * time.Second
)

func newMetadataReadGate(concurrency, maxQueue int, wait, write time.Duration) *metadataReadGate {
	return &metadataReadGate{slots: make(chan struct{}, max(1, concurrency)), wait: wait, write: write, maxQueue: int64(max(0, maxQueue))}
}

// metadataReadGateFromEnv reads FLOW_METADATA_READ_CONCURRENCY,
// FLOW_METADATA_READ_QUEUE_LIMIT (default 64), FLOW_METADATA_READ_QUEUE_TIMEOUT
// (default 20s) and FLOW_METADATA_READ_WRITE_TIMEOUT (default 2m).
func metadataReadGateFromEnv(bounded bool) *metadataReadGate {
	concurrency := 4
	if bounded {
		concurrency = store.BoundedMetadataReadConcurrency()
	}
	return newMetadataReadGate(envInt("FLOW_METADATA_READ_CONCURRENCY", concurrency), envInt("FLOW_METADATA_READ_QUEUE_LIMIT", 64), envDuration("FLOW_METADATA_READ_QUEUE_TIMEOUT", 20*time.Second), envDuration("FLOW_METADATA_READ_WRITE_TIMEOUT", 2*time.Minute))
}

const metadataReadBusyMessage = "The workspace is busy loading for other people; retry in a moment"

func (g *metadataReadGate) busy(w http.ResponseWriter, retryAfter time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter/time.Second))))
	writeError(w, http.StatusServiceUnavailable, metadataReadBusyMessage)
}

// gateAdmission is the outcome of waiting for a slot.
type gateAdmission int

const (
	gateAdmitted gateAdmission = iota
	// gateBusy: the queue was full or the wait ran out; answer 503 with retryAfter.
	gateBusy
	// gateCancelled: the client left while waiting.
	gateCancelled
)

func (g *metadataReadGate) serviceEstimate() time.Duration {
	if measured := g.service.Load(); measured > 0 {
		return time.Duration(measured)
	}
	return defaultReadService
}

func (g *metadataReadGate) readRefusal(firstByteBound bool, fallback time.Duration) time.Duration {
	g.rejected.Add(1)
	if !firstByteBound {
		return fallback
	}
	estimate := min(g.serviceEstimate(), maxReadGateRetryAfter)
	return ((estimate + time.Second - 1) / time.Second) * time.Second
}

func (g *metadataReadGate) readAdmissionDeadline(ctx context.Context, started time.Time) time.Time {
	deadline := started.Add(g.wait)
	if bound, ok := firstByteDeadline(ctx); ok {
		// Leave time for the admitted read as well as for writing the status.
		deadline = started.Add(min(g.wait, bootstrapMaxQueueWait))
		if latest := bound.Add(-firstByteGateMargin - g.serviceEstimate()); latest.Before(deadline) {
			deadline = latest
		}
	}
	return deadline
}

// admitUntil waits for a slot. Reads have a queue limit and a wait deadline.
// Writes keep their own admission deadline (zero when only cancellation can
// end the wait). On success the caller returns the slot when its work ends.
func (g *metadataReadGate) admitUntil(r *http.Request, name string, bounded bool, deadline time.Time) (gateAdmission, time.Duration) {
	ctx := r.Context()
	if ctx.Err() != nil {
		g.cancelled.Add(1)
		return gateCancelled, 0
	}
	bound, firstByteBound := firstByteDeadline(ctx)
	if bounded {
		if firstByteBound && time.Until(bound) <= firstByteGateMargin {
			return gateBusy, g.readRefusal(true, 0)
		}
		select {
		case g.slots <- struct{}{}:
			return gateAdmitted, 0
		default:
		}
	}
	started := time.Now()
	queued := g.queued.Add(1)
	defer g.queued.Add(-1)
	wait := time.Until(deadline)
	if bounded {
		if queued > g.maxQueue {
			return gateBusy, g.readRefusal(firstByteBound, 2*time.Second)
		}
		if wait <= 0 {
			return gateBusy, g.readRefusal(firstByteBound, 5*time.Second)
		}
		// Each wave of releases lets one waiter per slot start. Avoid
		// entering a queue whose measured delay already exceeds our wait.
		waves := (queued-1)/int64(cap(g.slots)) + 1
		if service := time.Duration(g.service.Load()); firstByteBound && service > 0 && waves > int64(wait/service) {
			return gateBusy, g.readRefusal(true, 0)
		}
	}

	var expired <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case g.slots <- struct{}{}:
		if bounded && firstByteBound && !time.Now().Before(deadline) {
			<-g.slots
			return gateBusy, g.readRefusal(true, 0)
		}
	case <-ctx.Done():
		g.cancelled.Add(1)
		return gateCancelled, 0
	case <-expired:
		log.Printf("%s gate: gave up after %s (%d slots busy, %d waiting)", name, wait, len(g.slots), g.queued.Load()-1)
		if bounded {
			return gateBusy, g.readRefusal(firstByteBound, 5*time.Second)
		}
		g.rejected.Add(1)
		store.WriteAdmissionFrom(ctx).Refuse(telemetry.Authorization, "projection_gate_busy")
		return gateBusy, store.WriteLockBusyRetryAfter
	}
	if waited := time.Since(started); waited > time.Second {
		log.Printf("%s gate: waited %s (%d waiting)", name, waited.Round(time.Millisecond), g.queued.Load()-1)
	}
	return gateAdmitted, 0
}

func (g *metadataReadGate) beginService(ctx context.Context) func() {
	started := time.Now()
	return func() {
		elapsed := time.Since(started)
		if _, guarded := firstByteDeadline(ctx); guarded && ctx.Err() == nil {
			for {
				previous := g.service.Load()
				next := max(1, int64(elapsed))
				if previous != 0 {
					next = previous + (next-previous)/4
				}
				if g.service.CompareAndSwap(previous, next) {
					break
				}
			}
		}
		telemetry.Record(ctx, telemetry.MetadataReadService, started, elapsed)
	}
}

func (g *metadataReadGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		started := time.Now()
		enterIssueBootstrapStage(ctx, telemetry.MetadataReadQueue)
		finishQueue := func() {
			waited := time.Since(started)
			if _, guarded := firstByteDeadline(ctx); !guarded {
				telemetry.Record(ctx, telemetry.MetadataReadQueue, started, waited)
			}
			w.Header().Add("Server-Timing", fmt.Sprintf("queue;dur=%.2f", float64(waited.Microseconds())/1000))
		}
		deadline := g.readAdmissionDeadline(ctx, started)
		switch admission, retryAfter := g.admitUntil(r, "metadata read", true, deadline); admission {
		case gateBusy:
			finishQueue()
			g.busy(w, retryAfter)
			return
		case gateCancelled:
			finishQueue()
			return
		}
		defer func() { <-g.slots }()
		free, retryAfter, ok := g.reserveProjection(r, deadline)
		finishQueue()
		if !ok {
			if retryAfter > 0 {
				g.busy(w, retryAfter)
			}
			return
		}
		if free != nil {
			defer free()
		}
		g.active.Add(1)
		defer g.active.Add(-1)
		g.served.Add(1)
		defer g.beginService(ctx)()
		if g.write > 0 {
			controller := http.NewResponseController(w)
			_ = controller.SetWriteDeadline(time.Now().Add(g.write))
			defer controller.SetWriteDeadline(time.Time{})
		}
		next.ServeHTTP(w, r)
	})
}
