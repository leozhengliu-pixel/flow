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
			if status, detail := protocolStoreFailure(w, tc.err); status != http.StatusServiceUnavailable || detail != writeUnconfirmedMessage || w.Header().Get("Retry-After") != "" {
				t.Fatalf("protocolStoreFailure(%v) = (%d, %q, Retry-After=%q)", tc.err, status, detail, w.Header().Get("Retry-After"))
			}
			w = httptest.NewRecorder()
			if writeReceiverConflict(w, tc.err) || w.Header().Get("Retry-After") != "" || w.Body.Len() != 0 {
				t.Fatalf("unknown commit %v answered as a conflict: %d %q", tc.err, w.Code, w.Body.String())
			}
			for name, answer := range map[string]func(http.ResponseWriter){
				"writeStoreRefusal":         func(w http.ResponseWriter) { writeStoreRefusal(w, tc.err) },
				"writeStoreReadUnavailable": func(w http.ResponseWriter) { writeStoreReadUnavailable(w, tc.err) },
				"writeReceiverFailure":      func(w http.ResponseWriter) { writeReceiverFailure(w, tc.err, "save failed") },
				"writeStoreFailure":         func(w http.ResponseWriter) { writeStoreFailure(w, tc.err, "save failed") },
			} {
				w := httptest.NewRecorder()
				answer(w)
				if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), writeUnconfirmedMessage) {
					t.Errorf("%s(%v) = %d Retry-After=%q body=%q", name, tc.err, w.Code, w.Header().Get("Retry-After"), w.Body.String())
				}
			}
		})
	}
}
