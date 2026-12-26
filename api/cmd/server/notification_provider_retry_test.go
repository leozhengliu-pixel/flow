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

// Use the issue list for the pinned read. The Inbox waits for installed policy.
// The snapshot must fit the read share. The additional provider check can
// use the reserve. A retry should respect both limits, as a fresh GET does.
func TestNotificationProviderRetryReadShare(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	workspace := f.data.Workspace.URLKey
	peer := documentDetailPeer(t, config, workspace)
	repo := peer.store
	defer repo.SetMetadataWorkLimitForTesting(256 << 20)()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/issue-records", peer.listIssueRecords)
	auth := peer.withColdMetadataRouteMux(mux, peer.authenticate(mux))
	hold := func(size int) func() {
		t.Helper()
		release, err := repo.HoldMetadataWorkForTesting(size)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	// Run one attempt at a time so the demand is available to probe the
	// same admission predicate used by waitForContendedReads.
	get := func(block bool) (*store.MetadataReadDemand, int) {
		t.Helper()
		before := repo.MetadataWorkUsedForTesting()
		attempt, demand := repo.WithMetadataReadDemand(ctx)
		var release func()
		defer func() {
			if release != nil {
				release()
			}
		}()
		var snapshot, providers int
		attempt = store.WithSQLStatementObserver(attempt, func(query string) {
			if strings.Contains(query, "r.field='identityProviders'") {
				providers++
			}
			if snapshot == 0 && strings.Contains(query, "FROM auth_session_security WHERE token_hash=") {
				used := repo.MetadataWorkUsedForTesting()
				snapshot = used - before
				if snapshot < 2<<20 {
					t.Fatalf("missing snapshot work: %d", snapshot)
				}
				if block {
					release = hold(repo.MetadataWorkLimitForTesting() - used)
				}
			}
		})
		req := httptest.NewRequestWithContext(attempt, http.MethodGet, f.host.URL+"/api/issue-records?stateId=empty-test-state", nil)
		req.Header.Set("X-Workspace-Key", workspace)
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		auth.ServeHTTP(w, req)
		if block {
			if release == nil || w.Code != http.StatusServiceUnavailable || !demand.Contended() || providers != 0 {
				t.Fatalf("expected provider contention, status=%d providers=%d", w.Code, providers)
			}
		} else if w.Code != http.StatusOK || demand.Contended() || providers != 2 {
			t.Fatalf("fresh GET did not fit, status=%d providers=%d", w.Code, providers)
		}
		return demand, snapshot
	}
	start := repo.MetadataWorkUsedForTesting()
	demand, snapshot := get(true)
	if used := repo.MetadataWorkUsedForTesting(); used != start {
		t.Fatalf("failed attempt retained %d bytes", used-start)
	}
	free := repo.MetadataWorkReadRoomForTesting()
	defer hold(free - snapshot)()
	if room := repo.MetadataWorkReadRoomForTesting(); room != snapshot {
		t.Fatalf("read room=%d want=%d", room, snapshot)
	}
	// A fix must not let the snapshot itself take any reserved bytes.
	func() {
		defer hold(1)()
		if repo.AwaitMetadataRead(ctx, demand, time.Now().Add(25*time.Millisecond)) {
			t.Fatal("retry allowed the snapshot to borrow the reserve")
		}
	}()
	if _, fresh := get(false); fresh != snapshot {
		t.Fatalf("snapshot work changed from %d to %d", snapshot, fresh)
	}
	if room := repo.MetadataWorkReadRoomForTesting(); room != snapshot {
		t.Fatalf("fresh GET changed read room to %d", room)
	}
	if !repo.AwaitMetadataRead(ctx, demand, time.Now().Add(100*time.Millisecond)) {
		t.Fatalf("retry refused despite a successful identical GET with %d bytes of read room and %d reserved", snapshot, repo.MetadataWriteReserveForTesting())
	}
}
