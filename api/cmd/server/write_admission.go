package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"flow/api/internal/coordination"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// Interactive write admission (store/write_admission.go).
//
// Every API request that is not a GET, HEAD or OPTIONS is a person's write.
// From its arrival it may wait store.InteractiveWriteAdmissionBudget() in total
// for a projection slot, the COLD slot (COLD routes), room in the metadata
// work budget and the store's write lock; reads cannot exhaust the work
// budget's write reserve, and the
// write lock serves it before background writers. A write still refused (the
// budget held by other writes, or the lock queue too long) is answered 503 +
// Retry-After without having written anything.
//
// The response reports the admission: a Server-Timing entry per wait
// (write-work, write-lock) and, on a refusal, write-refused naming the stage
// and the cause, also logged ("write refused") and recorded as the
// write.refused telemetry stage.

// interactiveWriteRequest reports whether r is a person's write request.
func interactiveWriteRequest(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	path := r.URL.Path
	return strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/scim/") || path == "/mcp" || path == "/mcp/readonly"
}

// markInteractiveWrites marks write requests (store.WithInteractiveWrite) with
// their admission deadline and reports their admission on the response.
func markInteractiveWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !interactiveWriteRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		if store.InteractiveWrite(r.Context()) {
			next.ServeHTTP(w, r)
			return
		}
		ctx, admission := store.WithInteractiveWrite(r.Context(), requestArrival(r).Add(store.InteractiveWriteAdmissionBudget()))
		writer := &writeAdmissionWriter{ResponseWriter: w, ctx: ctx, admission: admission}
		next.ServeHTTP(writer, r.WithContext(ctx))
	})
}

// writeAdmissionWriter adds the admission report to the response header.
type writeAdmissionWriter struct {
	http.ResponseWriter
	ctx         context.Context
	admission   *store.WriteAdmission
	mu          sync.Mutex
	written     bool
	unconfirmed bool
	// stage and cause of a refusal the handler answered (noteWriteRefusal),
	// when the store recorded none.
	stage telemetry.Stage
	cause string
}

func (w *writeAdmissionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *writeAdmissionWriter) WriteHeader(status int) {
	if status >= 100 && status < 200 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.mu.Lock()
	first := !w.written
	w.written = true
	w.mu.Unlock()
	if first {
		w.report(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *writeAdmissionWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	written := w.written
	w.mu.Unlock()
	if !written {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *writeAdmissionWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// report adds the admission's Server-Timing entries and, for a 503, records
// and logs the refusal.
func (w *writeAdmissionWriter) report(status int) {
	header := w.Header()
	workWait, workWaits := w.admission.WorkWait()
	lockWait, lockWaits := w.admission.LockWait()
	if workWaits > 0 {
		header.Add("Server-Timing", fmt.Sprintf("write-work;dur=%.2f", float64(workWait.Microseconds())/1000))
	}
	if lockWaits > 0 {
		header.Add("Server-Timing", fmt.Sprintf("write-lock;dur=%.2f", float64(lockWait.Microseconds())/1000))
	}
	if status != http.StatusServiceUnavailable || writeMayHaveCommitted(w) {
		return
	}
	stageName, cause := w.admission.Refusal()
	stage, known := telemetry.StageNamed(stageName)
	w.mu.Lock()
	unconfirmed := w.unconfirmed
	if !known || cause == "" {
		stage, cause = w.stage, w.cause
	}
	w.mu.Unlock()
	if unconfirmed || cause == "" {
		return
	}
	header.Add("Server-Timing", fmt.Sprintf("write-refused;desc=%q", stage.String()+" "+cause))
	telemetry.RecordWriteRefusal(w.ctx, stage, cause)
	requestLoggerFrom(w.ctx).Warn("write refused", "request_id", serverRequestIDFrom(w.ctx),
		"stage", stage.String(), "cause", cause, "work_wait_ms", workWait.Milliseconds(), "lock_wait_ms", lockWait.Milliseconds(),
		"retry_after", header.Get("Retry-After"))
}

func admissionWriter(w http.ResponseWriter) *writeAdmissionWriter {
	for {
		if admission, ok := w.(*writeAdmissionWriter); ok {
			return admission
		}
		wrapped, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = wrapped.Unwrap()
	}
}

// noteWriteRefusal records why the handler answers a write 503 with err, when
// the store did not record the refusal itself.
func noteWriteRefusal(w http.ResponseWriter, err error) {
	if admission := admissionWriter(w); admission != nil {
		stage, cause := writeRefusalStage(err)
		admission.mu.Lock()
		if admission.cause == "" {
			admission.stage, admission.cause = stage, cause
		}
		admission.mu.Unlock()
	}
}

// writeRefusalStage names the admission stage and the cause of a retryable
// store refusal.
func writeRefusalStage(err error) (telemetry.Stage, string) {
	switch {
	case errors.Is(err, store.ErrResourceAccessChanged):
		// The access policy moved during every attempt.
		return telemetry.Authorization, "access_changed"
	case errors.Is(err, store.ErrWriteLockBusy):
		return telemetry.WriteLockWait, "write_lock_busy"
	case errors.Is(err, store.ErrMetadataWorkBudget):
		return telemetry.WorkAdmission, "work_budget"
	case errors.Is(err, store.ErrColdMetadataBusy):
		return telemetry.ColdSlotWait, "cold_slot_busy"
	case errors.Is(err, coordination.ErrWorkspaceLockBusy):
		return telemetry.MutationLock, "workspace_lock_busy"
	case errors.Is(err, store.ErrRecordSpoolContended):
		return telemetry.Mutation, "scratch_busy"
	case errors.Is(err, store.ErrDatabaseWriteBusy):
		return telemetry.MutationCommit, "database_busy"
	case errors.Is(err, context.DeadlineExceeded):
		return telemetry.Mutation, "deadline"
	}
	return telemetry.Mutation, "other"
}
