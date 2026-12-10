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

// A request that arrives after a batch sealed shares its response only when
// nothing committed since the batch's read began; otherwise it reads again
// and sees the write.
func TestIssueBootstrapBatchLateReadersShareOnlyAnUnchangedRevision(t *testing.T) {
	// The platform database when one is configured: the revision is SQL.
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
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
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "0")
	for _, write := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "written"}[write], func(t *testing.T) {
			s := &server{store: view, metadataGate: newMetadataReadGate(1, 64, 5*time.Second, 0)}
			hold := make(chan struct{})
			var held atomic.Bool
			next := s.batchIssueBootstrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// The first batch stays in its read until the late readers came.
				if held.CompareAndSwap(false, true) {
					<-hold
				}
				s.issueRecordsBootstrap(w, r)
			}))
			handler := compressAPIResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				serveDetachedLegacyJSON(w, r, next)
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var wg sync.WaitGroup
			var mu sync.Mutex
			names := map[string]int{}
			startReader := func() {
				wg.Go(func() {
					r := f.literalRequest(user, nil, nil)
					r.Method, r.URL.Path = http.MethodGet, "/api/issue-records/bootstrap"
					r.Header.Set("Accept-Encoding", "gzip")
					r, closeRead := beginRequestResourceReads(r.WithContext(context.WithValue(ctx, authUserContextKey{}, user)))
					defer closeRead()
					r = r.WithContext(context.WithValue(r.Context(), authenticatedCredentialKey{}, authenticatedCredential{userID: user.ID, sessionToken: live}))
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					if w.Code != http.StatusOK {
						t.Errorf("status %d", w.Code)
						return
					}
					body, err := gzip.NewReader(w.Body)
					if err != nil {
						t.Error(err)
						return
					}
					defer body.Close()
					var data domain.Bootstrap
					if err := json.NewDecoder(body).Decode(&data); err != nil {
						t.Error(err)
						return
					}
					index := slices.IndexFunc(data.Projects, func(p domain.Project) bool { return p.ID == f.project })
					if index < 0 {
						t.Error("response lost the project")
						return
					}
					mu.Lock()
					names[data.Projects[index].Name]++
					mu.Unlock()
				})
			}
			batchState := func(check func(*issueBootstrapBatch) bool) bool {
				for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
					s.issueBootstrapBatches.mu.Lock()
					ok := false
					for _, batch := range s.issueBootstrapBatches.active {
						ok = check(batch)
					}
					s.issueBootstrapBatches.mu.Unlock()
					if ok {
						return true
					}
					time.Sleep(time.Millisecond)
				}
				return false
			}
			// Two readers form the batch while the projection slot is taken.
			s.metadataGate.slots <- struct{}{}
			startReader()
			startReader()
			joined := batchState(func(b *issueBootstrapBatch) bool { return b.readers == 2 })
			<-s.metadataGate.slots
			sealed := batchState(func(b *issueBootstrapBatch) bool { return b.sealed && b.revision != "" })
			renamed := "Renamed while the batch read"
			if write {
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "late.rename", "", nil, func(data *domain.Bootstrap) error {
					for index := range data.Projects {
						if data.Projects[index].ID == f.project {
							data.Projects[index].Name = renamed
						}
					}
					return nil
				}); err != nil {
					close(hold)
					wg.Wait()
					t.Fatal(err)
				}
			}
			startReader()
			startReader()
			attached := batchState(func(b *issueBootstrapBatch) bool { return b.readers == 4 })
			if write {
				// Give the late readers time to compare revisions.
				time.Sleep(200 * time.Millisecond)
			}
			close(hold)
			wg.Wait()
			if !joined || !sealed {
				t.Fatalf("batch did not form: joined=%t sealed=%t", joined, sealed)
			}
			served := s.metadataGate.served.Load()
			if !write && (!attached || served != 1 || len(names) != 1) {
				t.Fatalf("late readers of an unchanged revision did not share the batch: attached=%t projections=%d names=%v", attached, served, names)
			}
			// The held batch read begins after the write here, so every
			// response has it; the late readers must still read again.
			if write && (attached || served < 2 || names[renamed] != 4) {
				t.Fatalf("late readers after a write shared a read that missed it: attached=%t projections=%d names=%v", attached, served, names)
			}
			if used := view.MetadataWorkUsedForTesting(); used != 0 || len(s.issueBootstrapBatches.active) != 0 || s.issueBootstrapBatches.waiting != 0 {
				t.Fatalf("batch retained work (%d bytes) or waiters", used)
			}
		})
	}
}
