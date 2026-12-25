package main

import (
	"context"
	"encoding/json"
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

type syncChangesPair struct {
	scalePlatformFixture
	config  store.DatabaseConfig
	peer    *server
	private string
}

func newSyncChangesPair(t *testing.T) syncChangesPair {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	workspace := f.data.Workspace.URLKey
	private := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams",
		map[string]any{"name": "Sync restricted", "key": "SYN", "private": true}, "", http.StatusCreated)
	return syncChangesPeer(t, f, config, private.ID)
}

func syncChangesPeer(t *testing.T, f scalePlatformFixture, config store.DatabaseConfig, private string) syncChangesPair {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: workspace, ConnectTimeout: time.Second,
		Cache: coordination.SharedCacheConfig{SyncPage: true, OpTimeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir(), realtime: newRealtimeHub()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)
	return syncChangesPair{f, config, peer, private}
}

func (p syncChangesPair) head(t *testing.T) string {
	t.Helper()
	head, err := p.repository.RecordJournalHead(t.Context(), p.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func (p syncChangesPair) assertBehind(t *testing.T) {
	t.Helper()
	if state, err := p.peer.store.WorkspacePeerState(t.Context(), p.data.Workspace.URLKey); err != nil || state.Current {
		t.Fatalf("expected a lagging replica, current=%t err=%v", state.Current, err)
	}
}

func (p syncChangesPair) refuseRefresh(t *testing.T) {
	t.Helper()
	workspace := p.data.Workspace.URLKey
	if _, err := p.peer.coordinator.CacheIncr(t.Context(), p.peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	p.assertBehind(t)
	// A completed failed reload turns any freshness wait into an immediate
	// refusal, independently of wall time or the configured peer mode.
	done := make(chan struct{})
	close(done)
	p.peer.workspaceVersions.mu.Lock()
	p.peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: done, err: errors.New("unexpected sync freshness wait")}}
	p.peer.workspaceVersions.mu.Unlock()
}

func (p syncChangesPair) read(t *testing.T, client *http.Client, token, query string, wantAttempts int, during func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	attempts := 0
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sync/changes", func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 && during != nil {
			during(r)
		}
		p.peer.syncChanges(w, r)
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, p.host.URL+"/api/sync/changes?"+query, nil)
	req.Header.Set("X-Workspace-Key", p.data.Workspace.URLKey)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
	}
	if req.URL.Query().Get("surface") == "local-store" {
		req.Header.Set(localStoreHeader, p.data.Viewer.ID)
	}
	w := httptest.NewRecorder()
	p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)).ServeHTTP(w, req)
	if attempts != wantAttempts {
		t.Fatalf("sync dispatched %d times, want %d, status %d", attempts, wantAttempts, w.Code)
	}
	if used := p.peer.realtime.budget.used.Load(); used != 0 {
		t.Fatalf("sync retained %d realtime bytes", used)
	}
	return w
}

