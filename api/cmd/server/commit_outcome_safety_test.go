package main

import (
	"context"
	"database/sql/driver"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/store"
)

func TestUnknownCommitNeverAnsweredAsNotSavedOrRetried(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"deadline", errors.Join(store.ErrCommitOutcomeUnknown, context.DeadlineExceeded)},
		{"work-budget", errors.Join(store.ErrCommitOutcomeUnknown, store.ErrMetadataWorkBudget)},
		{"access-changed", errors.Join(store.ErrCommitOutcomeUnknown, store.ErrResourceAccessChanged)},
		{"concurrent-write", errors.Join(store.ErrCommitOutcomeUnknown, store.ErrConcurrentWrite)},
		{"connection-lost", errors.Join(store.ErrCommitOutcomeUnknown, driver.ErrBadConn)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if delay, busy := retryableBusy(tc.err); busy || delay != 0 {
				t.Fatalf("retryableBusy(%v) = (%v, %t), want (0, false)", tc.err, delay, busy)
			}
			if delay := storeBusyRetryAfter(tc.err); delay != 0 {
				t.Fatalf("storeBusyRetryAfter(%v) = %v, want 0", tc.err, delay)
			}
			if delay := storeReadRetryAfter(tc.err); delay != 0 {
				t.Fatalf("storeReadRetryAfter(%v) = %v, want 0", tc.err, delay)
			}
			w := httptest.NewRecorder()
			if writeStoreRefusal(w, tc.err) {
				t.Fatalf("writeStoreRefusal handled unknown commit %v with status %d body %q", tc.err, w.Code, w.Body.String())
			}
			w = httptest.NewRecorder()
			if status, detail := protocolStoreFailure(w, tc.err); status != 0 || detail != "" || w.Header().Get("Retry-After") != "" {
				t.Fatalf("protocolStoreFailure(%v) = (%d, %q, Retry-After=%q), want (0, \"\", \"\")", tc.err, status, detail, w.Header().Get("Retry-After"))
			}
			w = httptest.NewRecorder()
			if writeReceiverConflict(w, tc.err) || writeStoreReadUnavailable(w, tc.err) || w.Header().Get("Retry-After") != "" || w.Body.Len() != 0 {
				t.Fatalf("unknown commit %v answered as retryable: %d %q", tc.err, w.Code, w.Body.String())
			}
			writeReceiverFailure(w, tc.err, "save failed")
			if w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" {
				t.Fatalf("writeReceiverFailure(%v) = %d Retry-After=%q", tc.err, w.Code, w.Header().Get("Retry-After"))
			}
			w = httptest.NewRecorder()
			writeStoreFailure(w, tc.err, "save failed")
			if w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" || strings.Contains(strings.ToLower(w.Body.String()), "not saved") {
				t.Fatalf("writeStoreFailure(%v) = %d Retry-After=%q body=%q", tc.err, w.Code, w.Header().Get("Retry-After"), w.Body.String())
			}
		})
	}
}
