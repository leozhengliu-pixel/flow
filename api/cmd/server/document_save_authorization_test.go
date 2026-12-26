package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDocumentSaveMixedInputs(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	other := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams",
		map[string]any{"name": "Other", "key": "OTH"}, "", http.StatusCreated)
	d := newDocumentSaves(t, f.admin, f.host, ws, other.ID)
	limited := scaleKey(t, f, []string{"read", "write"}, []string{team})
	app, _ := (initiativeLinkFixture{scalePlatformFixture: f, key: ws, public: team}).application(t, "read", "write")
	session, _ := d.session(f.admin)
	for _, caller := range []struct {
		name string
		sign func(*http.Request)
	}{{"team key", withTestBearer(limited)}, {"application", withTestBearer(app)}, {"session", session}} {
		t.Run(caller.name, func(t *testing.T) {
			target := d
			if caller.name != "team key" {
				target.path = "/api/documents/missing"
			}
			for _, field := range []string{`"favorite":true`, `"subscriberIds":[]`, `"templateId":"template"`, `"snapshotDelta":{}`} {
				w := target.save(t.Context(), caller.sign, `{"title":"After",`+field+"}")
				if w.Code != http.StatusForbidden {
					t.Errorf("%s answered %d, want 403", field, w.Code)
				}
				if caller.name == "application" {
					if w := d.save(t.Context(), caller.sign, `{"title":"After",`+field+"}"); w.Code != http.StatusForbidden {
						t.Errorf("%s outside application teams answered %d, want 403", field, w.Code)
					}
				}
			}
		})
	}
	if doc := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+d.path, nil, ws, http.StatusOK); doc.Title != "Before" {
		t.Errorf("stored title %q", doc.Title)
	}
}

func TestDocumentSaveWithoutAuthentication(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	s := &server{store: f.db.repo, authDisabled: true, realtime: newRealtimeHub()}
	cleanupTestServer(t, s)
	save := func(doc domain.Document, viewer domain.User, key string) int {
		t.Helper()
		ctx := context.WithValue(store.ContextWithActor(t.Context(), viewer), authUserContextKey{}, viewer)
		r := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.path(doc.ID), strings.NewReader(`{"title":"Changed"}`))
		r.Header.Set("X-Workspace-Key", key)
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", doc.ID)
		w := httptest.NewRecorder()
		r, closeReads := beginRequestResourceReads(withDocumentRequestBody(s, w, r))
		defer closeReads()
		if s.authorizeWorkspaceRequest(w, r, viewer) {
			s.updateDocument(w, r)
		}
		return w.Code
	}
	doc, receipt := f.seed(t, "Pending")
	if got := save(doc, f.db.users[0], f.db.key); got != http.StatusConflict {
		t.Errorf("pending checkpoint answered %d, want 409", got)
	}
	if head, err := s.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || head.Receipt != receipt.Receipt {
		t.Errorf("checkpoint changed: %v", err)
	}
	other := f.create(t, "Default workspace")
	if got := save(other, domain.User{ID: "local-viewer", Active: true}, ""); got != http.StatusOK {
		t.Errorf("local viewer answered %d, want 200", got)
	}
}

func TestDocumentSaveDirectoryEpoch(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	d := newDocumentSaves(t, f.admin, f.host, f.data.Workspace.URLKey, f.data.Teams[0].ID)
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	prepare := func(t *testing.T) func(string) {
		t.Helper()
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), d.workspace); err != nil {
			t.Fatal(err)
		}
		before := store.ResidentWriteStatsForTesting()["installed-copy.used"]
		return func(name string) {
			if store.ResidentWriteStatsForTesting()["installed-copy.used"] != before {
				t.Errorf("%s used the copy", name)
			}
		}
	}
	sign, _ := d.session(f.admin)
	id := f.data.Workspace.ID
	key := directoryCacheKey(f.repository, id)
	defer memberDirectories.Delete(key)
	if !f.service.memberDirectoryForWorkspace(t.Context(), id, true).loaded {
		t.Fatal("could not warm directory")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if f.service.memberDirectoryForWorkspace(ctx, id, true).loaded {
		t.Error("used cached directory without a live epoch")
	}
	t.Run("unloaded", func(t *testing.T) {
		check := prepare(t)
		epoch, err := f.repository.AuthzEpoch(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		memberDirectories.Store(key, cachedMemberDirectory{directory: memberDirectory{epoch: epoch}, loadedAt: time.Now()})
		if w := d.save(t.Context(), sign, `{"title":"SQL directory"}`); w.Code != http.StatusOK {
			t.Errorf("save answered %d, want 200", w.Code)
		}
		check("unloaded directory")
	})
	t.Run("changed", func(t *testing.T) {
		memberDirectories.Delete(key)
		check := prepare(t)
		seen, changed := false, false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "FROM workspace_metadata_records r JOIN record_versions v") {
				seen = true
			}
			if seen && !changed && strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode") {
				changed = true
				q := "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?"
				if strings.HasPrefix(config.Driver, "postgres") {
					q = strings.Replace(q, "?", "$1", 1)
				}
				if _, err := db.ExecContext(t.Context(), q, id); err != nil {
					t.Fatal(err)
				}
			}
		})
		if w := d.save(ctx, sign, `{"title":"Current directory"}`); !changed || w.Code != http.StatusOK {
			t.Errorf("changed %t, save answered %d, want 200", changed, w.Code)
		}
		check("changed directory")
	})
}

