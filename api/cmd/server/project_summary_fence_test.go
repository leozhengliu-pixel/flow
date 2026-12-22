package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Use the genuine middleware and handler. A 200 alone cannot tell whether
// the incoming cookie reached the transaction or fell back to the old path.
func TestProjectSummarySessionBoundary(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := apiKeyScopeFixture(t, repo)
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, body, summary string
				point               bool
			}{
				{"summary", `{"summary":"first"}`, "first", true},
				{"same", `{"summary":"first"}`, "first", true},
				{"rename", `{"summary":"second","name":"Renamed"}`, "second", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r := httptest.NewRequest(http.MethodPatch, "/api/projects/scope-allowed-project", strings.NewReader(tc.body))
					r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
					r.Header.Set("Content-Type", "application/json")
					for _, cookie := range f.admin.Jar.Cookies(origin) {
						r.AddCookie(cookie)
					}
					var point, lockedSession bool
					r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
						if strings.Contains(q, "SELECT m.generation,b.version,e.epoch,") {
							point = true
						}
						if strings.Contains(q, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
							lockedSession = true
						}
					}))
					w := httptest.NewRecorder()
					f.host.Config.Handler.ServeHTTP(w, r)
					var project domain.Project
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &project) != nil || project.Summary != tc.summary || point != tc.point || lockedSession != tc.point {
						t.Fatalf("status=%d summary=%q point=%t session lock=%t want point=%t", w.Code, project.Summary, point, lockedSession, tc.point)
					}
				})
			}
		})
	}
}
