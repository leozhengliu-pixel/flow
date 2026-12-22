package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// This regression runs on the pre-routing tree too. A blocked peer install
// makes any attempt to wait for freshness fail before reaching the handler.
func TestDocumentListDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	workspace := f.data.Workspace.URLKey
	public, private := f.data.Teams[0].ID, idgen.New("document-private-")
	guest, user := resourceAccessScaleJoin(t, f, "Directory guest", idgen.New("directory-")+"@example.test", "guest", public)
	key := authRequest[struct {
		Key    domain.APIKey
		Secret string
	}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{
		"name": "Document reader", "scopes": []string{"read"}, "teamIds": []string{public},
	}, workspace, http.StatusCreated)
	at := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), f.data.Viewer)
	if err := writer.MutateWorkspace(ctx, workspace, "test.document_directory", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: private, Key: "HID", Name: "Private", Private: true})
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		data.Projects = append(data.Projects, domain.Project{ID: "hidden-project", Name: "Private project", TeamIDs: []string{private}})
		data.Documents = []domain.Document{
			{ID: "orchard", Title: "Orchard", Content: "pear harvest" + strings.Repeat("x", 64<<10), Creator: data.Viewer, TeamIDs: []string{public}, CreatedAt: at, UpdatedAt: at},
			{ID: "closed", Title: "Closed", Content: "private body", Creator: data.Viewer, TeamIDs: []string{private}, CreatedAt: at, UpdatedAt: at},
			{ID: "linked", Title: "Linked", Content: "inherited private body", Creator: data.Viewer, ProjectIDs: []string{"hidden-project"}, InheritedTeamIDs: []string{private}, CreatedAt: at, UpdatedAt: at},
			{ID: "shared", Title: "Shared", Content: "explicit guest grant", Creator: data.Viewer, Restricted: true, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: user.ID, Role: "viewer"}}, CreatedAt: at, UpdatedAt: at},
			{ID: "archived", Title: "Archived", Content: "archive", Creator: data.Viewer, TeamIDs: []string{public}, ArchivedAt: &at, CreatedAt: at, UpdatedAt: at},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: workspace, ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)
	call := func(client *http.Client, token, query string, attempts int, afterAuth func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		mux := http.NewServeMux()
		dispatched, probes := 0, 0
		mux.HandleFunc("GET /api/documents", func(w http.ResponseWriter, r *http.Request) {
			dispatched++
			if afterAuth != nil && dispatched == 1 {
				afterAuth(r)
			}
			connectionOr(peer.listDocuments, peer.listDocumentsConnection)(w, r)
		})
		requestCtx := store.WithSQLStatementObserver(t.Context(), func(sql string) {
			if strings.Contains(sql, "domain_event_sequencing") && strings.Contains(sql, "workspace_record_journal_heads") {
				probes++
			}
		})
		req := httptest.NewRequestWithContext(requestCtx, http.MethodGet, f.host.URL+"/api/documents"+query, nil)
		req.Header.Set("X-Workspace-Key", workspace)
		if client != nil {
			for _, cookie := range client.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		if dispatched != attempts || probes != 0 {
			t.Fatalf("query %q: status %d, dispatches %d (want %d), peer probes %d (want zero)", query, w.Code, dispatched, attempts, probes)
		}
		return w
	}
	has := func(items []domain.Document, id string) bool {
		return slices.ContainsFunc(items, func(d domain.Document) bool { return d.ID == id })
	}
	checkGuest := func(items []domain.Document, grant bool) {
		t.Helper()
		if !has(items, "orchard") || has(items, "closed") || has(items, "linked") || has(items, "archived") || has(items, "shared") != grant {
			t.Fatal("directory disagrees with the guest's team, inherited access or explicit grant")
		}
	}
	// Commit after the other process loaded its document directory.
	committed := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{
		"title": "Orchard delivery", "content": "pear shipment", "teamIds": []string{public},
	}, workspace, http.StatusCreated)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{})
	defer close(blocked)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: blocked}}
	peer.workspaceVersions.mu.Unlock()
	behind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("expected peer lag: current=%t err=%v", state.Current, err)
		}
	}
	behind()
	plain := func(query string) []domain.Document {
		t.Helper()
		return decodeRecorder[[]domain.Document](t, call(guest, "", query, 1, nil), http.StatusOK)
	}
	items := plain("")
	checkGuest(items, true)
	if !has(items, committed.ID) {
		t.Fatal("missing peer commit")
	}
	if found := plain("?q=pear&teamId=" + url.QueryEscape(public)); len(found) != 2 || !has(found, committed.ID) || !has(found, "orchard") {
		t.Fatal("body search or team filter lost an authorized document")
	}
	if found := plain("?archived=true"); len(found) != 1 || found[0].ID != "archived" {
		t.Fatal("wrong archived directory")
	}
	page := func(query string) connection[domain.Document] {
		t.Helper()
		return decodeRecorder[connection[domain.Document]](t, call(guest, "", query, 1, nil), http.StatusOK)
	}
	checkGuest(page("?connection=true").Nodes, true)
	first := page("?first=1&orderBy=updatedAt&query=orchard")
	if len(first.Nodes) != 1 || first.Nodes[0].ID != committed.ID || !first.PageInfo.HasNextPage || first.PageInfo.EndCursor == nil {
		t.Fatal("wrong searchable first page")
	}
	second := page("?connection=1&limit=1&query=orchard&orderBy=updatedAt&cursor=" + url.QueryEscape(*first.PageInfo.EndCursor))
	if len(second.Nodes) != 1 || second.Nodes[0].ID != "orchard" || second.PageInfo.HasNextPage || !second.PageInfo.HasPreviousPage || second.PageInfo.StartCursor == nil {
		t.Fatal("wrong page after cursor")
	}
	after := page("?first=1&query=orchard&orderBy=updatedAt&after=" + url.QueryEscape(*first.PageInfo.EndCursor))
	if len(after.Nodes) != 1 || after.Nodes[0].ID != second.Nodes[0].ID {
		t.Fatal("after and cursor aliases disagree")
	}
	back := page("?last=1&query=orchard&orderBy=updatedAt&before=" + url.QueryEscape(*second.PageInfo.StartCursor))
	if len(back.Nodes) != 1 || back.Nodes[0].ID != committed.ID {
		t.Fatal("wrong reverse page")
	}
	filtered := page("?first=1&includeArchived=true&filter=" + url.QueryEscape(`{"title":{"eq":"Archived"}}`))
	if len(filtered.Nodes) != 1 || filtered.Nodes[0].ID != "archived" {
		t.Fatal("archived connection filter did not match")
	}
	if bad := call(guest, "", "?first=1&after=not-a-cursor", 1, nil); bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status %d", bad.Code)
	}

	// A body edit leaves policy unchanged. The page and search candidates
	// must come from the snapshot in which the middleware authorized it.
	during := decodeRecorder[connection[domain.Document]](t, call(guest, "", "?first=1&query=shipment", 1, func(*http.Request) {
		authRequest[domain.Document](t, f.admin, http.MethodPatch, f.host.URL+"/api/documents/"+committed.ID, map[string]any{"content": "delivery arrived"}, workspace, http.StatusOK)
	}), http.StatusOK)
	if len(during.Nodes) != 1 || during.Nodes[0].Content != "pear shipment" || len(page("?first=1&query=shipment").Nodes) != 0 {
		t.Fatal("search and output crossed a document edit")
	}

	// Revoke an explicit grant after its body has been encoded. The retry
	// must discard the first response and repeat the full authorization.
	defer func() { documentListEncodedHook = nil }()
	documentListEncodedHook = func() {
		documentListEncodedHook = nil
		authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/shared/permissions", map[string]any{"permissions": []map[string]string{}}, workspace, http.StatusOK)
	}
	retried := decodeRecorder[[]domain.Document](t, call(guest, "", "?q=explicit", 2, nil), http.StatusOK)
	if len(retried) != 0 {
		t.Fatal("delivered a revoked grant")
	}
	checkGuest(page("?first=50").Nodes, false)
	behind()
	for _, query := range []string{"", "?first=50"} {
		w := call(nil, key.Secret, query, 1, nil)
		var scoped []domain.Document
		if query == "" {
			scoped = decodeRecorder[[]domain.Document](t, w, http.StatusOK)
		} else {
			scoped = decodeRecorder[connection[domain.Document]](t, w, http.StatusOK).Nodes
		}
		if !has(scoped, committed.ID) || !has(scoped, "orchard") || has(scoped, "shared") || has(scoped, "closed") || has(scoped, "linked") {
			t.Fatal("selected key exceeded or lost its team scope")
		}
	}
	denied := call(nil, key.Secret, "?first=1", 1, func(*http.Request) {
		authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/api-keys/"+key.Key.ID, nil, workspace, http.StatusNoContent)
	})
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), "Orchard") {
		t.Fatalf("revoked key response status %d", denied.Code)
	}
	// The spool has no disk space. Even a body larger than the encoder's
	// buffer must not reach the socket before the credential check.
	denied = call(guest, "", "?q=harvest", 1, func(r *http.Request) {
		t.Setenv("FLOW_RECORD_SPOOL_MAX_BYTES", "0")
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		documentListEncodedHook = func() {
			documentListEncodedHook = nil
			if err := writer.Logout(t.Context(), cookie.Value); err != nil {
				t.Fatal(err)
			}
		}
	})
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), "Orchard") {
		t.Fatalf("revoked session response status %d", denied.Code)
	}
}

