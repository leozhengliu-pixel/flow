package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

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