func TestSyncChangesDuringPeerLag(t *testing.T) {
	p := newSyncChangesPair(t)
	workspace := p.data.Workspace.URLKey
	public := p.data.Teams[0].ID
	mutate := func(edit func(*domain.Bootstrap)) {
		t.Helper()
		if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.sync_changes", "", nil, func(data *domain.Bootstrap) error {
			edit(data)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	selected := scaleKey(t, p.scalePlatformFixture, []string{"read"}, []string{public})
	start := p.head(t)
	visible, hidden, linked := idgen.New("sync-open-"), idgen.New("sync-secret-"), idgen.New("sync-linked-")
	mutate(func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: visible, Name: "Visible at authorization", TeamIDs: []string{public}})
	})
	first := p.head(t)
	mutate(func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: hidden, Name: "Restricted project", TeamIDs: []string{p.private}, Initiatives: []string{linked}})
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: linked, Name: "Restricted initiative"})
	})
	end := p.head(t)
	p.refuseRefresh(t)
	read := func(after string, hook func(*http.Request)) syncV2ChangesResponse {
		t.Helper()
		return decodeRecorder[syncV2ChangesResponse](t, p.read(t, p.admin, "", "limit=1&after="+after, 1, hook), http.StatusOK)
	}
	one := read(start, nil)
	if one.Next != first || one.Head != end || !one.HasMore || one.ResyncRequired || len(one.Transactions) != 1 || len(one.Transactions[0].Upserts) != 1 || one.Transactions[0].Upserts[0].Key.ID != visible {
		t.Fatal("first page did not deliver the first committed transaction")
	}
	two := read(one.Next, nil)
	if two.Next != end || two.Head != end || two.HasMore || two.ResyncRequired || len(two.Transactions) != 1 || two.Transactions[0].TxID == one.Transactions[0].TxID || len(two.Transactions[0].Upserts) != 2 {
		t.Fatal("second page repeated, lost or split the private transaction")
	}
	if empty := read(two.Next, nil); empty.Next != end || empty.HasMore || empty.ResyncRequired || len(empty.Transactions) != 0 {
		t.Fatal("resuming from the head repeated a transaction")
	}
	shadow := p.read(t, p.admin, "", "surface=local-store&workspaceId="+p.data.Workspace.ID+"&after="+start, 1, nil)
	if got := decodeRecorder[syncV2ChangesResponse](t, shadow, http.StatusOK); got.Next != end || len(got.Transactions) != 2 {
		t.Fatal("shadow journal did not use the same authorized cursor")
	}
	// A name edit changes the record and head without changing policy. The
	// in-flight page must contain both the old cursor and the old name.
	during := read(start, func(*http.Request) {
		mutate(func(data *domain.Bootstrap) {
			for i := range data.Projects {
				if data.Projects[i].ID == visible {
					data.Projects[i].Name = "Visible after authorization"
				}
			}
		})
	})
	if during.Head != end || len(during.Transactions) != 1 || len(during.Transactions[0].Upserts) != 1 || !strings.Contains(string(during.Transactions[0].Upserts[0].Data), "Visible at authorization") {
		t.Fatal("read mixed the authorization snapshot with newer records")
	}
	next := read(end, nil)
	if next.Head != p.head(t) || next.Next != next.Head || len(next.Transactions) != 1 || len(next.Transactions[0].Upserts) != 1 || !strings.Contains(string(next.Transactions[0].Upserts[0].Data), "Visible after authorization") {
		t.Fatal("next poll skipped the concurrent edit")
	}
	scoped := p.read(t, nil, selected, "after="+first+"&limit=1", 1, nil)
	if got := decodeRecorder[syncV2ChangesResponse](t, scoped, http.StatusOK); got.Next != end || !got.HasMore || strings.Contains(scoped.Body.String(), hidden) || strings.Contains(scoped.Body.String(), linked) {
		t.Fatal("selected key saw a restricted record or failed to advance over it")
	}
	p.assertBehind(t)
}

// Modern writes also journal field history, which invalidates the whole
// transaction. Replay the same version as an issue-only journal entry to
// exercise the cached summary path, as in the shared cache differential.
func (p syncChangesPair) replayIssueSummary(t *testing.T, start, issueID string) {
	t.Helper()
	page, err := p.repository.ReadCommittedChanges(t.Context(), p.data.Workspace.ID, start, 1, syncV2DeltaBytes)
	if err != nil || len(page.Transactions) != 1 || page.HasMore || !cacheableSyncPage(page) {
		t.Fatalf("expected one cacheable issue edit, transactions=%d err=%v", len(page.Transactions), err)
	}
	change := page.Transactions[0]
	change.Records = slices.DeleteFunc(change.Records, func(record store.RecordDelta) bool {
		return record.Key.Kind == syncIssueHistoryKind
	})
	if len(change.Records) != 1 || change.Records[0].Key != (store.RecordKey{Kind: "issues", ID: issueID}) {
		t.Fatal("expected one issue after removing its field history")
	}
	raw, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	db := rtSQL(t, p.config)
	defer db.Close()
	query := "UPDATE record_journal SET payload=? WHERE workspace_id=? AND id=?"
	if p.config.Driver == "postgres" || p.config.Driver == "postgresql" {
		query = "UPDATE record_journal SET payload=$1 WHERE workspace_id=$2 AND id=$3"
	}
	result, err := db.ExecContext(t.Context(), query, raw, p.data.Workspace.ID, change.TxID)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("replayed %d journal rows err=%v", rows, err)
	}
}