// A checkpoint can write. End the first transaction before folding and
// deliver only from a new, authorized snapshot, even on a one-slot pool.
func TestDocumentListSnapshotCheckpoint(t *testing.T) {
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
	mux.HandleFunc("GET /api/documents", func(w http.ResponseWriter, r *http.Request) {
		dispatched++
		if _, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !ok || r.Context().Value(checkpointReadAttemptKey{}) == nil {
			t.Fatal("missing reauthorized snapshot")
		}
		peer.listDocuments(w, r)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.address+"/api/documents", nil)
	req.Header.Set("X-Workspace-Key", f.db.key)
	for _, cookie := range f.owner.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
	if w.Code != http.StatusOK || dispatched != 1 {
		t.Fatalf("status=%d dispatched=%d", w.Code, dispatched)
	}
	// This test peer has no background sweeper. Expire only the cache
	// reference installed during checkpoint folding before checking leases.
	peer.documentSnapshots.releaseIdle(time.Now().Add(2 * time.Minute))
	if after := peer.store.MetadataWorkUsedForTesting(); after != before {
		t.Fatalf("retained work before=%d after=%d", before, after)
	}
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, base.ID); err != nil || head.Receipt != "" {
		t.Fatalf("checkpoint pending=%v err=%v", head.Receipt != "", err)
	}
}
