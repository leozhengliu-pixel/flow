package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"flow/api/internal/domain"
)

// Without sign-in, the server deletes a label of a workspace whose default
// person is no member of it, as it did before the deletion read SQL roles.
func TestLabelDeletionWithoutSignInOutsideDefaultMembership(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			if _, status, err := repo.WorkspaceRole(t.Context(), f.data.Workspace.ID, repo.DefaultViewer().ID); err == nil && status == "active" {
				t.Fatal("fixture needs a workspace without the default person")
			}
			label := authRequest[domain.IssueLabel](t, f.admin, http.MethodPost, f.host.URL+"/api/labels",
				map[string]any{"name": "Unsigned delete"}, ws, http.StatusCreated)
			handler := newTestHandler(t, &server{store: repo, uploadPath: t.TempDir(), authDisabled: true})
			r := httptest.NewRequest(http.MethodDelete, "/api/labels/"+label.ID, nil)
			r.Header.Set("X-Workspace-Key", ws)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent {
				t.Fatalf("delete without sign-in: status %d %s", w.Code, w.Body)
			}
			authRequest[any](t, f.admin, http.MethodGet, f.host.URL+"/api/issue-labels/"+label.ID, nil, ws, http.StatusNotFound)
		})
	}
}