func TestSyncChangesSnapshotDelivery(t *testing.T) {
	p := newSyncChangesPair(t)
	workspace := p.data.Workspace.URLKey
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Sync member", idgen.New("sync-member-")+"@example.test", "member", p.data.Teams[0].ID, p.private)
	issue := authRequest[domain.Issue](t, p.admin, http.MethodPost, p.host.URL+"/api/issue-records",
		map[string]string{"title": "Private issue", "teamId": p.private}, workspace, http.StatusCreated)
	pinCreatedIssueAges(t, p.repository, workspace, true, issue.ID)
	start := p.head(t)
	const title = "Private sync change"
	updated := authRequest[domain.Issue](t, p.admin, http.MethodPatch, p.host.URL+"/api/issue-records/"+issue.ID,
		map[string]any{"title": title, "expectedVersion": issue.Version}, workspace, http.StatusOK)
	if updated.Title != title || p.head(t) == start {
		t.Fatal("issue update did not advance the journal")
	}
	p.refuseRefresh(t)
	query := "limit=1&after=" + start
	withHistory := p.read(t, member, "", query, 1, nil)
	var page syncV2ChangesResponse
	if withHistory.Code != http.StatusOK || json.Unmarshal(withHistory.Body.Bytes(), &page) != nil ||
		len(page.Transactions) != 1 || len(page.Transactions[0].Upserts) != 0 ||
		!slices.Contains(page.Transactions[0].Invalidations, syncIssueHistoryKind) {
		t.Fatal("issue field history did not invalidate the transaction")
	}
	p.replayIssueSummary(t, start, issue.ID)
	for _, client := range []*http.Client{p.admin, member} {
		w := p.read(t, client, "", query, 1, nil)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), title) {
			var page syncV2ChangesResponse
			err := json.Unmarshal(w.Body.Bytes(), &page)
			upserts, invalidations := 0, 0
			for _, tx := range page.Transactions {
				upserts += len(tx.Upserts)
				invalidations += len(tx.Invalidations)
			}
			t.Fatalf("missing authorized summary admin=%t status=%d decoded=%t resync=%t more=%t transactions=%d upserts=%d invalidations=%d",
				client == p.admin, w.Code, err == nil, page.ResyncRequired, page.HasMore, len(page.Transactions), upserts, invalidations)
		}
	}
	hits := func() int64 { return coordination.SharedCacheCounters()["redisCacheSyncHits"] }
	before := hits()
	w := p.read(t, member, "", query, 2, func(*http.Request) {
		if err := p.repository.SetTeamMembership(t.Context(), p.data.Workspace.ID, p.private, user.ID, "member", false); err != nil {
			t.Fatal(err)
		}
	})
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), title) || strings.Contains(w.Body.String(), issue.ID) || hits() <= before {
		t.Fatalf("cached page was not discarded after membership revocation, status %d", w.Code)
	}
	denied := p.read(t, p.admin, "", query, 1, func(r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.repository.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
	})
	if denied.Code != http.StatusForbidden || denied.Header().Get("X-Flow-Sync") != "" || strings.Contains(denied.Body.String(), title) {
		t.Fatalf("delivered a page after logout, status %d", denied.Code)
	}
	p.assertBehind(t)
}

func TestSyncChangesSnapshotDocuments(t *testing.T) {
	p := newSyncChangesPair(t)
	workspace := p.data.Workspace.URLKey
	public := p.data.Teams[0].ID
	selected := scaleKey(t, p.scalePlatformFixture, []string{"read"}, []string{public})
	start := p.head(t)
	visible, hidden := idgen.New("sync-doc-"), idgen.New("sync-private-doc-")
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.sync_documents", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents,
			domain.Document{ID: visible, SlugID: visible, Title: "Public sync document", TeamIDs: []string{public}, Creator: data.Viewer, Content: "Public body"},
			domain.Document{ID: hidden, SlugID: hidden, Title: "Private sync document", TeamIDs: []string{p.private}, Creator: data.Viewer, Content: "Private body"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.refuseRefresh(t)
	end := p.head(t)
	query := "after=" + start
	reset := decodeRecorder[syncV2ChangesResponse](t, p.read(t, p.admin, "", query+"&authzEpoch=obsolete", 1, nil), http.StatusOK)
	if !reset.ResyncRequired || reset.Next != start || reset.Head != end || len(reset.Transactions) != 0 {
		t.Fatal("stale client policy advanced the cursor or disclosed documents")
	}
	owner := p.read(t, p.admin, "", query, 1, nil)
	if owner.Code != http.StatusOK || !strings.Contains(owner.Body.String(), visible) || !strings.Contains(owner.Body.String(), hidden) || strings.Contains(owner.Body.String(), "Private body") {
		t.Fatalf("creator did not receive both document summaries, status %d", owner.Code)
	}
	scoped := p.read(t, nil, selected, query, 1, nil)
	if scoped.Code != http.StatusOK || !strings.Contains(scoped.Body.String(), visible) || strings.Contains(scoped.Body.String(), hidden) || strings.Contains(scoped.Body.String(), "Private sync document") {
		t.Fatalf("document summary ignored the key's team scope, status %d", scoped.Code)
	}
}

func TestSyncChangesSnapshotInput(t *testing.T) {
	p := newSyncChangesPair(t)
	if got := p.read(t, p.admin, "", "after=invalid", 1, nil); got.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status=%d", got.Code)
	}
	p.data.Workspace.URLKey = "missing-" + p.data.Workspace.URLKey
	if got := p.read(t, p.admin, "", "after=0", 0, nil); got.Code != http.StatusNotFound {
		t.Fatalf("missing workspace status=%d", got.Code)
	}
}

