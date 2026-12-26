package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDocumentInlineStandaloneSave(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	ws := f.data.Workspace.URLKey
	d := newDocumentSaves(t, f.admin, f.host, ws, f.data.Teams[0].ID)
	sign, token := d.session(f.admin)
	key := withTestBearer(scaleKey(t, f, []string{"read", "write"}, []string{f.data.Teams[0].ID}))
	old := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+d.path, nil, ws, 200).SlugID
	if w := d.save(t.Context(), sign, `{"title":"Renamed"}`); w.Code != 200 || old == "" {
		t.Fatal("rename", w.Code)
	}
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.inline_documents", "", nil, func(data *domain.Bootstrap) error {
		for range 2 {
			data.Documents = append(data.Documents, domain.Document{ID: "repeated", Title: "Extra", Creator: data.Viewer})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A retry after a moved stamp no longer uses the installed copy.
	// Its SQL preparation must still recheck the session and hand off
	// before calling the edit.
	t.Run("after movement", func(t *testing.T) {
		id := strings.TrimPrefix(d.path, "/api/documents/")
		viewer := f.data.Viewer
		ctx := context.WithValue(store.ContextWithActor(t.Context(), viewer), authUserContextKey{}, viewer)
		ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{userID: viewer.ID, sessionToken: token})
		r := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+d.path, nil)
		r.Header.Set("X-Workspace-Key", ws)
		sign(r)
		title := "After movement"
		input := documentInput{Title: &title}
		request := f.service.documentSQLRequest(r, input, id, nil)
		request.InstalledCopy = false
		checked := false
		prepare := request.PrepareEditorSave
		request.PrepareEditorSave = func(ctx context.Context, data domain.Bootstrap, epoch string) error {
			checked = true
			return prepare(ctx, data, epoch)
		}
		ctx, closeOutputs := beginMetadataOutputReads(documentMutationScope(ctx, id))
		defer closeOutputs()
		err := f.repository.MutateWorkspace(store.WithDocumentUpdateWrite(ctx, request), ws, "document.updated", id, input, func(*domain.Bootstrap) error {
			t.Fatal("edit before handoff")
			return nil
		})
		if !checked || !errors.Is(err, store.ErrDocumentSaveInline) {
			t.Fatalf("session checked %v, handoff %v", checked, err)
		}
	})
	for caller, auth := range map[string]func(*http.Request){"session": sign, "key": key} {
		target := d
		target.path = "/api/documents/" + old
		if w := target.save(t.Context(), auth, `{"title":"Edited by `+caller+`"}`); w.Code != 200 {
			t.Errorf("%s previous slug: %d %s", caller, w.Code, w.Body)
		}
		target.path = "/api/documents/missing"
		if w := target.save(t.Context(), auth, `{"title":"Missing"}`); w.Code != 404 {
			t.Errorf("%s missing: %d %s", caller, w.Code, w.Body)
		}
	}
	if w := d.save(t.Context(), sign, `{"title":"Updated inline"}`); w.Code != http.StatusOK {
		t.Fatalf("inline save: %d %s", w.Code, w.Body)
	}
	if doc := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+d.path, nil, ws, 200); doc.Title != "Updated inline" {
		t.Fatal("missing inline update")
	}
}

func TestDocumentInlineLocalWrites(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	viewer := f.bootstrap(t).Viewer
	kept := f.document(t, map[string]any{"title": "Kept", "teamIds": []string{f.public}})
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	inlineCollections(t, f, db, "repeated", "documents")
	s := &server{store: f.repository, authDisabled: true, realtime: newRealtimeHub()}
	cleanupTestServer(t, s)
	for _, test := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPatch, "/api/documents/" + kept, `{"icon":"Document"}`, http.StatusOK},
		{http.MethodPost, "/api/documents", `{"title":"Local create","teamIds":["` + f.public + `"]}`, http.StatusCreated},
	} {
		ctx := context.WithValue(store.ContextWithActor(t.Context(), viewer), authUserContextKey{}, viewer)
		r := httptest.NewRequestWithContext(ctx, test.method, test.path, strings.NewReader(test.body))
		r.Header.Set("X-Workspace-Key", f.key)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r, closeReads := beginRequestResourceReads(withDocumentRequestBody(s, w, r))
		if test.method == http.MethodPatch {
			r.SetPathValue("id", kept)
		}
		if s.authorizeWorkspaceRequest(w, r, viewer) {
			if test.method == http.MethodPatch {
				s.updateDocument(w, r)
			} else {
				s.createPortfolioDocument(w, r)
			}
		}
		closeReads()
		if w.Code != test.want {
			t.Errorf("%s: %d %s", test.method, w.Code, w.Body)
		}
	}
	created := 0
	for _, doc := range f.bootstrap(t).Documents {
		if doc.Title == "Local create" {
			created++
		}
	}
	if created != 1 || f.storedDocument(t, kept).Icon != "Document" {
		t.Errorf("stored %d creates, expected one create and an icon edit", created)
	}
}

// The first create reaches the installed authorization step with a claimed
// key and no admission restart. Cancel just that read and retry the same key.
func TestDocumentInlineCreateReceipt(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	viewer := f.bootstrap(t).Viewer
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	inlineCollections(t, f, db, "repeated", "documents")
	s := &server{store: f.repository, authDisabled: true, realtime: newRealtimeHub()}
	cleanupTestServer(t, s)
	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("POST /api/documents", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			requestDocumentBody(r).installedSave = true
			ctx, cancel := context.WithCancel(r.Context())
			cancel()
			if s.authorizeInstalledWrite(w, r.WithContext(ctx)) {
				t.Fatal("authorized a canceled read")
			}
			return
		}
		s.createPortfolioDocument(w, r)
	})
	post := s.withHTTPCreateReceipts(mux, mux)
	var created string
	for i, want := range []int{503, 201, 201} {
		ctx := context.WithValue(store.ContextWithActor(t.Context(), viewer), authUserContextKey{}, viewer)
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/documents", strings.NewReader(`{"title":"Inline retry","teamIds":["`+f.public+`"]}`))
		r.Header.Set("X-Workspace-Key", f.key)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", "inline-retry")
		w := httptest.NewRecorder()
		r, closeReads := beginRequestResourceReads(withDocumentRequestBody(s, w, r))
		post.ServeHTTP(w, r)
		closeReads()
		if w.Code != want {
			t.Fatalf("attempt %d: %d %s", i, w.Code, w.Body)
		}
		if i == 1 {
			created = receiptEntityID(w.Body.Bytes())
		}
		if i == 2 && (calls != 2 || created == "" || receiptEntityID(w.Body.Bytes()) != created) {
			t.Errorf("expected replay of one create, handler calls %d", calls)
		}
	}
}
