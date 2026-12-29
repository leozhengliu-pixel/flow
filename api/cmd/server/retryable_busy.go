package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/store"
)

// busyDeadlineRetryAfter is the Retry-After of a request that ran out of its
// own time budget (a handler's context deadline) or of the metadata work budget.
const busyDeadlineRetryAfter = 2 * time.Second

// retryableBusy reports whether err means "the server was too busy right now"
// and how long the client should wait: a full or timed-out COLD slot, a lock
// another replica holds, an exhausted metadata work budget, or the request's
// own deadline. A cancelled context (the client left) is not busy.
func retryableBusy(err error) (time.Duration, bool) {
	switch {
	case err == nil, errors.Is(err, context.Canceled), store.MayHaveCommitted(err):
		return 0, false
	case errors.Is(err, store.ErrColdMetadataBusy):
		return store.ColdMetadataBusyRetryAfter, true
	case errors.Is(err, coordination.ErrWorkspaceLockBusy):
		return workspaceLockBusyRetryAfter, true
	case errors.Is(err, store.ErrWriteLockBusy):
		return store.WriteLockBusyRetryAfter, true
	case errors.Is(err, store.ErrMetadataWorkBudget), errors.Is(err, context.DeadlineExceeded):
		return busyDeadlineRetryAfter, true
	case errors.Is(err, store.ErrEventAccessStale):
		// Metadata kept moving while access was resolved: retry shortly.
		return busyDeadlineRetryAfter, true
	}
	return 0, false
}

const databaseUnavailableMessage = "Database is temporarily unavailable"

func setRetryAfter(w http.ResponseWriter, delay time.Duration) bool {
	if delay <= 0 {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(delay/time.Second))))
	return true
}

// A checkpoint client uses Retry-After on a 503 to repeat its write.
func setStoreRetryAfter(w http.ResponseWriter, err error, delay time.Duration) {
	if !store.MayHaveCommitted(err) && !writeMayHaveCommitted(w) {
		setRetryAfter(w, delay)
	}
}

// writeStoreBusy handles canceled HTTP writes and transient store failures.
// Check the original request because a store operation can cancel independently.
func writeStoreBusy(w http.ResponseWriter, err error) bool {
	if errors.Is(err, context.Canceled) && !store.MayHaveCommitted(err) {
		r := apiErrorRequest(w)
		if r != nil && interactiveWriteRequest(r) && r.Context().Err() == context.Canceled && !writeMayHaveCommitted(w) {
			return writeRequestCanceled(w, err)
		}
	}
	return answerStoreBusy(w, err, true)
}

// A transport error alone cannot tell us whether a write committed.
func refusedWrite(err error) bool {
	return errors.Is(err, store.ErrWriteLockBusy) || errors.Is(err, coordination.ErrWorkspaceLockBusy) ||
		store.DatabaseWriteContended(err) && !store.MayHaveCommitted(err) || errors.Is(err, store.ErrRecordSpoolContended) ||
		errors.Is(err, store.ErrColdMetadataBusy) || errors.Is(err, store.ErrMetadataWorkBudget) ||
		errors.Is(err, store.ErrDatabaseUnavailable) || errors.Is(err, errToolSlotBusy)
}

func writeMayHaveCommitted(w http.ResponseWriter) bool {
	for {
		switch writer := w.(type) {
		case *toolRecorder:
			return store.WriteMayHaveCommitted(writer.request.Context())
		case *writeAdmissionWriter:
			return store.WriteMayHaveCommitted(writer.ctx)
		case interface{ Unwrap() http.ResponseWriter }:
			w = writer.Unwrap()
		default:
			return false
		}
	}
}

func databaseUnavailable(err error) bool {
	return errors.Is(err, store.ErrDatabaseUnavailable) || store.IsDatabaseConnectionError(err)
}

const writeUnconfirmedMessage = "The server could not confirm this change"
const unconfirmedChangeMessage = writeUnconfirmedMessage + ". It may have been saved."