// A checkpoint can write. End the first transaction before folding and
// deliver only from a new, authorized snapshot, even on a one-slot pool.
func TestSyncChangesSnapshotCheckpoint(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	base, _ := f.seed(t, "Read checkpoint")
	config := f.db.config
	config.MaxOpenConns = 1
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: f.db.key, ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir(), realtime: newRealtimeHub()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)
	before := peer.store.MetadataWorkUsedForTesting()
	mux := http.NewServeMux()
	dispatched := 0
	mux.HandleFunc("GET /api/sync/changes", func(w http.ResponseWriter, r *http.Request) {
		dispatched++
		if _, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !ok || r.Context().Value(checkpointReadAttemptKey{}) == nil {
			t.Fatal("missing reauthorized snapshot")
		}
		peer.syncChanges(w, r)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.address+"/api/sync/changes?after=0", nil)
	req.Header.Set("X-Workspace-Key", f.db.key)
	for _, cookie := range f.owner.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
	if w.Code != http.StatusOK || dispatched != 1 {
		t.Fatalf("status=%d dispatched=%d", w.Code, dispatched)
	}
	if held := peer.realtime.budget.used.Load(); held != 0 {
		t.Fatalf("retained page encoding bytes=%d", held)
	}
	// This peer has no background sweeper. Expire the cache reference
	// installed by checkpoint folding. Leaked borrower references still count.
	peer.documentSnapshots.releaseIdle(time.Now().Add(2 * time.Minute))
	if after := peer.store.MetadataWorkUsedForTesting(); after != before {
		t.Fatalf("retained work before=%d after=%d", before, after)
	}
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, base.ID); err != nil || head.Receipt != "" {
		t.Fatalf("checkpoint pending=%v err=%v", head.Receipt != "", err)
	}
}

func TestSyncChangesCompactProjectPeople(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	ws := f.data.Workspace
	const id = "sync-people"
	ctx := t.Context()
	err := writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(ctx, f.data.Viewer)), ws.URLKey, "test.sync_people", id, nil, func(data *domain.Bootstrap) error {
		for _, user := range data.Users {
			if user.ID == f.data.Viewer.ID {
				data.Projects = append(data.Projects, domain.Project{ID: id, Name: "People", TeamIDs: []string{f.data.Teams[0].ID}, MemberIDs: []string{user.ID}, Lead: &user, Creator: &user})
				return nil
			}
		}
		return errors.New("missing directory entry")
	})
	if err != nil {
		t.Fatal(err)
	}
	compactFrameProjects(t, writer, ws.URLKey, ws.ID)
	p := syncChangesPeer(t, f, config, "")
	start := p.head(t)
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+id, map[string]string{"summary": "Updated"}, ws.URLKey, http.StatusOK)
	_, epoch, err := writer.RealtimeSourceVersionAndEpoch(ctx, ws.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	want, _, _, proof, err := p.peer.store.ReadLiveProjectEvent(ctx, ws.URLKey, ws.ID, epoch, id)
	if err != nil || !strings.Contains(proof, "@users=") || want.Lead == nil || want.Creator == nil {
		t.Fatalf("expected a compact project with directory references: %v", err)
	}
	// The first page on this peer and its private cache must project the row.
	page := decodeRecorder[syncV2ChangesResponse](t, p.read(t, f.admin, "", "after="+start, 1, nil), http.StatusOK)
	if page.ResyncRequired || page.Next != p.head(t) || len(page.Transactions) != 1 || len(page.Transactions[0].Upserts) != 1 {
		t.Fatal("expected one project upsert through the new head")
	}
	var got domain.Project
	if err := json.Unmarshal(page.Transactions[0].Upserts[0].Data, &got); err != nil || got.ID != id ||
		got.Lead == nil || got.Lead.ID != want.Lead.ID || got.Lead.DisplayName != want.Lead.DisplayName ||
		got.Creator == nil || got.Creator.ID != want.Creator.ID || got.Creator.DisplayName != want.Creator.DisplayName {
		t.Fatalf("project summary did not carry both people: %v", err)
	}
}

