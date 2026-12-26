package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgconn"
)

func documentDetailPeer(t *testing.T, config store.DatabaseConfig, workspace string) *server {
	t.Helper()
	config.MaxOpenConns = 1
	return documentDetailPeerWithPool(t, config, workspace)
}

func documentDetailPeerWithPool(t *testing.T, config store.DatabaseConfig, workspace string) *server {
	t.Helper()
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: workspace, ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir(), realtime: newRealtimeHub()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{})
	t.Cleanup(func() { close(blocked) })
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: blocked}}
	peer.workspaceVersions.mu.Unlock()
	return peer
}

func documentDetailPeerProbe(query string) bool {
	if !strings.Contains(query, "domain_event_sequencing") || !strings.Contains(query, "workspace_record_journal_heads") {
		return false
	}
	// Folding a checkpoint commits an event. The PostgreSQL numbering
	// statement writes both tables, but never reads the peer revision.
	return !(strings.HasPrefix(strings.TrimSpace(query), "WITH queued AS MATERIALIZED (") &&
		strings.Contains(query, "INSERT INTO workspace_record_journal_heads") &&
		strings.Contains(query, "DELETE FROM domain_event_sequencing") &&
		!strings.Contains(query, "workspace_cache_revisions"))
}

func TestDocumentDetailPeerProbe(t *testing.T) {
	probe := "SELECT EXISTS(SELECT 1 FROM domain_event_sequencing) FROM workspace_states LEFT JOIN workspace_record_journal_heads"
	number := "WITH queued AS MATERIALIZED (...) INSERT INTO workspace_record_journal_heads ... DELETE FROM domain_event_sequencing"
	if !documentDetailPeerProbe(probe) || documentDetailPeerProbe(number) || !documentDetailPeerProbe(number+" FROM workspace_cache_revisions") {
		t.Fatal("peer state reads must remain visible across checkpoint numbering")
	}
}

