package main

import (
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
		var sessionReads atomic.Int32
		var refreshed atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			// Admission reads the session once. The writer must read it
			// again even if logout removed it before it could read settings.
			if strings.Contains(query, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
				sessionReads.Add(1)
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
		if w.Code != status || sessionReads.Load() < 2 || refreshed.Load() {
			t.Fatalf("%s %s got %d want %d session reads=%d peer read=%t", method, path, w.Code, status, sessionReads.Load(), refreshed.Load())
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