func TestDocumentCheckpointRetryFields(t *testing.T) {
	ctx := context.WithValue(t.Context(), writeAdmissionKey{}, &writeAdmission{documentID: "doc"})
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/documents/doc", nil)
	for name, input := range map[string]documentInput{
		"title": {Title: new(string)}, "content": {Content: new(string)},
		"state": {ContentState: new(string)}, "data": {ContentData: map[string]any{}},
		"delta": {SnapshotDelta: new(domain.DocumentSnapshotDelta)}, "template": {TemplateID: new(string)},
		"updates": {DocumentUpdateIDs: []string{"update"}},
	} {
		input.Icon = new(string)
		if !retryDocumentCheckpoint(r, input, store.ErrDocumentSavePendingCheckpoint) || !documentCarriesText(input) {
			t.Errorf("expected exactly one checkpoint retry for %s with icon", name)
		}
	}
}

func checkpointPatchHandler(t *testing.T, f *checkpointHTTPFixture, peer *server) func(context.Context, *http.Client, string, map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/documents/{id}", func(w http.ResponseWriter, r *http.Request) {
		if a := writeAdmissionFrom(r.Context()); a == nil || a.documentID != r.PathValue("id") {
			t.Fatal("missing document admission")
		}
		peer.updateDocument(w, r)
	})
	handler := peer.documentRequestBodies(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
	return func(ctx context.Context, client *http.Client, id string, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.path(id), strings.NewReader(string(mustJSON(t, body))))
		r.Header.Set("X-Workspace-Key", f.db.key)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range client.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
}

func TestDocumentCheckpointUnversionedBody(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc, receipt := f.seed(t, "Before")
	peer := documentDetailPeer(t, f.db.config, f.db.key)
	send := checkpointPatchHandler(t, f, peer)
	refuse := func(body map[string]any) {
		t.Helper()
		w := send(t.Context(), f.owner, doc.ID, body)
		head, err := peer.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
		if w.Code != http.StatusConflict || err != nil || head.Receipt != receipt.Receipt {
			t.Fatalf("PATCH %d, want 409 with the original checkpoint pending, unchanged=%t err=%v", w.Code, head.Receipt == receipt.Receipt, err)
		}
	}
	refuse(map[string]any{"content": checkpointHTTPBase})
	refuse(map[string]any{"title": "After", "contentData": checkpointHTTPRich(checkpointHTTPBase)})
	refuse(map[string]any{"contentState": f.state})
	if err := f.db.repo.RegisterDocumentBodyGeneration(t.Context(), f.db.key, doc.ID, firstNonEmpty(doc.CollaborationID, doc.ID), nil); err != nil {
		t.Fatal(err)
	}
	refuse(map[string]any{"content": checkpointHTTPBase})
	saved := authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(doc.ID), nil, f.db.key, http.StatusOK)
	if saved.Version != doc.Version+1 || saved.Content != checkpointHTTPBase+" first" || saved.Title != doc.Title {
		t.Fatal("expected only the checkpoint to be applied")
	}
}

