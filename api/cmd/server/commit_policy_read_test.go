package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A journaled write reads the policy epoch just before COMMIT, with a time limit
// of its own. When a busy database exceeds it, the write is rolled back and the
// client is told to retry. A client that left is not told that.
func TestCommitPolicyReadStalled(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, config))
	send := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, f.host.URL+path, strings.NewReader(body))
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		return w
	}
	for _, test := range []struct {
		name, method, path, body string
		status                   int
	}{
		{"comment", http.MethodPost, "/api/issue-records/scope-issue/comments", `{"body":"Stalled"}`, http.StatusCreated},
		{"label", http.MethodDelete, "/api/labels/scope-label", "", http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "comment" && config.Driver == "sqlite" {
				t.Skip("SQLite journals a small write in one statement, without this read")
			}
			// interrupt runs at the epoch read that follows the event insert.
			try := func(ctx context.Context, interrupt func()) *httptest.ResponseRecorder {
				inserted, stalled := false, false
				w := send(store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, _ []any) {
					if strings.Contains(q, "INSERT INTO domain_events(") {
						inserted = true
					} else if inserted && !stalled && strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
						stalled = true
						interrupt()
					}
				}), test.method, test.path, test.body)
				if !stalled {
					t.Fatalf("the commit did not read the epoch: status=%d body=%s", w.Code, w.Body)
				}
				return w
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if w := try(ctx, cancel); w.Code < 400 || w.Code == http.StatusServiceUnavailable {
				t.Fatalf("canceled: status=%d body=%s", w.Code, w.Body)
			}
			// The limit is two seconds.
			w := try(t.Context(), func() { time.Sleep(2100 * time.Millisecond) })
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Fatalf("stalled: status=%d retry=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body)
			}
			if w := send(t.Context(), test.method, test.path, test.body); w.Code != test.status {
				t.Fatalf("retry: status=%d want=%d body=%s", w.Code, test.status, w.Body)
			}
			if test.name == "comment" {
				stored := authRequest[struct {
					Comments map[string][]domain.Comment `json:"comments"`
				}](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.data.Workspace.URLKey, http.StatusOK).Comments["scope-issue"]
				if len(stored) != 1 {
					t.Fatalf("%d comments are stored, want 1", len(stored))
				}
			}
		})
	}
}

// The team is already committed when the creator's membership is written.
func TestCommitPolicyReadAfterTeamCreation(t *testing.T) {
	if httpAllocationDatabaseFixtureScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("the single-statement journal has no separate membership epoch read")
	}
	db := newScaleDatabase(t)
	handler := db.handler(t, true)
	inserted, stalled := false, false
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "INSERT INTO team_memberships(") {
			inserted = true
		} else if inserted && !stalled && strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
			stalled = true
			time.Sleep(2100 * time.Millisecond)
		}
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/workspaces/"+db.key+"/teams", strings.NewReader(`{"name":"Commit check","key":"CMT"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if !stalled || w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" {
		t.Fatalf("membership stalled=%v status=%d retry=%q body=%s", stalled, w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	data, ok := db.repo.WorkspaceMetadata(db.key)
	if !ok || !domain.TeamKeyTaken(&data, "CMT", "") {
		t.Fatal("the first transaction did not store the team")
	}
}

// After COMMIT was sent, an expired limit does not say whether the write is
// stored. The client must not be told that it was not.
func TestAmbiguousDeadlineIsNotRetryable(t *testing.T) {
	w := httptest.NewRecorder()
	respondMutation(w, context.DeadlineExceeded, http.StatusCreated, nil)
	if w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" {
		t.Fatalf("status=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
	}
}
