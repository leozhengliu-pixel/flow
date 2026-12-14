package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/store"
)

// A retryable read refusal on the issue bootstrap and the bounded read leaves
// is a 503 with Retry-After whose body carries the request id the response
// header names, and the log has the refusal's cause under that id (#328).
func TestBusyReadRefusalCarriesLoggedRequestID(t *testing.T) {
	const busyMessage = "The workspace is busy loading for other people; retry in a moment"
	for _, tc := range []struct {
		name, logMessage, cause string
		answer                  func(http.ResponseWriter, error)
		err                     error
	}{
		{"bootstrap work budget", "read refused as busy", "work_budget", issueBootstrapError,
			fmt.Errorf("resident policy teams: %w", store.ErrMetadataWorkBudget)},
		{"bootstrap page budget", "read refused as busy", "page_budget", issueBootstrapError,
			fmt.Errorf("team policy page: %w", store.ErrMetadataPageBudget)},
		{"bootstrap access kept changing", "read refused as busy", "access_changed", issueBootstrapError,
			fmt.Errorf("bounded bootstrap: %w", store.ErrAccessChanged)},
		{"read leaf work budget", "read refused as busy", "work_budget", func(w http.ResponseWriter, err error) {
			if !readLeafBusy(w, err) {
				t.Fatal("a work budget refusal was not answered as busy")
			}
		}, store.ErrMetadataWorkBudget},
		{"issue query cold slot", "issue query failed", "cold_slot_busy", issueRecordsError,
			fmt.Errorf("cold read: %w", store.ErrColdMetadataBusy)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureServerLogs(t)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/issue-records/bootstrap", func(w http.ResponseWriter, _ *http.Request) {
				tc.answer(w, tc.err)
			})
			w := httptest.NewRecorder()
			requestLog(mux, apiErrorEnvelope(mux)).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/issue-records/bootstrap", nil))
			id := w.Header().Get("X-Request-ID")
			body := decodeErrorBody(t, w)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Fatalf("status %d Retry-After %q, want a retryable 503", w.Code, w.Header().Get("Retry-After"))
			}
			if id == "" || body["requestId"] != id || body["error"] != busyMessage {
				t.Fatalf("busy body %v does not carry the response's request id %q", body, id)
			}
			var logged bool
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, `msg="`+tc.logMessage+`"`) && strings.Contains(line, "request_id="+id) && strings.Contains(line, "cause="+tc.cause) {
					logged = true
				}
			}
			if !logged {
				t.Fatalf("refusal was not logged with request_id=%s and cause=%s:\n%s", id, tc.cause, logs.String())
			}
		})
	}
}
