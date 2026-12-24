package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
)

func TestDocumentInlineStandaloneSave(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	ws := f.data.Workspace.URLKey
	d := newDocumentSaves(t, f.admin, f.host, ws, f.data.Teams[0].ID)
	sign, _ := d.session(f.admin)
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.inline_documents", "", nil, func(data *domain.Bootstrap) error {
		for range 2 {
			data.Documents = append(data.Documents, domain.Document{ID: "repeated", Title: "Extra", Creator: data.Viewer})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if w := d.save(t.Context(), sign, `{"title":"Updated inline"}`); w.Code != http.StatusOK {
		t.Fatalf("inline save: %d %s", w.Code, w.Body)
	}
	if doc := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+d.path, nil, ws, 200); doc.Title != "Updated inline" {
		t.Fatal("missing inline update")
	}
}
