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

func TestPointProjectCreateCredentialBoundary(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := apiKeyScopeFixture(t, repo)
			if !repo.SmallRecordWritesEnabled() {
				t.Fatal("bounded project writer disabled")
			}
			secret, _ := apiKeyScopeCredential(t, f, "user", "selected", []string{"scope-public"}, []string{"read", "write"})
			request := func(team string, want int) {
				t.Helper()
				r := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(`{"name":"New project","teamIds":["`+team+`"]}`))
				r.Header.Set("Authorization", "Bearer "+secret)
				r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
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
					t.Fatalf("team=%s status=%d want=%d", team, w.Code, want)
				}
				if want == http.StatusForbidden {
					return
				}
				if !rechecked {
					t.Fatal("handler dropped the credential before project creation")
				}
				var created domain.Project
				if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" || len(created.TeamIDs) != 1 || created.TeamIDs[0] != team {
					t.Fatalf("creation response: %v", err)
				}
			}
			request("scope-private", http.StatusForbidden)
			request("scope-public", http.StatusCreated)
		})
	}
}