func TestDocumentCheckpointMixedPatch(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	teams, err := f.db.repo.ListTeamMembersForUser(t.Context(), f.db.workspaceID, f.db.users[0].ID)
	if err != nil || len(teams) == 0 {
		t.Fatal("missing destination team", err)
	}
	mixed := map[string]any{"content": checkpointHTTPBase, "icon": "book"}
	for _, tc := range []struct {
		name   string
		body   map[string]any
		second bool
		want   int
	}{
		{"initial", mixed, false, http.StatusOK},
		{"content and icon", mixed, true, http.StatusConflict},
		{"title", map[string]any{"title": "After"}, true, http.StatusConflict},
		{"title and teams", map[string]any{"title": "After", "teamIds": []string{teams[0].TeamID}}, true, http.StatusConflict},
		{"icon", map[string]any{"icon": "book"}, true, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := f.grant(t, f.create(t, "Before"), "editor")
			f.patch(t, f.viewer, doc, f.first, http.StatusAccepted)
			peer := documentDetailPeer(t, f.db.config, f.db.key)
			send := checkpointPatchHandler(t, f, peer)
			read := func() domain.Document {
				return authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(doc.ID), nil, f.db.key, http.StatusOK)
			}
			var second string
			consumed := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.HasPrefix(q, "DELETE FROM document_checkpoints WHERE") {
					consumed = true
				}
				// The next editor preparation reads its stamp outside the fold transaction.
				if tc.second && consumed && second == "" && strings.Contains(q, "FROM workspace_states CROSS JOIN record_journal_mode") {
					base := read()
					if base.Content != checkpointHTTPBase+" first" || base.Version != doc.Version+1 {
						t.Fatal("expected the first checkpoint before the retry")
					}
					second = f.patch(t, f.viewer, base, f.second, http.StatusAccepted).Receipt
				}
			})
			w := send(ctx, f.owner, doc.ID, tc.body)
			head, err := peer.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
			if w.Code != tc.want || err != nil || tc.second && second == "" {
				t.Fatalf("PATCH %d, want %d, second staged=%t err=%v", w.Code, tc.want, second != "", err)
			}
			if tc.want == http.StatusConflict {
				conflict := decodeRecorder[struct {
					Code    string
					Current *domain.Document
				}](t, w, http.StatusConflict)
				if conflict.Code != "VERSION_CONFLICT" || conflict.Current != nil || head.Receipt != second {
					t.Fatal("expected a conflict with the second checkpoint still pending")
				}
				saved := read()
				if saved.Content != checkpointHTTPBase+" first second" || saved.Version != doc.Version+2 ||
					saved.Title != doc.Title || saved.Icon != doc.Icon || !slices.Equal(saved.TeamIDs, doc.TeamIDs) {
					t.Fatal("expected both checkpoints and no PATCH changes")
				}
				return
			}
			want, version := checkpointHTTPBase, doc.Version+2
			if tc.second {
				want, version = checkpointHTTPBase+" first second", doc.Version+3
			}
			saved := decodeRecorder[domain.Document](t, w, http.StatusOK)
			if head.Receipt != "" || saved.Content != want || saved.Icon != "book" || saved.Version != version {
				t.Fatalf("PATCH %d, content=%q icon=%q version=%d pending=%t", w.Code, saved.Content, saved.Icon, saved.Version, head.Receipt != "")
			}
		})
	}
}

