package main

import (
	"net/http"
	"testing"
)

// An empty project is a project the caller cannot see.
func TestDocumentWithAnEmptyProject(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Project", f.public)
	id := f.document(t, map[string]any{"teamIds": []string{f.public}, "projectIds": []string{project}})
	for _, request := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/documents", `{"title":"Empty project","projectIds":[""]}`},
		{http.MethodPost, "/api/documents", `{"title":"Empty project","projectIds":["` + project + `"," "]}`},
		{http.MethodPatch, "/api/documents/" + id, `{"projectIds":[""]}`},
	} {
		if w := f.serve(t.Context(), f.admin, "", request.method, request.path, request.body); w.Code != http.StatusForbidden {
			t.Errorf("%s %s: %d %s", request.method, request.body, w.Code, w.Body)
		}
	}
	if stored := f.storedDocument(t, id); len(stored.ProjectIDs) != 1 || stored.ProjectIDs[0] != project {
		t.Errorf("stored projects %v", stored.ProjectIDs)
	}
	for _, document := range f.bootstrap(t).Documents {
		if document.Title == "Empty project" {
			t.Error("the refused document is stored")
		}
	}
	if w := f.serve(t.Context(), f.admin, "", http.MethodPatch, "/api/documents/"+id, `{"projectIds":[]}`); w.Code != http.StatusOK {
		t.Errorf("without projects: %d %s", w.Code, w.Body)
	}
}
