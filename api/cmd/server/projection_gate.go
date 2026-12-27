package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
	"golang.org/x/sync/semaphore"
)

// The projection gate bounds the resource requests that build the viewer's
// whole workspace projection (PagedWorkspaceMetadata: a deep copy of the
// workspace metadata, tens of MiB in a large workspace): a resource route's
// authorization (resourceAllowed), the public API's records (publicMetadata)
// and handlers that read the projection themselves (workspaceData). Without a
// bound, a burst of project or document reads on a busy server piles up one
// projection per waiting request until the replica runs out of memory.
//
// Legacy issue bootstrap and resource reads keep separate concurrency gates
// and share the byte budget below. A resource slot is taken lazily, right
// before the first projection, and held until the request ends.
// A request that builds none never waits. Reads (GET, HEAD) are refused with
// 503 + Retry-After when the queue is full or after the wait, and the web
// client retries them; writes wait for a slot (or until their client leaves),
// since a write is not retried.

// projectionGateFromEnv reads FLOW_RESOURCE_READ_CONCURRENCY (default 6),
// FLOW_RESOURCE_READ_QUEUE_LIMIT (default 128) and
// FLOW_RESOURCE_READ_QUEUE_TIMEOUT (default 15s).
func projectionGateFromEnv() *metadataReadGate {
	return newMetadataReadGate(envInt("FLOW_RESOURCE_READ_CONCURRENCY", 6), envInt("FLOW_RESOURCE_READ_QUEUE_LIMIT", 128), envDuration("FLOW_RESOURCE_READ_QUEUE_TIMEOUT", 15*time.Second), 0)
}

type legacyProjectionBudget struct {
	estimate func(*http.Request) int64
	bytes    int64
	used     *semaphore.Weighted
}

func newLegacyProjectionBudget(estimate func(*http.Request) int64, bytes int64) *legacyProjectionBudget {
	return &legacyProjectionBudget{estimate: estimate, bytes: bytes, used: semaphore.NewWeighted(bytes)}
}

func legacyProjectionBudgetBytes() int64 {
	// Follow the configured metadata memory ceiling so large hosts keep their
	// concurrency. A snapshot larger than the budget can only run alone.
	return max(1, store.LegacyProjectionBudgetBytes())
}

type projectionHoldKey struct{}

// projectionHold is one request's claim on the projection gate.
type projectionHold struct {
	gate          *metadataReadGate
	mu            sync.Mutex
	held          bool
	finishService func()
	free          func()
	// retryAfter is set when the projection gate refuses a request.
	retryAfter       time.Duration
	authorizationErr error
}

// holdProjections scopes the gate to each request: whatever slot the request
// takes is released when it ends.
func (g *metadataReadGate) holdProjections(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hold := &projectionHold{gate: g}
		// Released even when the handler panics (an aborted streamed
		// response does): a slot that is never returned would leave the
		// gate full and every later read answered 503.
		defer hold.release()
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), projectionHoldKey{}, hold)))
	})
}

// acquireProjection returns false on queue refusal or cancellation.
func acquireProjection(r *http.Request) bool { return acquireProjectionSlot(r, false) }

// Callers that cannot answer 503 wait within any SQLite admission limit.
func acquireProjectionWaiting(r *http.Request) bool { return acquireProjectionSlot(r, true) }

// releaseProjection returns a slot before the request ends. COLD writes
// release the authorization projection before entering their mutation because
// their handlers either rebuild the state around the write or run on a COLD
// facade. A later handler projection can acquire the slot again.
func releaseProjection(r *http.Request) {
	hold, ok := r.Context().Value(projectionHoldKey{}).(*projectionHold)
	if !ok || hold == nil || hold.gate == nil {
		return
	}
	hold.release()
}

func (hold *projectionHold) release() {
	hold.mu.Lock()
	defer hold.mu.Unlock()
	if !hold.held {
		return
	}
	hold.held = false
	if hold.finishService != nil {
		hold.finishService()
		hold.finishService = nil
	}
	if hold.free != nil {
		hold.free()
		hold.free = nil
	}
	hold.gate.active.Add(-1)
	<-hold.gate.slots
}