func requestDocumentDetail(t *testing.T, peer *server, workspace, path string, client *http.Client, bearer string, attempts int, afterAuth func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	dispatched, probes := 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/documents/{id}", func(w http.ResponseWriter, r *http.Request) {
		dispatched++
		if _, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !ok {
			t.Fatal("missing authorization snapshot")
		}
		if dispatched == 1 && afterAuth != nil {
			afterAuth(r)
		}
		peer.getDocument(w, r)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if documentDetailPeerProbe(query) {
			probes++
		}
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	req.Header.Set("X-Workspace-Key", workspace)
	if client != nil {
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
	if dispatched != attempts || probes != 0 {
		t.Fatalf("status %d dispatches %d want %d peer probes %d want 0", w.Code, dispatched, attempts, probes)
	}
	return w
}

func TestDocumentDetailDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	guest, user := resourceAccessScaleJoin(t, f, "Detail guest", idgen.New("detail-")+"@example.test", "guest", team)
	token := authRequest[struct {
		Key    domain.APIKey
		Secret string
	}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{
		"name": "Document detail reader", "scopes": []string{"read"}, "teamIds": []string{team},
	}, workspace, http.StatusCreated)
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), f.data.Viewer)
	const doc = "detail-current"
	const granted = "detail-granted"
	write := func(body string) {
		t.Helper()
		if err := writer.MutateWorkspace(ctx, workspace, "test.document_detail_seed", doc, nil, func(data *domain.Bootstrap) error {
			data.Documents = []domain.Document{
				// Store the owner grant up front so saving the body leaves the access epoch alone.
				{ID: doc, SlugID: "detail-now", PreviousSlugIDs: []string{"detail-before"}, Title: "Notes", Creator: data.Viewer, TeamIDs: []string{team},
					Permissions: []domain.DocumentPermission{{ID: "detail-owner", DocumentID: doc, SubjectType: "user", SubjectID: data.Viewer.ID, Role: "owner"}},
					Content:     body, Attachments: []domain.Attachment{{ID: "attachment", Title: body, Creator: data.Viewer}}},
				{ID: granted, Creator: data.Viewer, Title: "Private", Restricted: true, Content: "grant only", Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: user.ID, Role: "viewer"}}},
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	write("installed")
	peer := documentDetailPeer(t, config, workspace)
	write("in snapshot")
	if err := peer.store.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
		t.Fatal(err)
	}
	base := f.host.URL + "/api/documents/"
	get := func(ref string, client *http.Client, attempts int, during func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		return requestDocumentDetail(t, peer, workspace, base+ref, client, token.Secret, attempts, during)
	}
	check := func(w *httptest.ResponseRecorder, body string) {
		t.Helper()
		got := decodeRecorder[domain.Document](t, w, http.StatusOK)
		if got.ID != doc || got.Content != body || len(got.Attachments) != 1 || got.Attachments[0].Title != body {
			t.Fatal("body and attachment did not match the authorized version")
		}
	}
	check(get("detail-before", guest, 1, func(*http.Request) {
		// A body-only edit must not alter the already authorized snapshot.
		authRequest[domain.Document](t, f.admin, http.MethodPatch, base+doc, map[string]any{"content": "edited"}, workspace, http.StatusOK)
	}), "in snapshot")
	got := decodeRecorder[domain.Document](t, get(doc+"?history=summary", nil, 1, nil), http.StatusOK)
	if got.Content != "edited" {
		t.Fatal("team credential missed the committed edit")
	}
	if w := get(granted, nil, 1, nil); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "grant only") {
		t.Fatalf("outside credential team scope: %d", w.Code)
	}
	denied := get(granted, guest, 2, func(*http.Request) {
		authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, base+granted+"/permissions", map[string]any{"permissions": []map[string]string{}}, workspace, http.StatusOK)
	})
	if denied.Code != http.StatusNotFound || strings.Contains(denied.Body.String(), "grant only") {
		t.Fatalf("revoked grant: %d", denied.Code)
	}
	denied = get(doc, guest, 1, func(r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
	})
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), "edited") {
		t.Fatalf("revoked session: %d", denied.Code)
	}
	authRequest[any](t, f.admin, http.MethodDelete, base+doc, nil, workspace, http.StatusNoContent)
	deleted := decodeRecorder[domain.Document](t, get(doc, f.admin, 1, nil), http.StatusOK)
	if deleted.ID != doc || deleted.DeletedAt == nil {
		t.Fatal("admin did not see the deleted version")
	}
	if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
		t.Fatalf("unexpected peer install current=%t err=%v", state.Current, err)
	}
}

func TestDocumentDetailSnapshotCheckpoint(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	base, receipt := f.seed(t, "Read detail checkpoint")
	peer := documentDetailPeer(t, f.db.config, f.db.key)
	before := peer.store.MetadataWorkUsedForTesting()
	head, err := peer.store.DocumentCheckpoint(t.Context(), f.db.key, base.ID)
	if err != nil || head.Receipt != receipt.Receipt {
		t.Fatal("missing checkpoint", err)
	}
	stale := checkpointBaseForDocument(head, &base)
	stale.key.contentVersion++
	if err := peer.foldDocumentCheckpointAt(t.Context(), head, &stale); !errors.Is(err, store.ErrDocumentCheckpointConflict) {
		t.Fatalf("old base accepted: %v", err)
	}
	get := func(query string) *httptest.ResponseRecorder {
		return requestDocumentDetail(t, peer, f.db.key, f.path(base.ID)+query, f.owner, "", 1, nil)
	}
	editor := decodeRecorder[scaleDocumentSnapshot](t, get("?history=summary&checkpoint=latest"), http.StatusOK)
	if editor.Content != checkpointHTTPBase+" first" || editor.CheckpointReceipt != receipt.Receipt || editor.AuthzEpoch == "" || editor.RecordRevision == "" {
		t.Fatal("editor log and authorization version did not agree")
	}
	full := decodeRecorder[domain.Document](t, get(""), http.StatusOK)
	if full.Content != editor.Content {
		t.Fatal("folded detail did not match the editor")
	}
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, base.ID); err != nil || head.Receipt != "" {
		t.Fatalf("checkpoint pending=%t err=%v", head.Receipt != "", err)
	}
	peer.documentSnapshots.releaseIdle(time.Now().Add(2 * time.Minute))
	if after := peer.store.MetadataWorkUsedForTesting(); after != before {
		t.Fatalf("retained work before=%d after=%d", before, after)
	}
}

