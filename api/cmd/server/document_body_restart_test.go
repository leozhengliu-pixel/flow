package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The policy can move while the server reads an open document's text. The save
// starts again instead of leaving that to the caller.
func TestOpenDocumentSaveWhileThePolicyMoves(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	move := f.policyMoves(t)
	id := f.document(t, map[string]any{"content": "Before", "teamIds": []string{f.public}})
	stored := f.storedDocument(t, id)
	_, seed := encodeBodyTestState(t, "Before")
	if err := f.peers.stores[0].RegisterDocumentBodyGeneration(t.Context(), f.key, id, firstNonEmpty(stored.CollaborationID, id), seed); err != nil {
		t.Fatal(err)
	}
	save := func(ctx context.Context) (int, string) {
		w := f.serve(ctx, f.admin, "", http.MethodPatch, "/api/documents/"+id, `{"content":"After"}`)
		return w.Code, w.Body.String()
	}
	statements := -1
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		switch {
		case statements < 0 && strings.Contains(query, "SELECT g.record_id,g.collaboration_id,g.seed"):
			statements = 0
		case statements >= 0:
			if statements++; statements == 2 { // The first one reads the policy's version.
				move()
			}
		}
	})
	if status, body := save(ctx); status != http.StatusOK || statements < 2 {
		t.Fatalf("after %d statements: %d %s", statements, status, body)
	}
	if after := f.storedDocument(t, id); strings.TrimSpace(after.Content) != "After" {
		t.Errorf("stored text %q", after.Content)
	}
}

// A server without a coordinator admits no write, so nothing starts its save
// again. Reading the open document's access has to outlast a move by itself.
func TestStandaloneOpenDocumentSaveWhileThePolicyMoves(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws := f.data.Workspace.URLKey
	_, other := resourceAccessScaleJoin(t, f, "Other", idgen.New("person-")+"@example.test", "member", f.data.Teams[0].ID)
	path := f.host.URL + "/api/documents"
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, path, map[string]any{"title": "Document", "content": "Before", "teamIds": []string{f.data.Teams[0].ID}}, ws, http.StatusCreated)
	_, seed := encodeBodyTestState(t, "Before")
	if err := f.repository.RegisterDocumentBodyGeneration(t.Context(), ws, doc.ID, firstNonEmpty(doc.CollaborationID, doc.ID), seed); err != nil {
		t.Fatal(err)
	}
	reading, moved := false, false
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		switch {
		case strings.Contains(query, "SELECT g.record_id,g.collaboration_id,g.seed"):
			reading = true
		case reading && !moved && strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m WHERE w.workspace_id="):
			// The live check of the access just read.
			moved = true
			if err := f.repository.UpdateMemberRole(t.Context(), f.data.Workspace.ID, other.ID, "admin"); err != nil {
				t.Error(err)
			}
		}
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, path+"/"+doc.ID, strings.NewReader(`{"content":"After"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", ws)
	r.Header.Set("Origin", f.host.URL)
	for _, cookie := range f.admin.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !moved {
		t.Fatalf("policy moved=%t: %d %s", moved, w.Code, w.Body)
	}
	if after := authRequest[domain.Document](t, f.admin, http.MethodGet, path+"/"+doc.ID, nil, ws, http.StatusOK); strings.TrimSpace(after.Content) != "After" {
		t.Errorf("stored text %q", after.Content)
	}
}