func TestDocumentMetadataPendingCheckpoint(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc := f.grant(t, f.create(t, "Archive"), "viewer")
	receipt := f.patch(t, f.owner, doc, f.first, http.StatusAccepted)
	title, _ := f.seed(t, "Title")
	move, _ := f.seed(t, "Move")
	stale, _ := f.seed(t, "Versioned move")
	revoked := f.grant(t, f.create(t, "Editor"), "editor")
	pending := f.patch(t, f.owner, revoked, f.first, http.StatusAccepted)
	teams, err := f.db.repo.ListTeamMembersForUser(t.Context(), f.db.workspaceID, f.db.users[0].ID)
	if err != nil || len(teams) == 0 {
		t.Fatal("missing destination team", err)
	}
	// The peer has one connection and a blocked refresh. A fold must run
	// after the editor releases its transaction and use the authorized base.
	peer := documentDetailPeer(t, f.db.config, f.db.key)
	send := checkpointPatchHandler(t, f, peer)
	suspended := false
	patch := func(client *http.Client, id string, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if id == revoked.ID {
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				if !suspended && strings.HasPrefix(query, "SELECT workspace_key,document_id,receipt,sequence_no") {
					suspended = true
					if err := f.db.repo.SuspendMember(t.Context(), f.db.workspaceID, f.db.users[1].ID); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
		return send(ctx, client, id, body)
	}
	archive := map[string]any{"archived": true, "icon": "book", "color": "#112233"}
	decodeRecorder[any](t, patch(f.viewer, doc.ID, archive), http.StatusForbidden)
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || head.Receipt != receipt.Receipt {
		t.Fatal("refused edit consumed the receipt", err)
	}
	renamed := decodeRecorder[domain.Document](t, patch(f.owner, title.ID, map[string]any{"title": "Text only"}), http.StatusOK)
	if renamed.Title != "Text only" || renamed.Content != checkpointHTTPBase+" first" || renamed.Version != title.Version+2 {
		t.Fatal("title did not follow the checkpoint")
	}
	saved := decodeRecorder[domain.Document](t, patch(f.owner, doc.ID, archive), http.StatusOK)
	if saved.ArchivedAt == nil || saved.Icon != "book" || saved.Color != "#112233" || saved.Content != checkpointHTTPBase+" first" || saved.Version != doc.Version+2 {
		t.Fatal("archive did not follow the checkpoint")
	}
	body := map[string]any{"teamIds": []string{teams[0].TeamID}, "title": "Moved"}
	moved := decodeRecorder[domain.Document](t, patch(f.owner, move.ID, body), http.StatusOK)
	if len(moved.TeamIDs) != 1 || moved.TeamIDs[0] != teams[0].TeamID || moved.Title != "Moved" || moved.Content != checkpointHTTPBase+" first" {
		t.Fatal("combined move and title lost a change")
	}
	body["expectedVersion"], body["content"] = stale.Version, "Replacement"
	conflict := decodeRecorder[struct{ Current domain.Document }](t, patch(f.owner, stale.ID, body), http.StatusConflict)
	if conflict.Current.Version != stale.Version+1 || conflict.Current.Content != checkpointHTTPBase+" first" || conflict.Current.Title != stale.Title {
		t.Fatal("version conflict did not return the folded document")
	}
	for _, id := range []string{doc.ID, title.ID, move.ID, stale.ID} {
		if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, id); err != nil || head.Receipt != "" {
			t.Fatal("checkpoint not consumed", err)
		}
	}
	decodeRecorder[any](t, patch(f.viewer, revoked.ID, archive), http.StatusForbidden)
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, revoked.ID); !suspended || err != nil || head.Receipt != pending.Receipt {
		t.Fatalf("suspended=%t, receipt preserved=%t, err=%v", suspended, head.Receipt == pending.Receipt, err)
	}
}

func TestDocumentInlineProjectsPendingCheckpoint(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc := f.create(t, "Before")
	fixture := initiativeLinkFixture{key: f.db.key}
	fixture.repository = f.db.repo
	inlineCollections(t, fixture, f.db.sqlDB(t), "repeated", "projects")
	receipt := f.patch(t, f.owner, doc, f.first, http.StatusAccepted)
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || head.Receipt != receipt.Receipt {
		t.Fatal("expected pending checkpoint", err)
	}
	saved := authRequest[domain.Document](t, f.owner, http.MethodPatch, f.path(doc.ID), map[string]any{"title": "After"}, f.db.key, http.StatusOK)
	if saved.Title != "After" || saved.Content != checkpointHTTPBase+" first" {
		t.Fatalf("title %q content %q", saved.Title, saved.Content)
	}
	if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || head.Receipt != "" {
		t.Fatal("checkpoint not consumed", err)
	}
}

// Each request gets one copy preparation and one decision from a SQL snapshot.
func TestDocumentSaveConfirmsRefusals(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	peer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	client, user := resourceAccessScaleJoin(t, f, "Editor", "save-editor@example.test", "admin", team)
	d := newDocumentSaves(t, f.admin, f.host, ws, team)
	session, _ := d.session(client)
	email := func(enabled bool) {
		t.Helper()
		if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.EmailAuthEnabled = enabled
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := peer.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	email(false)
	if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	limits := defaultAPIRateLimitConfig()
	limits.Budgets[apiRateSession] = apiRateBudget{Requests: 2}
	previous := f.service.apiRateLimits()
	f.service.apiRateLimiter = newAPIRateLimiter(limits, nil)
	defer func() { f.service.apiRateLimiter = previous }()

	for _, change := range []bool{false, true} {
		copies, reads := 0, 0
		changed := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM workspace_states CROSS JOIN record_journal_mode") && strings.Contains(q, "projects.live") {
				copies++
			}
			if change && copies == 1 && !changed && strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
				// Both the old and the new sign-in policy allow this editor.
				changed = true
				email(true)
				if err := peer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, user.ID, "member"); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(q, "FROM workspace_metadata_records r JOIN record_versions v") {
				reads++
			}
		})
		body, want, title := `{"title":"Stale","expectedVersion":999}`, http.StatusConflict, "Before"
		if change {
			body, want, title = `{"title":"Saved"}`, http.StatusOK, "Saved"
		}
		w := d.save(ctx, func(r *http.Request) {
			session(r)
			r.Header.Set("Idempotency-Key", title)
		}, body)
		if changed != change || copies != 1 || reads != 2 || w.Code != want || !strings.Contains(w.Body.String(), `"title":"`+title+`"`) {
			t.Errorf("changed %t, copy probes %d, document reads %d, status %d: %s", changed, copies, reads, w.Code, w.Body)
		}
	}
	if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	if w := d.save(t.Context(), session, `{"title":"Another"}`); w.Code != http.StatusTooManyRequests {
		t.Errorf("third request answered %d, want 429", w.Code)
	}
}

