package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A save of the title or the text on a server without peers takes what it can
// from the installed copy. Reading the records again costs twice the statements.
func TestDocumentSaveStatements(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Before", "teamIds": []string{team}}, ws, http.StatusCreated)
	secret := scaleKey(t, f, []string{"read", "write"}, []string{team})
	for _, save := range []struct {
		field string
		key   bool
		limit int
	}{{"title", false, 39}, {"content", false, 44}, {"title", true, 34}, {"content", true, 39}} {
		// The first saves record the credential's use and fill the member directory.
		for i := range 4 {
			statements := []string{}
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				statements = append(statements, strings.Join(strings.Fields(q), " "))
			})
			r := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/documents/"+doc.ID, strings.NewReader(`{"`+save.field+`":"`+strconv.FormatBool(save.key)+strconv.Itoa(i)+`"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", ws)
			r.Header.Set("Origin", f.host.URL)
			if save.key {
				r.Header.Set("Authorization", "Bearer "+secret)
			} else {
				for _, cookie := range f.admin.Jar.Cookies(r.URL) {
					r.AddCookie(cookie)
				}
			}
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("%s save, key %t: %d %s", save.field, save.key, w.Code, w.Body)
			}
			if i == 3 && len(statements) > save.limit {
				t.Errorf("%s save, key %t: %d statements, want at most %d:\n%s", save.field, save.key, len(statements), save.limit, strings.Join(statements, "\n"))
			}
		}
	}
}
