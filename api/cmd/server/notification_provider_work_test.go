package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
)

// Refuse the provider aggregate after the issue list read owns the only
// SQL connection. Waiting for work belongs outside the authorization attempt.
func TestNotificationProviderWorkAfterPin(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	workspace := f.data.Workspace.URLKey
	peer := documentDetailPeer(t, config, workspace)
	repo := peer.store
	for _, mode := range []string{"occupied", "released", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if mode == "occupied" {
				defer store.SetMetadataWorkRetryWaitForTesting(time.Nanosecond)()
			}
			start := repo.MetadataWorkUsedForTesting()
			var undo func()
			defer func() {
				if undo != nil {
					undo()
				}
			}()
			var attempts, sessions, providers, dispatched, held int
			observe := store.WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, "r.field='identityProviders'") {
					providers++
				}
				if !strings.Contains(query, "FROM auth_session_security WHERE token_hash=") {
					return
				}
				sessions++
				if sessions != 1 {
					return
				}
				// SessionAuthentication immediately precedes the provider check.
				used := repo.MetadataWorkUsedForTesting()
				if used-start < 2<<20 {
					t.Fatalf("missing snapshot work before provider query: %d", used-start)
				}
				if mode == "oversized" {
					// Even without concurrent work this request cannot fit.
					undo = repo.SetMetadataWorkLimitForTesting(used - start)
					return
				}
				held = repo.MetadataWorkLimitForTesting() - used
				var err error
				undo, err = repo.HoldMetadataWorkForTesting(held)
				if err != nil {
					t.Fatal(err)
				}
			})
			req := httptest.NewRequestWithContext(observe, http.MethodGet, f.host.URL+"/api/issue-records?stateId=empty-test-state", nil)
			req.Header.Set("X-Workspace-Key", workspace)
			for _, cookie := range f.admin.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/issue-records", func(w http.ResponseWriter, r *http.Request) {
				dispatched++
				if _, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !ok {
					t.Fatal("issue list handler lost its snapshot")
				}
				peer.listIssueRecords(w, r)
			})
			auth := peer.projectionGate.holdProjections(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
			handler := peer.waitForContendedReads(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts++
				auth.ServeHTTP(w, r)
				// Check before the outer wait or retry can hide a leaked lease.
				if used := repo.MetadataWorkUsedForTesting(); used != start+held {
					t.Fatalf("attempt %d retained %d bytes", attempts, used-start-held)
				}
				if attempts != 1 {
					return
				}
				if sessions != 1 || providers != 0 || dispatched != 0 {
					t.Fatalf("first attempt sessions=%d providers=%d dispatched=%d", sessions, providers, dispatched)
				}
				if _, err := repo.WorkspacePeerState(ctx, workspace); err != nil {
					t.Fatalf("only connection unavailable after refusal: %v", err)
				}
				if mode == "released" {
					undo()
					undo, held = nil, 0
				}
			}))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			retry := w.Header().Get("Retry-After")
			if mode == "released" {
				if w.Code != http.StatusOK || retry != "" || attempts != 2 || dispatched != 1 || providers != 2 || sessions != 3 {
					t.Fatalf("status=%d retry=%q attempts=%d dispatched=%d providers=%d sessions=%d", w.Code, retry, attempts, dispatched, providers, sessions)
				}
				decodeRecorder[store.IssueRecordPage](t, w, http.StatusOK)
				return
			}
			if w.Code != http.StatusServiceUnavailable || attempts != 1 || dispatched != 0 || strings.Contains(w.Body.String(), `"items"`) {
				t.Fatalf("status=%d attempts=%d dispatched=%d", w.Code, attempts, dispatched)
			}
			if mode == "occupied" && retry != "2" {
				t.Fatalf("temporary contention Retry-After=%q", retry)
			}
			if mode == "oversized" && retry != "" {
				t.Fatalf("permanent refusal advertised a retry: %q", retry)
			}
		})
	}
}