// A detached commit can report its outcome through the error alone.
func markWriteUnconfirmed(w http.ResponseWriter) {
	w.Header().Del("Retry-After")
	if admission := admissionWriter(w); admission != nil {
		admission.mu.Lock()
		admission.unconfirmed = true
		admission.mu.Unlock()
	}
}

// A keyed client distinguishes this response from an ordinary busy gateway.
func writeUnconfirmed(w http.ResponseWriter, err error) {
	markWriteUnconfirmed(w)
	if recorder, ok := w.(*toolRecorder); ok {
		recorder.failure = err
	}
	setCreateReceiptRefused(w, false)
	writeAPIError(w, http.StatusServiceUnavailable, "write_unconfirmed", unconfirmedChangeMessage)
}

func answerStoreBusy(w http.ResponseWriter, err error, write bool) bool {
	retryAfter := storeBusyRetryAfter(err)
	// A driver lock error describes only the last step. Only a store
	// refusal can confirm that the whole operation is safe to repeat.
	directConflict := write && err != nil && store.IsDatabaseLockConflict(err) && !refusedWrite(err)
	if directConflict || store.MayHaveCommitted(err) || retryAfter > 0 && writeMayHaveCommitted(w) {
		writeUnconfirmed(w, err)
		return true
	}
	if retryAfter == 0 {
		return false
	}
	if recorder, ok := w.(*toolRecorder); ok {
		recorder.failure = err
	}
	if databaseUnavailable(err) {
		if write && errors.Is(err, store.ErrDatabaseUnavailable) {
			noteCreateReceiptRefusal(w, err)
		}
		if r := apiErrorRequest(w); r != nil {
			slog.WarnContext(r.Context(), "database unavailable",
				"request_id", serverRequestIDFrom(r.Context()), "cause", requestErrorCode(err))
		}
		setStoreRetryAfter(w, err, retryAfter)
		writeError(w, http.StatusServiceUnavailable, databaseUnavailableMessage)
		return true
	}
	if write && refusedWrite(err) {
		noteWriteRefusal(w, err)
		noteCreateReceiptRefusal(w, err)
		setRetryAfter(w, retryAfter)
		writeError(w, http.StatusServiceUnavailable, writeLockBusyMessage)
		return true
	}
	(&metadataReadGate{}).busy(w, retryAfter)
	return true
}

const writeLockBusyMessage = "The workspace is busy saving other changes; your change was not saved, retry in a moment"

const metadataWorkRefusedMessage = "The server cannot take on this change right now; it was not saved"

// writeMetadataWorkRefused answers a write the metadata work budget refused
// outright: the work would not fit even an idle budget, so it is not a
// server fault (500). Return the same Retry-After as other budget refusals
// so clients back off before sending more work.
func writeMetadataWorkRefused(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, store.ErrMetadataWorkBudget) {
		return false
	}
	if store.MayHaveCommitted(err) || writeMayHaveCommitted(w) {
		writeUnconfirmed(w, err)
		return true
	}
	if recorder, ok := w.(*toolRecorder); ok {
		recorder.failure = err
	}
	noteWriteRefusal(w, err)
	noteCreateReceiptRefusal(w, err)
	setRetryAfter(w, busyDeadlineRetryAfter)
	if r := apiErrorRequest(w); r != nil {
		slog.WarnContext(r.Context(), "metadata work refused",
			"request_id", serverRequestIDFrom(r.Context()), "cause", requestErrorCode(err))
	}
	writeError(w, http.StatusServiceUnavailable, metadataWorkRefusedMessage)
	return true
}

// writeStoreRefusal preserves the retry delay when a store operation
// reports both a busy database and a concurrent write.
func writeStoreRefusal(w http.ResponseWriter, err error) bool {
	if r := apiErrorRequest(w); r != nil && !interactiveWriteRequest(r) {
		if errors.Is(err, store.ErrMetadataWorkBudget) {
			if store.MayHaveCommitted(err) || writeMayHaveCommitted(w) {
				writeUnconfirmed(w, err)
				return true
			}
			writeProjectionBusy(w, busyDeadlineRetryAfter)
			return true
		}
		return answerStoreBusy(w, err, false) || writeStoreConflict(w, err)
	}
	return writeStoreBusy(w, err) || writeMetadataWorkRefused(w, err) || writeStoreConflict(w, err)
}

