package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"testing"
	"testing/synctest"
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

// The client signed in on the fixture's clock. Start the handler at that
// time and let only the test advance it across session expiry. Open and
// close the handler's SQL pools under the same clock as its requests.
func withSessionServer(t *testing.T, config store.DatabaseConfig, run func(*testing.T, *server, http.Handler)) {
	t.Helper()
	start := time.Now()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(start))
		repo := openScaleServerTestStore(t, config)
		s := &server{store: repo, uploadPath: t.TempDir()}
		run(t, s, newTestHandler(t, s))
	})
}

func withSessionClock(t *testing.T, config store.DatabaseConfig, run func(*testing.T, http.Handler)) {
	t.Helper()
	withSessionServer(t, config, func(t *testing.T, _ *server, handler http.Handler) {
		run(t, handler)
	})
}

// Set only the fixture's deadline. Retain the epoch change and clear the
// session trigger's external-write marker in the same transaction.
func setFixtureSessionExpiry(t *testing.T, db *sql.DB, driver, workspace, userID string, expires time.Time) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	update := pinnedRequestRebind(driver, "UPDATE auth_sessions SET expires_at=? WHERE user_id=?")
	if _, err := tx.ExecContext(t.Context(), update, expires.UTC().Format(time.RFC3339Nano), userID); err != nil {
		t.Fatal(err)
	}
	clear := pinnedRequestRebind(driver, `DELETE FROM record_journal_dirty WHERE tx_id='' AND workspace_key=? AND field='@authz' AND record_key=? AND source='auth_sessions'`)
	if _, err := tx.ExecContext(t.Context(), clear, workspace, userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// A session that runs out while a document save waits for its locks ends the
// session. It is not a missing permission.
func TestDocumentSaveSessionEndsInsideTheSave(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	d := newDocumentSaves(t, f.admin, f.host, f.key, f.public)
	client, member := f.join(t, "Writer", "member", f.public)
	sign, _ := d.session(client)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	withSessionClock(t, config, func(t *testing.T, handler http.Handler) {
		db := (&scaleDatabase{config: config}).sqlDB(t)
		defer db.Close()
		end := time.Now().Add(400 * time.Millisecond)
		setFixtureSessionExpiry(t, db, config.Driver, f.key, member.ID, end)
		reached := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if !reached && strings.Contains(query, "workspace_authz_epochs") && strings.Contains(string(debug.Stack()), ").lockEditorSaveEpoch(") && time.Now().Before(end) {
				reached = true
				time.Sleep(time.Until(end) + 5*time.Millisecond)
			}
		})
		w := d.saveThrough(handler, ctx, sign, `{"title":"Too late"}`)
		if !reached || w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=") {
			t.Fatalf("reached epoch check=%t status=%d body=%s", reached, w.Code, w.Body)
		}
	})
}
