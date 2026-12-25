package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDocumentSaveHTTPDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	peer := documentDetailPeer(t, config, ws)
	if err := peer.store.ForgetInstalledMetadataRevisionForTesting(ws); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/documents", peer.createPortfolioDocument)
	mux.HandleFunc("PATCH /api/documents/{id}", peer.updateDocument)
	handler := peer.documentRequestBodies(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
	var token string
	send := func(id, body string, status int) domain.Document {
		t.Helper()
		method, path := http.MethodPost, "/api/documents"
		if id != "" {
			method, path = http.MethodPatch, path+"/"+id
		}
		var admissionRead, bodyAge, writerAge, writerRead atomic.Bool
		var refreshed atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			// Admission reads the session once. The writer must read it
			// again even if logout removed it before it could read settings.
			if strings.HasPrefix(query, "SELECT created_at,expires_at,user_id FROM auth_sessions WHERE token_hash=?") {
				admissionRead.Store(true)
			}
			if (body == `{"content":"Body"}` || body == `{"title":"Published"}` || body == `{"title":"revoked"}`) && strings.Contains(query, "FROM auth_sessions CROSS JOIN workspace_states") {
				bodyAge.Store(true)
			}
			if bodyAge.Load() && query == "SELECT created_at FROM auth_sessions WHERE token_hash=?" {
				writerAge.Store(true)
			}
			if strings.HasPrefix(query, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
				writerRead.Store(true)
			}
			if documentDetailPeerProbe(query) {
				refreshed.Store(true)
			}
		})
		req := httptest.NewRequestWithContext(ctx, method, f.host.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
			if cookie.Name == sessionCookieName {
				token = cookie.Value
			}
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		// A current editor save checks the live age at admission and again
		// in preparation. Both paths must then lock the session.
		if w.Code != status || (!admissionRead.Load() && !writerAge.Load()) || !writerRead.Load() || refreshed.Load() {
			t.Fatalf("%s %s got %d want %d admission read=%t writer read=%t peer read=%t", method, path, w.Code, status, admissionRead.Load(), writerRead.Load(), refreshed.Load())
		}
		var doc domain.Document
		if status < 300 {
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.ID == "" {
				t.Fatalf("missing saved document: %v", err)
			}
		}
		return doc
	}
	created := send("", `{"title":"Draft","projectIds":["scope-allowed-project"]}`, http.StatusCreated)
	id := created.ID
	renamed := send(id, `{"title":"Published"}`, http.StatusOK)
	read, err := peer.store.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := read.DocumentSaveAccess(ws, f.data.Viewer.ID, id, nil)
	read.Close()
	if err != nil || len(grant.Documents) != 1 || grant.Documents[0].Version != renamed.Version {
		t.Fatalf("read edited grant: %v, records=%d", err, len(grant.Documents))
	}
	edited := send(id, `{"content":"Body"}`, http.StatusOK)
	moved := send(id, `{"teamIds":["scope-public"],"projectIds":[],"issueId":""}`, http.StatusOK)
	archived := send(id, `{"archived":true}`, http.StatusOK)
	restored := send(id, `{"archived":false}`, http.StatusOK)
	if renamed.Title != "Published" || edited.Content != "Body" || len(moved.TeamIDs) != 1 || len(moved.ProjectIDs) != 0 ||
		archived.ArchivedAt == nil || restored.ArchivedAt != nil || restored.Version != created.Version+5 ||
		restored.Content != edited.Content || restored.Title != renamed.Title {
		t.Fatal("save response lost a committed change")
	}
	defer store.SetResidentWriteBeforeCommitForTesting(func() {
		if err := writer.Logout(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	})()
	send(id, `{"title":"revoked"}`, http.StatusUnauthorized)
}

// A standalone server has no peer refresh worker. A committed edit that
// could not replace a stale copy must be visible on the very next read.
func TestDocumentSaveStandaloneReadback(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	owner := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, owner)
	ws := f.data.Workspace.URLKey
	service := &server{store: openScaleServerTestStore(t, config), uploadPath: t.TempDir(), realtime: newRealtimeHub()}
	cleanupTestServer(t, service)
	const id = "document_standalone_readback"
	err := owner.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer)), ws, "document.test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, domain.Document{ID: id, Title: "Earlier", Creator: f.data.Viewer, Version: 1})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/documents/{id}", service.updateDocument)
	handler := service.documentRequestBodies(service.withColdMetadataRouteMux(mux, service.authenticate(mux)))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/documents/"+id, strings.NewReader(`{"title":"Saved"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-Key", ws)
	for _, cookie := range f.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !service.store.WorkspaceUnpublished(ws) {
		t.Fatalf("save status=%d unpublished=%t", w.Code, service.store.WorkspaceUnpublished(ws))
	}
	if err := service.ensureCurrentWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	var title string
	err = service.store.WithColdMetadataRead(t.Context(), "server/oauth_authorized_applications.go:listAuthorizedApplications", func(_ context.Context, facade *store.SQLiteStore) error {
		data, _ := facade.WorkspaceMetadata(ws)
		for _, doc := range data.Documents {
			if doc.ID == id {
				title = doc.Title
			}
		}
		return nil
	})
	if err != nil || title != "Saved" || service.store.WorkspaceUnpublished(ws) {
		t.Fatalf("standalone read title=%q unpublished=%t err=%v", title, service.store.WorkspaceUnpublished(ws), err)
	}
}