func writeStoreConflict(w http.ResponseWriter, err error) bool {
	if store.MayHaveCommitted(err) {
		return false
	}
	if errors.Is(err, store.ErrResourceAccessChanged) {
		writeProjectionBusy(w, busyDeadlineRetryAfter)
		return true
	}
	if errors.Is(err, store.ErrConcurrentWrite) {
		writeError(w, http.StatusConflict, store.ErrConcurrentWrite.Error())
		return true
	}
	return false
}

// Delivery clients can retry a temporary failure but treat a 409 as final.
func writeReceiverConflict(w http.ResponseWriter, err error) bool {
	if store.MayHaveCommitted(err) || !errors.Is(err, store.ErrConcurrentWrite) {
		return false
	}
	status, detail := protocolStoreFailure(w, err)
	writeError(w, status, detail)
	return true
}

func writeReceiverFailure(w http.ResponseWriter, err error, fallback string) {
	if !writeReceiverConflict(w, err) {
		writeStoreFailure(w, err, fallback)
	}
}

func writeStoreFailure(w http.ResponseWriter, err error, fallback string) {
	if !writeStoreRefusal(w, err) {
		writeError(w, http.StatusInternalServerError, fallback)
	}
}

func writeAPIStoreFailure(w http.ResponseWriter, err error, fallback string) {
	if !writeStoreRefusal(w, err) {
		writeAPIError(w, http.StatusInternalServerError, apiErrorInternal, fallback)
	}
}

// logReadRefusal records a retryable read refusal (503 + Retry-After) with its
// cause and the server request id. A client that sends no X-Request-ID gets
// that id in the X-Request-ID header and the error body's requestId, so the
// refusal it saw can be found in the log.
func logReadRefusal(w http.ResponseWriter, err error, retryAfter time.Duration) {
	r := apiErrorRequest(w)
	if r == nil {
		return
	}
	attrs := []any{"request_id", serverRequestIDFrom(r.Context()), "cause", requestErrorCode(err), "retry_after", retryAfter}
	slog.WarnContext(r.Context(), "read refused as busy", append(attrs, workBudgetLogAttrs(err)...)...)
}

func storeBusyRetryAfter(err error) time.Duration {
	switch {
	case store.MayHaveCommitted(err):
		return 0
	case errors.Is(err, store.ErrColdMetadataBusy):
		return store.ColdMetadataBusyRetryAfter
	case errors.Is(err, coordination.ErrWorkspaceLockBusy):
		return workspaceLockBusyRetryAfter
	case errors.Is(err, store.ErrWriteLockBusy):
		return store.WriteLockBusyRetryAfter
	case errors.Is(err, store.ErrWorkspaceReloadRace), errors.Is(err, store.ErrPeerSnapshotRequired), store.MetadataWorkContended(err), errors.Is(err, store.ErrRecordSpoolContended), store.DatabaseWriteContended(err), errors.Is(err, store.ErrDatabaseUnavailable):
		return busyDeadlineRetryAfter
	case store.IsDatabaseConnectionError(err):
		return busyDeadlineRetryAfter
	}
	return 0
}

// storeReadRetryAfter also covers deadlines returned by credential and
// realtime reads. A bare deadline on a general write is ambiguous.
func storeReadRetryAfter(err error) time.Duration {
	if store.MayHaveCommitted(err) {
		return 0
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return busyDeadlineRetryAfter
	}
	return storeBusyRetryAfter(err)
}