func acquireProjectionSlot(r *http.Request, waiting bool) bool {
	if store.InColdFacade(r.Context()) ||
		(store.InColdScope(r.Context()) && r.Method != http.MethodGet && r.Method != http.MethodHead) ||
		registeredColdRoute(r) {
		// A COLD write's facade or legacy-view lane already bounds its
		// authorization projection, so it must not wait for a second gate
		// before the COLD operation can be admitted. Registered COLD reads
		// make the same guarantee through their retained facade.
		return true
	}
	hold, ok := r.Context().Value(projectionHoldKey{}).(*projectionHold)
	if !ok || hold.gate == nil {
		return true
	}
	hold.mu.Lock()
	defer hold.mu.Unlock()
	if hold.held {
		return true
	}
	ctx := r.Context()
	started := time.Now()
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	bounded := read && !waiting
	write := store.WriteAdmissionFrom(ctx)
	var deadline, projectionDeadline time.Time
	if bounded {
		deadline = hold.gate.readAdmissionDeadline(ctx, started)
		projectionDeadline = deadline
	} else if !waiting || write.QueueWaitOnly() {
		deadline = write.Deadline()
	}
	if hold.retryAfter > 0 && !deadline.IsZero() {
		return false
	}
	if read {
		defer func() { telemetry.Record(ctx, telemetry.MetadataReadQueue, started, time.Since(started)) }()
	}
	admission, retryAfter := hold.gate.admitUntil(r, "resource read", bounded, deadline)
	if !bounded && write.QueueWaitOnly() {
		write.NoteQueueWait(started)
	}
	switch admission {
	case gateAdmitted:
		free, retryAfter, ok := hold.gate.reserveProjection(r, projectionDeadline)
		if !ok {
			<-hold.gate.slots
			hold.retryAfter = retryAfter
			return false
		}
		hold.free = free
		hold.held = true
		hold.gate.active.Add(1)
		hold.gate.served.Add(1)
		if read {
			hold.finishService = hold.gate.beginService(ctx)
		}
		return true
	case gateBusy:
		hold.retryAfter = retryAfter
	}
	return false
}

func (g *metadataReadGate) reserveProjection(r *http.Request, deadline time.Time) (func(), time.Duration, bool) {
	ctx := r.Context()
	if ctx.Err() != nil {
		g.cancelled.Add(1)
		return nil, 0, false
	}
	budget := g.projectionBudget
	if budget == nil {
		return nil, 0, true
	}
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	bytes := min(budget.bytes, max(1, budget.estimate(r)))
	if ctx.Err() == nil {
		acquired := budget.used.TryAcquire(bytes)
		if !acquired && (deadline.IsZero() || g.maxQueue > 0) {
			if write := store.WriteAdmissionFrom(ctx); deadline.IsZero() && write.QueueWaitOnly() {
				defer write.NoteQueueWait(time.Now())
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, write.Deadline())
				defer cancel()
			}
			acquired = budget.used.Acquire(ctx, bytes) == nil
		}
		if acquired {
			return func() { budget.used.Release(bytes) }, 0, true
		}
	}
	if r.Context().Err() != nil {
		g.cancelled.Add(1)
		return nil, 0, false
	}
	_, firstByteBound := firstByteDeadline(r.Context())
	return nil, g.readRefusal(firstByteBound, 5*time.Second), false
}

func registeredColdRoute(r *http.Request) bool {
	if !store.InColdScope(r.Context()) {
		return false
	}
	_, selected := scaleColdAuthorizationRoute(r)
	return selected
}

// Preserve the error for the middleware that consumes a boolean predicate.
func noteAuthorizationError(r *http.Request, err error) {
	if err == nil || authorizationDenied(err) {
		return
	}
	hold, _ := r.Context().Value(projectionHoldKey{}).(*projectionHold)
	if hold == nil {
		// Scoped authorization can run without a projection gate.
		*r = *r.WithContext(context.WithValue(r.Context(), projectionHoldKey{}, &projectionHold{authorizationErr: err}))
		return
	}
	hold.mu.Lock()
	if hold.authorizationErr == nil {
		hold.authorizationErr = err
	}
	hold.mu.Unlock()
}

// A scoped lookup for the requested row treats an absent row as a denial.
// Other SQL reads must preserve an unexpected missing row as a failure.
func noteAuthorizationRecordError(r *http.Request, err error) {
	if errors.Is(err, sql.ErrNoRows) && authorizationRetryAfter(err) == 0 {
		return
	}
	noteAuthorizationError(r, err)
}

// No mutation has been attempted at this point. Even a request whose own
// work exceeds the budget is safe to retry after a preflight refusal.
func authorizationRetryAfter(err error) time.Duration {
	if retryAfter := storeReadRetryAfter(err); retryAfter > 0 {
		return retryAfter
	}
	switch {
	case errors.Is(err, store.ErrMetadataWorkBudget), errors.Is(err, store.ErrMetadataPageBudget),
		errors.Is(err, store.ErrRecordSpoolBudget), errors.Is(err, store.ErrEventSourceBudget), errors.Is(err, store.ErrResourceAccessChanged),
		errors.Is(err, store.ErrIssueAuthorizationPolicyChanged), errors.Is(err, store.ErrEventAccessStale):
		return busyDeadlineRetryAfter
	}
	return 0
}

func authorizationDenied(err error) bool {
	return authorizationRetryAfter(err) == 0 && (errors.Is(err, store.ErrAuthForbidden) ||
		errors.Is(err, store.ErrAuthInvalid) || errors.Is(err, store.ErrAuthExpired))
}

func logResourceReadFailure(r *http.Request, phase, cause string, attrs ...any) {
	slog.WarnContext(r.Context(), "resource read failed", append([]any{"phase", phase, "cause", cause,
		"request_id", serverRequestIDFrom(r.Context())}, attrs...)...)
}

