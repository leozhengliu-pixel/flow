package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// The peer misses notifications while the writer keeps committing. A failed
// install makes an accidental wait immediately observable, without timers.
func TestSearchDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	public := f.data.Teams[0].ID
	private := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams",
		map[string]any{"name": "Private search", "key": "SNP", "private": true}, "", http.StatusCreated)
	member, user := resourceAccessScaleJoin(t, f, "Search member", idgen.New("search-")+"@example.test", "member", public, private.ID)
	selected := scaleKey(t, f, []string{"read"}, []string{public})
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: workspace, ConnectTimeout: time.Second,
		Cache: coordination.SharedCacheConfig{Viewer: true, OpTimeout: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	config.MaxOpenConns = 1
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir()}
	peer.store.SetWorkspaceCoordinator(coordinator)
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)
	const term = "Needleorchard"
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
		map[string]any{"name": term + " project", "teamIds": []string{public}}, workspace, http.StatusCreated)
	restricted := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": term + " restricted", "teamId": private.ID}, workspace, http.StatusCreated)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: done, err: errors.New("no peer refresh")}}
	peer.workspaceVersions.mu.Unlock()
	behind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("expected lagging peer, current=%t err=%v", state.Current, err)
		}
	}
	behind()
	read := func(client *http.Client, token, query string, expected int, during func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		var attempts, probes int
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/search", func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if _, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !ok {
				t.Fatal("missing search authorization snapshot")
			}
			if attempts == 1 && during != nil {
				during(r)
			}
			peer.searchWorkspace(w, r)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(sql string) {
			if strings.Contains(sql, "domain_event_sequencing") && strings.Contains(sql, "workspace_record_journal_heads") {
				probes++
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/search?"+query, nil)
		req.Header.Set("X-Workspace-Key", workspace)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else {
			for _, cookie := range client.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
		}
		before := peer.store.MetadataWorkUsedForTesting()
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		if attempts != expected || probes != 0 {
			t.Fatalf("status=%d dispatches=%d want=%d freshness probes=%d", w.Code, attempts, expected, probes)
		}
		if after := peer.store.MetadataWorkUsedForTesting(); after != before {
			t.Fatalf("search work before=%d after=%d", before, after)
		}
		return w
	}
	has := func(page domain.SearchResponse, id string) bool {
		return slices.ContainsFunc(page.Results, func(result domain.SearchResult) bool { return result.ID == id })
	}
	const query = "q=" + term + "&types=project,issue"
	// Prime the same member at the same epoch outside a transaction.
	// Sharing its fill with a pinned search can strand the sole SQL
	// connection behind a live reader waiting for that connection.
	if _, _, err := peer.store.IssueQueryAccess(t.Context(), workspace, user.ID); err != nil {
		t.Fatal(err)
	}
	viewerHits := func() int64 { return coordination.SharedCacheCounters()["redisCacheViewerHits"] }
	cold := viewerHits()
	visible := decodeRecorder[domain.SearchResponse](t, read(member, "", query, 1, nil), http.StatusOK)
	if viewerHits() != cold || len(sharedCacheValues(t, redis, "viewer")) != 2 {
		t.Fatal("search did not fill its own membership entry")
	}
	if !has(visible, project.ID) || !has(visible, restricted.ID) {
		t.Fatal("missing committed project or private team issue")
	}
	if len(visible.History) == 0 || visible.History[0].Query != term || visible.History[0].UseCount != 1 {
		t.Fatal("history did not include current search")
	}
	scoped := decodeRecorder[domain.SearchResponse](t, read(nil, selected, query, 1, nil), http.StatusOK)
	if !has(scoped, project.ID) || has(scoped, restricted.ID) {
		t.Fatal("search ignored selected teams")
	}
	if err := writer.RecordRecent(t.Context(), workspaceID, user.ID, "issue", restricted.ID); err != nil {
		t.Fatal(err)
	}
	recent := decodeRecorder[domain.SearchResponse](t, read(member, "", "types=issue", 1, nil), http.StatusOK)
	if !has(recent, restricted.ID) || len(recent.Recent) == 0 {
		t.Fatal("missing authorized recent result")
	}
	warm := viewerHits()
	revoked := decodeRecorder[domain.SearchResponse](t, read(member, "", query, 2, func(*http.Request) {
		if viewerHits() <= warm {
			t.Fatal("revocation did not race a cached membership")
		}
		if err := writer.SetTeamMembership(t.Context(), workspaceID, private.ID, user.ID, "member", false); err != nil {
			t.Fatal(err)
		}
	}), http.StatusOK)
	if !has(revoked, project.ID) || has(revoked, restricted.ID) {
		t.Fatal("retry did not use current team policy")
	}
	if len(revoked.History) == 0 || revoked.History[0].UseCount != 2 {
		t.Fatal("retry must record one search")
	}
	denied := read(member, "", query, 1, func(r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
	})
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), term) {
		t.Fatalf("revoked session status=%d", denied.Code)
	}
	history, err := writer.SearchHistory(t.Context(), workspaceID, user.ID, 8)
	if err != nil || len(history) != 1 || history[0].UseCount != 2 {
		t.Fatalf("revoked request changed history, err=%v", err)
	}

	// Exercise both a cache fill and a hit while the peer stays behind. A
	// rename doesn't change authorization. The in-flight request still sees
	// its snapshot, and the next one must not reuse that old projection.
	const projects = "q=" + term + "&types=project"
	for range 3 {
		decodeRecorder[domain.SearchResponse](t, read(f.admin, "", projects, 1, nil), http.StatusOK)
	}
	hits := coordination.SharedCacheCounters()["redisCacheSearchHits"]
	const renamed = term + " renamed"
	during := decodeRecorder[domain.SearchResponse](t, read(f.admin, "", projects, 1, func(*http.Request) {
		authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project.ID,
			map[string]string{"name": renamed}, workspace, http.StatusOK)
	}), http.StatusOK)
	if coordination.SharedCacheCounters()["redisCacheSearchHits"] <= hits {
		t.Fatal("snapshot search missed a warm projection")
	}
	after := decodeRecorder[domain.SearchResponse](t, read(f.admin, "", projects, 1, nil), http.StatusOK)
	if len(during.Results) != 1 || during.Results[0].ID != project.ID || during.Results[0].Title != project.Name ||
		len(after.Results) != 1 || after.Results[0].ID != project.ID || after.Results[0].Title != renamed {
		t.Fatal("cache crossed a search snapshot boundary")
	}
	behind()
}