func TestSyncChangesSnapshotBudgetCursor(t *testing.T) {
	p := newSyncChangesPair(t)
	ws := p.data.Workspace.URLKey
	start := p.head(t)
	add := func() string {
		id := idgen.New("sync-project-")
		if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.sync_changes", "", nil, func(data *domain.Bootstrap) error {
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{p.data.Teams[0].ID}})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	add()
	first := p.head(t)
	lastID := add()
	end := p.head(t)
	p.refuseRefresh(t)
	read := func(after string) syncV2ChangesResponse {
		t.Helper()
		return decodeRecorder[syncV2ChangesResponse](t, p.read(t, p.admin, "", "limit=1&after="+after, 1, nil), http.StatusOK)
	}
	normal := p.peer.realtime.budget
	busy := &realtimeBudget{limit: 1 << 20}
	p.peer.realtime.budget = busy
	one := read(start)
	p.peer.realtime.budget = normal
	if busy.changed != nil || one.Next != first || !one.HasMore || one.ResyncRequired || len(one.Transactions) != 1 ||
		one.Transactions[0].Seq != first || len(one.Transactions[0].Upserts) != 0 || !slices.Equal(one.Transactions[0].Invalidations, []string{"projects"}) {
		t.Fatalf("expected a single invalidation without waiting, page=%+v", one)
	}
	two := read(one.Next)
	if two.Next != end || two.HasMore || two.ResyncRequired || len(two.Transactions) != 1 || two.Transactions[0].Seq != end ||
		two.Transactions[0].TxID == one.Transactions[0].TxID || len(two.Transactions[0].Upserts) != 1 || two.Transactions[0].Upserts[0].Key.ID != lastID {
		t.Fatal("expected exactly the second transaction")
	}
	if empty := read(two.Next); empty.Next != end || len(empty.Transactions) != 0 || empty.HasMore || empty.ResyncRequired {
		t.Fatal("expected an empty page at the head")
	}
}

func TestSyncChangesSnapshotCachePinnedFill(t *testing.T) {
	p := newSyncChangesPair(t)
	ws := p.data.Workspace.URLKey
	read, err := p.peer.store.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	ctx, access, err := p.peer.store.ResolveSyncChangesAccess(read.Context(), ws, p.data.Viewer.ID, nil)
	if err != nil || access.PermissionFingerprint() == "" {
		t.Fatalf("expected cacheable access: %v", err)
	}
	ctx = context.WithValue(ctx, issueReadSnapshotKey{}, &issueReadAttempt{})
	// Keep the follower's context observation local to cache arbitration.
	s := &server{coordinator: p.peer.coordinator}
	page := store.CommittedPage{Head: "1", Next: "1", AuthzEpoch: access.AuthzEpoch}
	stop := errors.New("projection reached")
	_, err = s.sharedSyncPage(ctx, access, page, "0", 1, nil, func(context.Context) (syncV2ChangesResponse, error) {
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		observed := &reloadWaitContext{Context: child, waiting: make(chan struct{})}
		go func() {
			select {
			case <-observed.waiting:
				cancel()
			case <-child.Done():
			}
		}()
		return s.sharedSyncPage(observed, access, page, "0", 1, nil, func(context.Context) (syncV2ChangesResponse, error) {
			return syncV2ChangesResponse{}, stop
		})
	})
	if !errors.Is(err, stop) {
		t.Fatalf("pinned projection joined another fill: %v", err)
	}
}