func TestDocumentCheckpointWaiterBase(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc, _ := f.seed(t, "Waiting reader")
	peer := documentDetailPeer(t, f.db.config, f.db.key)
	head, err := peer.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
	if err != nil || head.Receipt == "" {
		t.Fatal("missing checkpoint", err)
	}
	base := checkpointBaseForDocument(head, &doc)
	wait := func(shared error, pinned documentCheckpointBase) error {
		return waitForDocumentFold(t, peer, head, pinned, documentFold{receipt: head.Receipt, err: shared})
	}
	stale := base
	stale.key.contentVersion++
	for _, shared := range []error{nil, store.ErrDatabaseWriteBusy, store.PreWriteDatabaseError(context.DeadlineExceeded), store.ErrCommitOutcomeUnknown} {
		if err := wait(shared, stale); err != shared {
			t.Fatalf("shared result %v, want %v", err, shared)
		}
	}
	for _, shared := range []error{store.ErrResourceAccessChanged, context.Canceled, context.DeadlineExceeded, errConflict,
		errors.Join(store.ErrDatabaseWriteBusy, store.ErrDocumentCheckpointConflict),
		errors.Join(context.Canceled, &pgconn.PgError{Code: "57014"})} {
		if err := wait(shared, stale); !errors.Is(err, store.ErrDocumentCheckpointConflict) || errors.Is(err, store.ErrDatabaseWriteBusy) {
			t.Errorf("waiter did not check its own base after %v: %v", shared, err)
		}
	}
	if err := wait(store.ErrDocumentCheckpointConflict, base); err != nil {
		t.Fatal("current base refused", err)
	}
	if current, err := peer.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || current.Receipt != "" {
		t.Fatal("checkpoint still pending", err)
	}
}

func waitForDocumentFold(t *testing.T, peer *server, head store.DocumentCheckpoint, pinned documentCheckpointBase, active documentFold) error {
	key := head.Workspace + "\x00" + head.DocumentID
	active.done = make(chan struct{})
	peer.documentFolds.Store(key, &active)
	ctx := &reloadWaitContext{Context: t.Context(), waiting: make(chan struct{})}
	go func() {
		<-ctx.waiting
		peer.documentFolds.Delete(key)
		close(active.done)
	}()
	return peer.foldDocumentCheckpointAt(ctx, head, &pinned)
}

func TestDocumentCheckpointWaiterReceipt(t *testing.T) {
	for _, mode := range []string{"new receipt", "canceled query"} {
		t.Run(mode, func(t *testing.T) {
			f := newCheckpointHTTPFixture(t)
			doc, _ := f.seed(t, "Waiting editor")
			peer := documentDetailPeer(t, f.db.config, f.db.key)
			head, err := peer.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
			if err != nil || head.Receipt == "" {
				t.Fatal("missing checkpoint", err)
			}
			// Capture the actual leader and replay its completion after the waiter joins.
			key := head.Workspace + "\x00" + head.DocumentID
			var leader *documentFold
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = store.WithSQLStatementObserver(ctx, func(string) {
				if leader == nil {
					active, _ := peer.documentFolds.Load(key)
					leader = active.(*documentFold)
					if mode == "canceled query" {
						cancel()
					}
				}
			})
			base := checkpointBaseForDocument(head, &doc)
			err = peer.foldDocumentCheckpointAt(ctx, head, &base)
			if leader == nil {
				t.Fatal("missing leader")
			}
			if mode == "canceled query" {
				if err == nil || ctx.Err() != context.Canceled {
					t.Fatal("expected cancellation during the fold")
				}
				for _, failure := range []error{store.ErrCommitOutcomeUnknown, store.ErrDatabaseUnavailable, &pgconn.PgError{Code: "08006"}} {
					leader.err = failure
					if got := waitForDocumentFold(t, peer, head, base, *leader); got != failure {
						t.Fatalf("shared failure %v, want %v", got, failure)
					}
				}
				// A canceled query can return only the driver's SQLSTATE.
				leader.err = &pgconn.PgError{Code: "57014"}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				doc = authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(doc.ID), nil, f.db.key, http.StatusOK)
				f.patch(t, f.owner, doc, f.second, http.StatusAccepted)
				next, err := peer.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
				if err != nil || next.Receipt == "" || next.Receipt == head.Receipt {
					t.Fatal("missing second receipt", err)
				}
				head = next
				base = checkpointBaseForDocument(head, &doc)
			}
			if err := waitForDocumentFold(t, peer, head, base, *leader); err != nil {
				t.Fatal("waiter failed", err)
			}
			if current, err := peer.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || current.Receipt != "" {
				t.Fatal("waiter's checkpoint still pending", err)
			}
		})
	}
}