// workBudgetLogAttrs attributes a work budget refusal in a refusal log: the
// budget that refused it (budget_scope, as the sync manifest logs it) and
// whether other work held the room (contended) or the work did not fit the
// room a read may use (over_limit). It is empty for other errors.
func workBudgetLogAttrs(err error) []any {
	if !errors.Is(err, store.ErrMetadataWorkBudget) {
		return nil
	}
	scope, refusal := "process_admission", "over_limit"
	if errors.Is(err, store.ErrScaleSnapshotLimit) {
		scope = "snapshot_ceiling"
	}
	if store.MetadataWorkContended(err) {
		refusal = "contended"
	}
	return []any{"budget_scope", scope, "budget_refusal", refusal}
}

// projectionGateLogAttrs attributes a refusal by the metadata read gate (its
// slots or its projection bytes), which admits a read before any work budget.
var projectionGateLogAttrs = []any{"budget_scope", "projection_gate"}

func authorizationErrorCode(err error) string {
	switch {
	case errors.Is(err, store.ErrMetadataPageBudget):
		return "page_budget"
	case store.MetadataWorkContended(err):
		return "work_contended"
	case errors.Is(err, store.ErrRecordSpoolBudget) && !errors.Is(err, store.ErrRecordSpoolContended):
		return "scratch_budget"
	case errors.Is(err, store.ErrResourceAccessChanged), errors.Is(err, store.ErrIssueAuthorizationPolicyChanged):
		return "access_changed"
	case errors.Is(err, store.ErrRecordJournalCoverage):
		return "journal_coverage"
	case errors.Is(err, store.ErrRecordJournalUnavailable):
		return "journal_unavailable"
	default:
		return requestErrorCode(err)
	}
}

// writeAuthorizationReadFailure leaves the caller's scope-denial response
// in place when the read established that decision.
func writeAuthorizationReadFailure(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, store.ErrIssueDeleteAncestors) {
		writeError(w, http.StatusRequestEntityTooLarge, store.ErrIssueDeleteAncestors.Error())
		return true
	}
	if store.MayHaveCommitted(err) {
		writeUnconfirmed(w, err)
		return true
	}
	if err == nil || authorizationDenied(err) {
		return false
	}
	if deferAuthorizationRetry(r, err) {
		return true
	}
	retryAfter := authorizationRetryAfter(err)
	if retryAfter > 0 && isPublicDirectoryRequest(r) {
		logDirectoryRefusal(r, telemetry.Authorization.String(), directoryRefusalCause(err), workBudgetLogAttrs(err)...)
	} else {
		logResourceReadFailure(r, telemetry.Authorization.String(), authorizationErrorCode(err), workBudgetLogAttrs(err)...)
	}
	if errors.Is(err, store.ErrResourceAccessChanged) {
		noteWriteRefusal(w, err)
	}
	if retryAfter > 0 {
		writeProjectionBusy(w, retryAfter)
	} else if !writeRequestCanceled(w, err) {
		if errors.Is(err, store.ErrIssueQuery) {
			issueRecordsErrorFor(w, r, err)
		} else {
			writeStoreFailure(w, err, internalErrorMessage)
		}
	}
	return true
}

func writeResourceAuthorizationFailure(w http.ResponseWriter, r *http.Request, sourceErr ...*error) bool {
	if hold, _ := r.Context().Value(projectionHoldKey{}).(*projectionHold); hold != nil {
		hold.mu.Lock()
		err, retryAfter := hold.authorizationErr, hold.retryAfter
		retry := len(sourceErr) != 0 && errors.Is(err, store.ErrPeerSnapshotRequired)
		if retry {
			*sourceErr[0], hold.authorizationErr = err, nil
		}
		hold.mu.Unlock()
		if retryAfter > 0 && (err == nil || errors.Is(err, errIssueAuthorizationProjectionRefused)) {
			if isPublicDirectoryRequest(r) {
				logDirectoryRefusal(r, telemetry.Authorization.String(), "projection_admission", projectionGateLogAttrs...)
			} else {
				logResourceReadFailure(r, telemetry.Authorization.String(), "projection_admission", projectionGateLogAttrs...)
			}
			writeProjectionBusy(w, retryAfter)
			return true
		}
		if err != nil {
			return retry || writeAuthorizationReadFailure(w, r, err)
		}
	}
	return writeAuthorizationReadFailure(w, r, r.Context().Err())
}

// projectionRefused reports how long to wait after a projection or
// authorization read was refused.
func projectionRefused(r *http.Request) (time.Duration, bool) {
	hold, ok := r.Context().Value(projectionHoldKey{}).(*projectionHold)
	if !ok {
		return 0, false
	}
	hold.mu.Lock()
	defer hold.mu.Unlock()
	retryAfter := max(hold.retryAfter, authorizationRetryAfter(hold.authorizationErr))
	return retryAfter, retryAfter > 0
}

// writeProjectionBusy answers a refused read: 503 with Retry-After.
func writeProjectionBusy(w http.ResponseWriter, retryAfter time.Duration) {
	(&metadataReadGate{}).busy(w, retryAfter)
}

func writeProjectionRefusal(w http.ResponseWriter, r *http.Request) bool {
	if retryAfter, refused := projectionRefused(r); refused {
		writeProjectionBusy(w, retryAfter)
		return true
	}
	return false
}
