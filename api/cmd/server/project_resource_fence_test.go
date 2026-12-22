package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestPointProjectResourceCredentialBoundary(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := apiKeyScopeFixture(t, repo)
			if !repo.SmallRecordWritesEnabled() {
				t.Fatal("bounded project writer disabled")
			}
			workspace := f.data.Workspace.URLKey
			secret, _ := apiKeyScopeCredential(t, f, "user", "selected", []string{"scope-public"}, []string{"read", "write"})
			request := func(method, path string, want int) string {
				t.Helper()
				body := ""
				if method == http.MethodPost {
					body = `{"url":"https://example.test/link"}`
				}
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+secret)
				r.Header.Set("X-Workspace-Key", workspace)
				r.Header.Set("Content-Type", "application/json")
				var rechecked bool
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
					if strings.Contains(query, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?") {
						rechecked = true
					}
				}))
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				if w.Code != want {
					t.Fatalf("%s %s: status=%d want=%d", method, path, w.Code, want)
				}
				if want == http.StatusForbidden {
					return ""
				}
				if !rechecked {
					t.Fatal("handler dropped the credential before the point write")
				}
				if method == http.MethodDelete {
					return ""
				}
				var created domain.ProjectResource
				if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" || created.ProjectID != "scope-allowed-project" {
					t.Fatalf("creation response: %v", err)
				}
				return created.ID
			}
			const path = "/api/projects/scope-allowed-project/resources"
			request(http.MethodPost, "/api/projects/scope-hidden-project/resources", http.StatusForbidden)
			resource := request(http.MethodPost, path, http.StatusCreated)
			request(http.MethodDelete, path+"/"+resource, http.StatusNoContent)
		})
	}
}
