package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
)

// An edit that changes nothing is answered during admission. Its answer has
// the signed file links the request asked for, like that of any other edit.
func TestIssueUpdateAdmittedNoopSignsFiles(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	id := f.issueOf(t, f.public)
	uploadIssueFile(t, f.admin, f.host.URL, f.key, id, "note.txt", "note")
	for _, body := range []string{`{}`, `{"priority":2}`} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/issue-records/"+id, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", f.key)
		r.Header.Set("X-Flow-File-Urls-Expire-In", "600")
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/api/files/signed/") || strings.Contains(w.Body.String(), `"/uploads/`) {
			t.Errorf("%s status=%d body=%.600s", body, w.Code, w.Body)
		}
	}
}

// A tool that edits an issue without changing it returns the issue, and the
// call counts once against the key's budget.
func TestToolIssueUpdateThatChangesNothing(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	id := f.issueOf(t, f.public)
	key := authRequest[struct {
		Secret string `json:"secret"`
	}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Tools", "scopes": []string{"read", "write"}}, f.key, http.StatusCreated)
	config := defaultAPIRateLimitConfig()
	config.Budgets[apiRateAPIKey] = apiRateBudget{Requests: 2}
	f.service.apiRateLimiter = newAPIRateLimiter(config, nil)
	for i := range 2 {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save_subscription","arguments":{"issueId":"` + id + `","subscribed":true}}}`
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, f.host.URL+"/mcp", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Authorization", "Bearer "+key.Secret)
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"isError":true`) || !strings.Contains(w.Body.String(), "subscribed") {
			t.Errorf("call %d status=%d body=%.600s", i, w.Code, w.Body)
		}
	}
}

func TestMalformedSettingsCountAgainstTheRateLimit(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	config := defaultAPIRateLimitConfig()
	config.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
	f.service.apiRateLimiter = newAPIRateLimiter(config, nil)
	for i, want := range []int{http.StatusBadRequest, http.StatusTooManyRequests} {
		w := f.serve(t.Context(), f.admin, "", http.MethodPatch, "/api/account/settings", `{bad`)
		if w.Code != want || w.Header().Get("X-RateLimit-Requests-Limit") != "1" {
			t.Errorf("request %d status=%d want=%d limit=%q", i, w.Code, want, w.Header().Get("X-RateLimit-Requests-Limit"))
		}
	}
}

// A session that runs out while a document save waits for its locks ends the
// session. It is not a missing permission.
func TestDocumentSaveSessionEndsInsideTheSave(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	d := newDocumentSaves(t, f.admin, f.host, f.key, f.public)
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	expires, user := "?", "?"
	if platformDatabaseFixtureScaleDatabaseConfig(t).Driver == "postgres" {
		expires, user = "$1", "$2"
	}
	for attempt := range 4 { // One client may sign in five times.
		client, member := f.join(t, fmt.Sprintf("Writer %d", attempt), "member", f.public)
		sign, _ := d.session(client)
		end := time.Now().Add(400 * time.Millisecond)
		if _, err := db.ExecContext(t.Context(), "UPDATE auth_sessions SET expires_at="+expires+" WHERE user_id="+user, end.UTC().Format(time.RFC3339Nano), member.ID); err != nil {
			t.Fatal(err)
		}
		reached := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if !reached && strings.Contains(query, "workspace_authz_epochs") && strings.Contains(string(debug.Stack()), ").lockEditorSaveEpoch(") && time.Now().Before(end) {
				reached = true
				time.Sleep(time.Until(end) + 5*time.Millisecond)
			}
		})
		w := d.save(ctx, sign, `{"title":"Too late"}`)
		if !reached {
			continue // The save took longer than the session.
		}
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=") {
			t.Fatalf("status=%d cookie=%q body=%s", w.Code, w.Header().Get("Set-Cookie"), w.Body)
		}
		return
	}
	t.Fatal("no save reached the access check before its session ended")
}
