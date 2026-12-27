package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// A projection already allowed to read SQL must not wait for an install on
// this replica. Go through the entire HTTP stack, including the workspace
// authorization that runs before the bootstrap handler.
func TestIssueBootstrapDuringPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	enableLocalStoreShadowTest(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	team := f.data.Teams[0].ID
	client, viewer := resourceAccessScaleJoin(t, f, "Bootstrap member", idgen.New("bootstrap-peer-")+"@example.test", "member", team)
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
		map[string]any{"name": "Before peer edit", "teamIds": []string{team}}, workspace, http.StatusCreated)

	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("bootstrap-peer-"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	reader := openScaleServerTestStore(t, config)
	if !reader.BoundedMetadataEnabled() || !reader.RecordJournalReady() {
		t.Fatal("expected bounded metadata and a ready journal")
	}
	var reloads atomic.Int64
	peer := &server{
		store: reader, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			// Fail immediately instead of making the test depend on the
			// workspace timeout while the local writer holds the lock.
			reloads.Add(1)
			return errors.New("bootstrap joined a workspace reload")
		},
	}
	peer.coordinationStarted.Store(true) // Miss pubsub, but observe the real Redis version.
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	state := func(t *testing.T) store.PeerWorkspaceState {
		t.Helper()
		got, err := reader.WorkspacePeerState(t.Context(), workspace)
		if err != nil || got.WorkspaceID != workspaceID {
			t.Fatalf("read peer state: workspace match=%t error=%v", got.WorkspaceID == workspaceID, err)
		}
		return got
	}
	read := func(t *testing.T, name, projection string, shadow bool, status int) {
		t.Helper()
		before := state(t)
		var trace store.WorkspaceReloadTrace
		ctx := store.WithWorkspaceReloadTrace(t.Context(), &trace)
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
		req.Header.Set("X-Workspace-Key", workspace)
		if projection != "" {
			req.Header.Set("X-Flow-Projection", projection)
			req.Header.Set("X-Client-ID", "browser")
		}
		if shadow {
			req.Header.Set(localStoreHeader, localStoreShadowCapability)
		}
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		if _, err := req.Cookie(sessionCookieName); err != nil {
			t.Fatal("missing member session")
		}
		w := httptest.NewRecorder()
		initial := store.ColdMetricsSnapshot()
		start := reloads.Load()
		work := reader.MetadataWorkUsedForTesting()
		handler.ServeHTTP(w, req)
		final := store.ColdMetricsSnapshot()
		if n := reloads.Load() - start; n != 0 || w.Code != status {
			t.Fatalf("bootstrap status=%d want=%d workspace reloads=%d want=0", w.Code, status, n)
		}
		for _, metric := range []string{"writerLockWaits", "writeLockRefusals", "reloadIncrementals", "reloadFulls"} {
			if delta := final[metric] - initial[metric]; delta != 0 {
				t.Errorf("bootstrap %s=%d want=0", metric, delta)
			}
		}
		if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || trace.LockedReload != 0 || trace.InstallWait != 0 {
			t.Errorf("bootstrap attempted a workspace install: %+v", trace)
		}
		if after := state(t); after.Current != before.Current || after.InstalledRevision != before.InstalledRevision {
			t.Error("bootstrap moved the peer's installed metadata")
		}
		if used := reader.MetadataWorkUsedForTesting(); used != work {
			t.Errorf("bootstrap retained metadata work: before=%d after=%d", work, used)
		}
		if status != http.StatusOK {
			if w.Header().Get(localStoreHeader) != "" || w.Header().Get(changeCursorHeader) != "" {
				t.Error("denied bootstrap exposed a cursor")
			}
			return
		}
		var got domain.Bootstrap
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Workspace.ID != workspaceID || got.Viewer.ID != viewer.ID || !got.IssueCollectionPaged {
			t.Fatal("wrong bootstrap scope")
		}
		if projection == "project-list" {
			if slices.ContainsFunc(got.Projects, func(p domain.Project) bool { return p.ID == project.ID }) || len(got.States) != 0 {
				t.Fatal("project list included a non-favorite or workflow states")
			}
		} else if !slices.ContainsFunc(got.Projects, func(p domain.Project) bool { return p.ID == project.ID && p.Name == name }) {
			t.Fatal("committed project missing")
		}
		if projection == "issue-detail" && !got.ResourceDetailsOmitted {
			t.Fatal("issue detail did not mark omitted resource bodies")
		}
		if !shadow && w.Header().Get(localStoreHeader) != "" {
			t.Fatal("unexpected journal cursor")
		}
		// These cursors number different streams. With no concurrent write,
		// neither can pass its own SQL head captured before the request.
		cursor, err := strconv.ParseInt(w.Header().Get(changeCursorHeader), 10, 64)
		if err != nil || cursor < 0 || cursor > before.EventHead {
			t.Fatalf("event cursor=%d head=%d error=%v", cursor, before.EventHead, err)
		}
		if shadow {
			var stamp localStoreStamp
			if err := json.Unmarshal([]byte(w.Header().Get(localStoreHeader)), &stamp); err != nil {
				t.Fatal(err)
			}
			epoch, err := reader.AuthzEpoch(t.Context(), workspaceID)
			if err != nil || epoch == "" || stamp.AuthzEpoch != epoch || stamp.WorkspaceID != workspaceID || stamp.ViewerID != viewer.ID {
				t.Fatalf("journal authority mismatch: %v", err)
			}
			head, err := strconv.ParseInt(stamp.Head, 10, 64)
			if err != nil || head < 0 || head > before.Head {
				t.Fatalf("journal cursor=%d head=%d error=%v", head, before.Head, err)
			}
		}
	}

	initial := state(t)
	if !initial.Current {
		t.Fatal("control replica not current")
	}
	read(t, project.Name, "", true, http.StatusOK)
	const renamed = "Committed peer edit"
	edit := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project.ID,
		map[string]string{"name": renamed}, workspace, http.StatusOK)
	if edit.ID != project.ID || edit.Name != renamed {
		t.Fatal("project edit did not commit")
	}
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	if behind := state(t); behind.Current || behind.MetadataRevision <= initial.MetadataRevision || behind.Head <= initial.Head {
		t.Fatalf("expected an unapplied project commit, current=%t revision=%d→%d journal=%d→%d",
			behind.Current, initial.MetadataRevision, behind.MetadataRevision, initial.Head, behind.Head)
	}
	release := reader.HoldWriteLockForTesting()
	defer release()
	holdRouteRefresh(t, peer, workspace)
	t.Run("session", func(t *testing.T) { read(t, renamed, "", false, http.StatusOK) })
	t.Run("journal", func(t *testing.T) { read(t, renamed, "", true, http.StatusOK) })
	for _, projection := range []string{"project-list", "issue-detail"} {
		t.Run(projection, func(t *testing.T) { read(t, renamed, projection, false, http.StatusOK) })
	}
	t.Run("projection-retry", func(t *testing.T) {
		previous := peer.apiRateLimits()
		defer func() { peer.apiRateLimiter = previous }()
		limits := defaultAPIRateLimitConfig()
		limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
		buckets := &workspaceReadBuckets{}
		peer.apiRateLimiter = newAPIRateLimiter(limits, buckets)
		attempts := 0
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/issue-records/bootstrap", func(w http.ResponseWriter, r *http.Request) {
			attempts++
			scope, eligible := peer.issueBootstrapBatchScope(r)
			if !eligible || scope.projection != "issue-detail" || scope.workspaceID != workspaceID || scope.journal {
				t.Fatal("missing projected session scope")
			}
			for _, projection := range []string{"project-list", ""} {
				other := r.Clone(r.Context())
				other.Header.Set("X-Flow-Projection", projection)
				if projection == "" {
					other.Header.Set(localStoreHeader, localStoreShadowCapability)
				}
				if next, ok := peer.issueBootstrapBatchScope(other); !ok || next == scope || next.projection != projection || next.journal != (projection == "") {
					t.Fatal("projection and journal scopes must be distinct")
				}
			}
			if attempts > 1 {
				if retry, _ := r.Context().Value(issueReadRetryKey{}).(issueReadRetry); retry.workspaceID != workspaceID {
					t.Fatal("retry lost the original workspace")
				}
			}
			if attempts < 3 && !deferAuthorizationRetry(r, store.ErrAccessChanged) {
				t.Fatal("expected authorization retry")
			}
		})
		ctx := store.WithSQLTransactionCountForTesting(t.Context(), &buckets.starts)
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
		req.Header.Set("X-Workspace-Key", workspace)
		req.Header.Set("X-Flow-Projection", "issue-detail")
		req.Header.Set("X-Client-ID", "browser")
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(peer.limitAuthenticatedAPI(mux))).ServeHTTP(w, req)
		if attempts != 3 || w.Code != 200 || len(buckets.keys) != 1 || buckets.pinned || w.Header().Get("X-RateLimit-Requests-Limit") == "" {
			t.Errorf("attempts=%d status=%d charges=%d inside snapshot=%t", attempts, w.Code, len(buckets.keys), buckets.pinned)
		}
	})
	// A fresh second session shares the member's policy, but revoking
	// just its cookie after projection must not end the original session.
	_, second, err := writer.Login(t.Context(), viewer.Email, "p03-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	between := func(t *testing.T, token string, want int, change func() error) {
		t.Helper()
		var projected, changed atomic.Bool
		var changeErr error
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "SELECT e.head FROM workspace_states") {
				projected.Store(true)
			}
			// The first live authority check after the projection has
			// released its connection, before any response can be written.
			if projected.Load() && strings.Contains(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") && changed.CompareAndSwap(false, true) {
				changeErr = change()
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
		req.Header.Set("X-Workspace-Key", workspace)
		req.Header.Set(localStoreHeader, localStoreShadowCapability)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		w := httptest.NewRecorder()
		start, work := reloads.Load(), reader.MetadataWorkUsedForTesting()
		handler.ServeHTTP(w, req)
		if !changed.Load() || changeErr != nil {
			t.Fatalf("missed authority change after projection: projected=%t changed=%t error=%v", projected.Load(), changed.Load(), changeErr)
		}
		if w.Code != want || w.Header().Get(localStoreHeader) != "" || w.Header().Get(changeCursorHeader) != "" ||
			strings.Contains(w.Body.String(), renamed) || strings.Contains(w.Body.String(), project.ID) {
			t.Errorf("revoked projection delivered data, cursors or wrong status: %d", w.Code)
		}
		if reloads.Load() != start || reader.MetadataWorkUsedForTesting() != work {
			t.Error("delivery retry reloaded the workspace or retained projection work")
		}
	}
	t.Run("logout-before-delivery", func(t *testing.T) {
		// Logout advances the epoch. Reauthorization starts over,
		// finding no authenticated principal on the second attempt.
		between(t, second, http.StatusUnauthorized, func() error { return writer.Logout(t.Context(), second) })
	})
	t.Run("other-session-still-live", func(t *testing.T) { read(t, renamed, "", true, http.StatusOK) })
	var original string
	for _, cookie := range client.Jar.Cookies(httptest.NewRequest(http.MethodGet, f.host.URL, nil).URL) {
		if cookie.Name == sessionCookieName {
			original = cookie.Value
		}
	}
	if original == "" || original == second {
		t.Fatal("expected two distinct sessions")
	}
	t.Run("suspend-before-delivery", func(t *testing.T) {
		between(t, original, http.StatusForbidden, func() error { return writer.SuspendMember(t.Context(), workspaceID, viewer.ID) })
	})
	t.Run("revoked", func(t *testing.T) { read(t, "", "", true, http.StatusForbidden) })
	for _, projection := range []string{"project-list", "issue-detail"} {
		t.Run("revoked-"+projection, func(t *testing.T) { read(t, "", projection, false, http.StatusForbidden) })
	}
}

