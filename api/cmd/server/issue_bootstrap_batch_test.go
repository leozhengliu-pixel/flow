package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueBootstrapBatchSharesWireReadAndChecksSessions(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "bootstrap.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := issueBootstrapRoutesSeed(t, repo)
	workspace, user := f.data.Workspace.URLKey, f.principals[2].user
	_, live, err := repo.Login(t.Context(), user.Email, "p03-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, cache := range []string{"0", "268435456"} {
		t.Run(cache, func(t *testing.T) {
			t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", cache)
			_, revoked, err := repo.Login(t.Context(), user.Email, "p03-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.Logout(t.Context(), revoked); err != nil {
				t.Fatal(err)
			}
			s := &server{store: view, metadataGate: newMetadataReadGate(1, 64, 5*time.Second, 0)}
			next := s.batchIssueBootstrap(http.HandlerFunc(s.issueRecordsBootstrap))
			handler := compressAPIResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				serveDetachedLegacyJSON(w, r, next)
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			const readers = 24
			var wg sync.WaitGroup
			var passed atomic.Int64
			// Hold the projection slot until every reader has joined. This
			// exercises batches deterministically on slow CI hosts too.
			s.metadataGate.slots <- struct{}{}
			startReader := func(session string) {
				wg.Go(func() {
					r := f.literalRequest(user, nil, nil)
					r.Method, r.URL.Path = http.MethodGet, "/api/issue-records/bootstrap"
					r.Header.Set("Accept-Encoding", "gzip")
					r.Header.Set(localStoreHeader, localStoreShadowCapability)
					r, closeRead := beginRequestResourceReads(r.WithContext(context.WithValue(ctx, authUserContextKey{}, user)))
					defer closeRead()
					r = r.WithContext(context.WithValue(r.Context(), authenticatedCredentialKey{}, authenticatedCredential{userID: user.ID, sessionToken: session}))
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					if session == revoked {
						if w.Code != http.StatusForbidden {
							t.Errorf("revoked session got %d, want forbidden", w.Code)
						}
						return
					}
					if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "gzip" {
						t.Errorf("shared response status %d, encoding %q", w.Code, w.Header().Get("Content-Encoding"))
						return
					}
					body, err := gzip.NewReader(w.Body)
					if err != nil {
						t.Error(err)
						return
					}
					defer body.Close()
					var data domain.Bootstrap
					var stamp localStoreStamp
					if err := json.NewDecoder(body).Decode(&data); err != nil || data.Viewer.ID != user.ID || !data.IssueCollectionPaged || len(data.Issues) != 0 || !slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == f.project }) {
						t.Errorf("shared response did not preserve the paged bootstrap: %v", err)
						return
					}
					if err := json.Unmarshal([]byte(w.Header().Get(localStoreHeader)), &stamp); err != nil || stamp.ViewerID != user.ID || stamp.Head == "" || w.Header().Get("Cache-Control") != "private, no-store" {
						t.Errorf("shared response lost its journal stamp: %v", err)
						return
					}
					passed.Add(1)
				})
			}
			waitForReaders := func(count int) bool {
				for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
					s.issueBootstrapBatches.mu.Lock()
					joined := false
					for _, batch := range s.issueBootstrapBatches.active {
						joined = batch.readers == count
					}
					s.issueBootstrapBatches.mu.Unlock()
					if joined {
						return true
					}
					time.Sleep(time.Millisecond)
				}
				return false
			}
			startReader(live)
			if !waitForReaders(1) {
				<-s.metadataGate.slots
				wg.Wait()
				t.Fatal("producer did not join the batch")
			}
			for range readers - 2 {
				startReader(live)
			}
			startReader(revoked)
			joined := waitForReaders(readers)
			<-s.metadataGate.slots
			wg.Wait()
			if !joined || passed.Load() != readers-1 || s.metadataGate.served.Load() != 1 {
				t.Fatalf("joined=%t, successful readers=%d, projections=%d", joined, passed.Load(), s.metadataGate.served.Load())
			}
			if used := view.MetadataWorkUsedForTesting(); used != 0 || len(s.issueBootstrapBatches.active) != 0 || s.issueBootstrapBatches.waiting != 0 {
				t.Fatalf("batch retained work (%d bytes) or waiters", used)
			}
		})
	}
}

func TestIssueBootstrapTransportOverloadIncludesRetryAfter(t *testing.T) {
	ctx := context.WithValue(t.Context(), legacyTransportBudgetKey{}, &realtimeBudget{limit: 128 << 10})
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/issue-records/bootstrap", nil)
	w := httptest.NewRecorder()
	serveDetachedLegacyJSON(w, r, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("transport started with no available capacity")
	}))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("transport refusal status=%d headers=%v", w.Code, w.Header())
	}
}