// A live change after authorization still requires a new delivery decision.
func TestKeptDocumentDelivery(t *testing.T) {
	t.Run("single-connection", func(t *testing.T) { checkKeptDocumentDelivery(t, false) })
	// A concurrent SQL reload uses the fixture pool while the first
	// connection still holds the original request's repeatable snapshot.
	t.Run("swap", func(t *testing.T) { checkKeptDocumentDelivery(t, true) })
}

func checkKeptDocumentDelivery(t *testing.T, swap bool) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	guest, user := resourceAccessScaleJoin(t, f, "Detail guest", idgen.New("detail-")+"@example.test", "guest", team)
	const id = "detail-private"
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), f.data.Viewer)
	if err := writer.MutateWorkspace(ctx, ws, "test.document_detail_seed", id, nil, func(data *domain.Bootstrap) error {
		data.Documents = []domain.Document{{ID: id, Creator: data.Viewer, Title: "Private", Restricted: true, Content: "grant only", Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: user.ID, Role: "viewer"}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	newPeer := documentDetailPeer
	if swap {
		newPeer = documentDetailPeerWithPool
	}
	peer := newPeer(t, config, ws)
	reload := func() int64 {
		t.Helper()
		if err := peer.store.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		state, err := peer.store.WorkspacePeerState(t.Context(), ws)
		if err != nil || !state.Current || state.InstalledRevision < 0 {
			t.Fatalf("peer not current after reload: revision=%d err=%v", state.InstalledRevision, err)
		}
		return state.InstalledRevision
	}
	path := f.host.URL + "/api/documents/" + id
	for _, remove := range []bool{false, true} {
		before := reload()
		selected, recovered := false, 0
		client := guest
		if remove {
			client = f.admin
		}
		answer := requestDocumentDetail(t, peer, ws, path, client, "", 2, func(r *http.Request) {
			attempt := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
			if !attempt.collections.DocumentDetail {
				t.Fatal("document snapshot not requested")
			}
			if remove {
				authRequest[any](t, f.admin, http.MethodDelete, path, nil, ws, http.StatusNoContent)
			} else {
				authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, path+"/permissions", map[string]any{"permissions": []map[string]string{}}, ws, http.StatusOK)
			}
			if !swap {
				return
			}
			if after := reload(); after <= before {
				t.Fatalf("peer revision %d -> %d", before, after)
			}
			// Observe only selection on the first transaction. End restores
			// the live context for the credential check and the second dispatch.
			*r = *r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
				if documentDetailPeerProbe(q) {
					t.Error("unexpected peer probe during selection")
				}
				if strings.Contains(q, "FROM workspace_metadata_records") || strings.Contains(q, "FROM workspace_cache_revisions") {
					recovered++
				}
				if strings.Contains(q, "FROM team_default_favorites") {
					selected = true
				}
			}))
		})
		if swap && (!selected || recovered != 0) {
			t.Fatalf("first attempt selected=%t recovery statements=%d", selected, recovered)
		}
		if remove {
			got := decodeRecorder[domain.Document](t, answer, http.StatusOK)
			if got.ID != id || got.DeletedAt == nil {
				t.Fatal("missing deleted state")
			}
		} else if answer.Code != http.StatusNotFound || strings.Contains(answer.Body.String(), "grant only") {
			t.Fatalf("permission status %d", answer.Code)
		}
	}
}