// A hidden team favorite can change without moving the batch revision. A
// session arriving after the read starts needs its own projection. Readers
// admitted before sealing still share one snapshot.
func TestIssueBootstrapSessionBatchSeal(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ctx := t.Context()
	ws, user, team := f.data.Workspace.URLKey, f.data.Viewer.ID, f.data.Teams[0].ID
	revision, err := repo.IssueBootstrapRevision(ctx, ws)
	if err != nil || revision == "" {
		t.Fatalf("missing revision: %v", err)
	}
	scope := issueBootstrapBatchScope{workspace: ws, principal: user, workspaceID: f.data.Workspace.ID, epoch: "session"}
	var batches issueBootstrapBatches
	first, producer, joined := batches.join(scope, 2)
	if !producer || !joined {
		t.Fatal("first reader did not start a projection")
	}
	second, producer, joined := batches.join(scope, 2)
	if producer || !joined || first != second {
		t.Fatal("concurrent reader did not join before seal")
	}
	batches.seal(first, revision)
	if err := repo.SetTeamDefaultFavoriteOverride(ctx, ws, user, "team", team, true); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := repo.SetTeamDefaultFavoriteOverride(ctx, ws, user, "team", team, false); err != nil {
			t.Error(err)
		}
	}()
	current, err := repo.IssueBootstrapRevision(ctx, ws)
	if err != nil || current != revision {
		t.Fatalf("expected unchanged batch revision for a personal override: %v", err)
	}
	late, producer, joined := batches.join(scope, 2)
	if late != nil || producer || joined || batches.waiting != 1 || first.readers != 2 {
		t.Fatal("late session must go directly to a new gated read")
	}
	batches.finish(scope, first)
	batches.leave(second, false, true)
	batches.leave(first, true, true)
	if batches.waiting != 0 || len(batches.active) != 0 || first.readers != 0 {
		t.Fatal("sealed batch retained waiters")
	}
}