// SCIM and OAuth keep their own error bodies. An exchange that exhausted
// its database retries can carry both a busy error and a write conflict.
func protocolStoreFailure(w http.ResponseWriter, err error) (int, string) {
	if store.MayHaveCommitted(err) {
		markWriteUnconfirmed(w)
		return http.StatusServiceUnavailable, writeUnconfirmedMessage
	}
	if delay := storeReadRetryAfter(err); delay > 0 {
		setStoreRetryAfter(w, err, delay)
		return http.StatusServiceUnavailable, databaseUnavailableMessage
	}
	if errors.Is(err, store.ErrResourceAccessChanged) || errors.Is(err, store.ErrMetadataWorkBudget) {
		setStoreRetryAfter(w, err, busyDeadlineRetryAfter)
		return http.StatusServiceUnavailable, "The workspace is temporarily unavailable"
	}
	if errors.Is(err, store.ErrConcurrentWrite) {
		setStoreRetryAfter(w, err, busyDeadlineRetryAfter)
		return http.StatusServiceUnavailable, store.ErrConcurrentWrite.Error()
	}
	return 0, ""
}

func databaseReadUnavailable(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || databaseUnavailable(err)
}

func lookupReadFailed(first *error, err error) bool {
	if err != nil && *first == nil {
		*first = errors.Join(store.ErrDatabaseUnavailable, err)
	}
	return err != nil
}

func writeStoreReadUnavailable(w http.ResponseWriter, err error) bool {
	if store.MayHaveCommitted(err) {
		writeUnconfirmed(w, err)
		return true
	}
	if storeReadRetryAfter(err) > 0 {
		if r := apiErrorRequest(w); r != nil && isPublicDirectoryRequest(r) {
			logDirectoryRefusal(r, "handler", directoryRefusalCause(err), workBudgetLogAttrs(err)...)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeError(w, http.StatusServiceUnavailable, databaseUnavailableMessage)
		return true
	}
	return answerStoreBusy(w, err, false)
}

func isRetryableBusy(err error) bool {
	_, busy := retryableBusy(err)
	return busy
}

func requestErrorCode(err error) string {
	if errors.Is(err, errToolSlotBusy) {
		return "tool_slot_busy"
	}
	if errors.Is(err, coordination.ErrWorkspaceLockBusy) {
		return "workspace_lock_busy"
	}
	if code := store.DatabaseErrorCode(err); code != "" {
		return code
	}
	var handlerErr *internalHandlerError
	switch {
	case err == errPublicReadTimeout:
		return "timeout"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, store.ErrColdMetadataBusy):
		return "cold_slot_busy"
	// A reload that lost every race also counts as busy. Name the race below.
	case errors.Is(err, store.ErrDatabaseWriteBusy) && !errors.Is(err, store.ErrWorkspaceReloadRace):
		return "database_busy"
	case errors.Is(err, store.ErrDatabaseUnavailable):
		return "database_unavailable"
	case errors.Is(err, store.ErrWriteLockBusy):
		return "write_lock_busy"
	case errors.Is(err, store.ErrBoundedMetadataCoverage):
		return "metadata_coverage"
	case errors.Is(err, store.ErrMetadataWorkBudget):
		return "work_budget"
	case errors.Is(err, store.ErrMetadataPageBudget):
		return "page_budget"
	case errors.Is(err, store.ErrRecordSpoolContended):
		return "scratch_busy"
	case errors.Is(err, store.ErrEventAccessStale):
		return "event_access_stale"
	case errors.Is(err, store.ErrEventSourceBudget):
		return "event_source_budget"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, store.ErrAccessChanged), errors.Is(err, store.ErrAccessPolicyMoved), errors.Is(err, store.ErrResourceAccessChanged):
		return "access_changed"
	case errors.Is(err, store.ErrWorkspaceReloadRace):
		return "reload_race"
	case errors.Is(err, store.ErrRecordJournalCoverage):
		return "journal_coverage"
	case errors.As(err, &handlerErr):
		if handlerErr.cause != "" && handlerErr.cause != "unknown" {
			return handlerErr.cause
		}
		return "internal_handler"
	default:
		return "unknown"
	}
}