func TestDocumentSaveInvalidAddress(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	d := newDocumentSaves(t, f.admin, f.host, f.data.Workspace.URLKey, f.data.Teams[0].ID)
	session, _ := d.session(f.admin)
	for _, ref := range []string{"missing-document", "%FF"} {
		d.path = "/api/documents/" + ref
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			for _, arg := range args {
				if value, ok := arg.(string); ok && !utf8.ValidString(value) {
					t.Errorf("invalid text argument in %s", q)
				}
			}
		})
		w := d.save(ctx, session, `{"title":"Changed"}`)
		if w.Code != http.StatusNotFound {
			t.Errorf("ref %q returned %d", ref, w.Code)
		}
	}
}

// Move the epoch after the directory read, before the scoped actor read.
// A successful comment and a refusal both need a fresh decision.
func TestDocumentCommentEpochRetry(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	d := newDocumentSaves(t, f.admin, f.host, f.data.Workspace.URLKey, f.data.Teams[0].ID)
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	query := "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?"
	if strings.HasPrefix(config.Driver, "postgres") {
		query = strings.Replace(query, "?", "$1", 1)
	}
	for _, want := range []int{http.StatusCreated, http.StatusConflict} {
		attempts, locks := 0, 0
		ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), f.data.Viewer)
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "SELECT epoch,(SELECT generation") {
				locks++
			}
			if strings.HasPrefix(q, "SELECT role,status") && strings.Contains(q, " FROM workspace_memberships WHERE workspace_id=") {
				attempts++
				if attempts == 1 {
					if _, err := db.ExecContext(t.Context(), query, f.data.Workspace.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, d.path+"/comments", strings.NewReader(`{"body":"Comment","anchorId":"one"}`))
		r.SetPathValue("id", strings.TrimPrefix(d.path, "/api/documents/"))
		r.Header.Set("X-Workspace-Key", d.workspace)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.service.createDocumentComment(w, r)
		if w.Code != want || attempts != 2 || want == http.StatusCreated && locks == 0 {
			t.Fatalf("comment HTTP %d, want %d, actor reads=%d epoch locks=%d", w.Code, want, attempts, locks)
		}
	}
}

func TestDocumentMetadataLateCheckpoint(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc := f.create(t, "Before")
	peer := documentDetailPeer(t, f.db.config, f.db.key)
	// The fold uses the store's coordinator to catch up before its callback.
	// Keep the server's background refresh blocked throughout the edit.
	peer.store.SetWorkspaceCoordinator(peer.coordinator)
	mux := http.NewServeMux()
	changed := false
	mux.HandleFunc("PATCH /api/documents/{id}", func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
			// The editor has checked access and read the base. A second
			// editor commits a new version and a checkpoint on that version.
			if !changed && strings.HasPrefix(q, "SELECT 1 FROM document_checkpoints WHERE") {
				changed = true
				next := authRequest[domain.Document](t, f.owner, http.MethodPatch, f.path(doc.ID), map[string]string{"title": "New base"}, f.db.key, http.StatusOK)
				f.patch(t, f.owner, next, f.first, http.StatusAccepted)
			}
		})
		peer.updateDocument(w, r.WithContext(ctx))
	})
	handler := peer.documentRequestBodies(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
	r := httptest.NewRequest(http.MethodPatch, f.path(doc.ID), strings.NewReader(`{"icon":"book"}`))
	r.Header.Set("X-Workspace-Key", f.db.key)
	r.Header.Set("Content-Type", "application/json")
	for _, cookie := range f.owner.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	saved := decodeRecorder[domain.Document](t, w, http.StatusOK)
	if !changed || saved.Icon != "book" || saved.Title != "New base" || saved.Content != checkpointHTTPBase+" first" || saved.Version != doc.Version+3 {
		t.Fatalf("changed=%t version=%d, want both saves and the checkpoint", changed, saved.Version)
	}
}
