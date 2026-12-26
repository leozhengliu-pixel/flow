package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestCommentAuthorizationRetryBounds(t *testing.T) {
	const path = "/api/issue-records/issue_target/comments"
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"cancel", http.StatusRequestTimeout},
		{"expired", http.StatusServiceUnavailable},
		{"exhausted", http.StatusForbidden},
		{"wrapped", http.StatusForbidden},
		{"once", http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			deadline := time.Now().Add(10 * time.Second) // within the admission budget
			if tc.name == "expired" {
				deadline = time.Now().Add(-time.Second)
			}
			ctx, admission := store.WithInteractiveWrite(ctx, deadline)
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil)
			w := httptest.NewRecorder()
			calls := 0
			retryCommentAuthorization(w, r, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls++
				state := commentRetryFrom(req)
				if store.WriteAdmissionFrom(req.Context()) != admission || !admission.Deadline().Equal(deadline) {
					t.Fatal("changed write admission")
				}
				var err error = &store.NativeCommentRetry{}
				if calls == 2 {
					if state.restart(req, err, "wid", "issue_target") || w.Header().Get("X-First") != "" {
						t.Fatal("repeated restart or leaked first response")
					}
					w.WriteHeader(http.StatusCreated)
					return
				}
				w.Header().Set("X-First", "discard")
				switch tc.name {
				case "cancel":
					cancel()
				case "exhausted":
					state.reads = 3
				case "wrapped":
					err = errors.Join(err, context.Canceled)
				}
				if !state.restart(req, err, "wid", "issue_target") {
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			want := 1
			if tc.name == "once" {
				want++
			}
			if w.Code != tc.status || calls != want {
				t.Fatalf("status=%d calls=%d, want %d and %d", w.Code, calls, tc.status, want)
			}
		})
	}
}

func TestCommentRetrySessionRate(t *testing.T) {
	limits := defaultAPIRateLimitConfig()
	limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
	s := &server{apiRateLimiter: newAPIRateLimiter(limits, nil)}
	api := s.limitAuthenticatedAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	call := func(key, token string, retry bool) int {
		ctx := context.WithValue(t.Context(), authUserContextKey{}, domain.User{ID: "actor"})
		ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{userID: "actor", sessionToken: token})
		if retry {
			state := &commentRetry{actor: "actor", session: "session", workspace: "target", retry: &store.NativeCommentRetry{}, rate: &apiRateDecision{}}
			ctx = context.WithValue(ctx, commentRetryKey{}, state)
		}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records/issue_target/comments", nil)
		r.Header.Set("X-Workspace-Key", key)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		return w.Code
	}
	if call("target", "changed", true) != 403 || call("other", "session", true) != 403 || call("target", "session", false) != 201 || call("target", "session", false) != 429 {
		t.Fatal("a changed session or workspace reached the handler or spent another request")
	}
}
