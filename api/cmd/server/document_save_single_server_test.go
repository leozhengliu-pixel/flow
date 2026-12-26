package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// documentSaves sends title and text saves of one document to a server.
type documentSaves struct {
	admin           *http.Client
	host            *httptest.Server
	workspace, path string
}

// newDocumentSaves creates a document that the first of its teams can edit.
func newDocumentSaves(t *testing.T, admin *http.Client, host *httptest.Server, workspace string, teams ...string) documentSaves {
	t.Helper()
	document := authRequest[domain.Document](t, admin, http.MethodPost, host.URL+"/api/documents", map[string]any{"title": "Before", "teamIds": teams}, workspace, http.StatusCreated)
	authRequest[[]domain.DocumentPermission](t, admin, http.MethodPut, host.URL+"/api/documents/"+document.ID+"/permissions",
		map[string]any{"permissions": []map[string]string{{"subjectType": "team", "subjectId": teams[0], "role": "editor"}}}, workspace, http.StatusOK)
	return documentSaves{admin, host, workspace, "/api/documents/" + document.ID}
}

// session signs requests in as the client is signed in now.
func (d documentSaves) session(client *http.Client) (sign func(*http.Request), token string) {
	cookies := client.Jar.Cookies(httptest.NewRequest(http.MethodGet, d.host.URL+d.path, nil).URL)
	for _, cookie := range cookies {
		if cookie.Name == sessionCookieName {
			token = cookie.Value
		}
	}
	return func(r *http.Request) {
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
	}, token
}

func (d documentSaves) save(ctx context.Context, sign func(*http.Request), body string) *httptest.ResponseRecorder {
	return d.saveThrough(d.host.Config.Handler, ctx, sign, body)
}

func (d documentSaves) saveThrough(handler http.Handler, ctx context.Context, sign func(*http.Request), body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, d.host.URL+d.path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", d.workspace)
	r.Header.Set("Origin", d.host.URL)
	sign(r)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

// writesOneRecord saves a title and a text. Neither may write the workspace's
// own row, and reader's changes name the document each time.
func (d documentSaves) writesOneRecord(t *testing.T, sign func(*http.Request), reader *http.Client) {
	t.Helper()
	changes := func(after string) syncV2ChangesResponse {
		t.Helper()
		return authRequest[syncV2ChangesResponse](t, reader, http.MethodGet, d.host.URL+"/api/sync/changes?after="+after, nil, d.workspace, http.StatusOK)
	}
	for _, field := range []string{"title", "content"} {
		body := string(mustJSON(t, map[string]string{field: idgen.New("After ")}))
		head := changes("0").Head
		if w := d.save(t.Context(), sign, body); w.Code != http.StatusOK {
			t.Fatalf("save %s: %d %s", body, w.Code, w.Body)
		}
		page, named := changes(head), false
		for _, change := range page.Transactions {
			if slices.Contains(change.Invalidations, "@core") {
				t.Errorf("save %s wrote the workspace's own row: %v", body, change.Invalidations)
			}
			for _, upsert := range change.Upserts {
				named = named || upsert.Key == syncV2Key{"documents", strings.TrimPrefix(d.path, "/api/documents/")}
			}
		}
		if !named {
			t.Errorf("save %s does not name the document: %s", body, mustJSON(t, page.Transactions))
		}
	}
}

// Prepare the other writer before the save starts its transaction clock.
// Its SQL commit still happens at the statement chosen by the save observer.
func stageSavePeer(t *testing.T, ctx context.Context, repo *store.SQLiteStore, method string, write func()) (commit, finish func()) {
	t.Helper()
	ready, resume := make(chan struct{}), make(chan struct{})
	committed, done := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	var staged atomic.Bool
	repo.PauseAfterCommitForTesting(t, func(*sql.Tx) (bool, error) {
		if staged.Load() || !strings.Contains(string(debug.Stack()), ")."+method+"(") || !staged.CompareAndSwap(false, true) {
			return false, nil
		}
		close(ready)
		select {
		case <-resume:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}, func() { close(committed) })
	go func() {
		defer close(done)
		write()
	}()
	finish = func() {
		release()
		<-done
	}
	t.Cleanup(finish)
	select {
	case <-ready:
	case <-done:
		t.Fatalf("%s did not reach commit", method)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Join publication and event numbering after the save returns.
	return func() {
		release()
		select {
		case <-committed:
		case <-done:
			select {
			case <-committed:
			default:
				t.Fatalf("%s ended without committing", method)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}, finish
}

// refusedAfter runs change between a save's authorization and its write, once
// before the writer reads the policy and once before it commits. A change that
// moves no authorization epoch is also made inside the save's transaction, after
// it compared the policy. SQLite has one writer. build gives each a new
// credential and its change.
func (d documentSaves) refusedAfter(t *testing.T, repo *store.SQLiteStore, name string, status int, build func(*testing.T) (sign func(*http.Request), change func()), undo func()) {
	moments := []string{"before the writer reads", "before the commit"}
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); name == "documents switched off" && driver != "" && driver != "sqlite" {
		moments = append(moments, "inside the commit", "inside the commit as the first change")
	}
	for _, moment := range moments {
		t.Run(name+" "+moment, func(t *testing.T) {
			sign, apply := build(t)
			// The writer reads the policy stamp once more, then its snapshot.
			stamps, snapshot := 0, false
			count := func(query string) {
				if strings.Contains(query, "FROM workspace_metadata_records r JOIN record_versions v") {
					snapshot = true
				}
				if !snapshot && strings.Contains(query, "FROM workspace_states CROSS JOIN record_journal_mode") {
					stamps++
				}
			}
			keep := func() {
				t.Helper()
				stamps, snapshot = 0, false
				if w := d.save(store.WithSQLStatementObserver(t.Context(), count), sign, `{"title":"Kept"}`); w.Code != http.StatusOK || !snapshot || stamps == 0 {
					t.Fatalf("undisturbed save: %d after %d stamps, snapshot %t: %s", w.Code, stamps, snapshot, w.Body)
				}
			}
			d.save(t.Context(), sign, `{"title":"Warm"}`)
			keep()
			ctx, changed := t.Context(), false
			var finish func()
			change := func() {
				if !changed {
					changed = true
					apply()
				}
			}
			switch moment {
			case "before the commit":
				defer store.SetResidentWriteBeforeCommitForTesting(change)()
			case "inside the commit", "inside the commit as the first change":
				if moment != "inside the commit" {
					// No settings were stored since their versions are counted.
					database := &scaleDatabase{config: platformDatabaseFixtureScaleDatabaseConfig(t)}
					query := "DELETE FROM metadata_field_versions WHERE field='workspaceSettings' AND workspace_key=?"
					if strings.HasPrefix(database.config.Driver, "postgres") {
						query = strings.Replace(query, "?", "$1", 1)
					}
					if _, err := database.sqlDB(t).ExecContext(t.Context(), query, d.workspace); err != nil {
						t.Fatal(err)
					}
				}
				// The settings edit builds a full workspace image. Hold just
				// its commit until the editor checks the settings version.
				var started atomic.Bool
				defer store.SetResidentWriteBeforeCommitForTesting(func() {
					if started.CompareAndSwap(false, true) {
						apply, finish = stageSavePeer(t, t.Context(), repo, "MutateWorkspace", apply)
					}
				})()
				ctx = store.WithSQLStatementObserver(ctx, func(query string) {
					if strings.Contains(query, "metadata_field_versions") && (strings.Contains(query, "FOR SHARE") || strings.Contains(query, "INTO metadata_field_versions")) {
						change()
					}
				})
			}
			late := func() *httptest.ResponseRecorder { return d.save(ctx, sign, `{"title":"Late"}`) }
			if moment == "before the writer reads" {
				late = func() (w *httptest.ResponseRecorder) {
					// Recording the key's use can add a stamp read to one save.
					// Count again when the next save never got that far.
					for range 3 {
						last := stamps
						stamps, snapshot = 0, false
						w = d.save(store.WithSQLStatementObserver(ctx, func(query string) {
							if count(query); stamps == last {
								change()
							}
						}), sign, `{"title":"Late"}`)
						if changed {
							break
						}
						keep()
					}
					return w
				}
			}
			w := late()
			if finish != nil {
				finish()
			}
			if undo != nil {
				undo()
			}
			if !changed || w.Code != status {
				t.Errorf("changed %t, answer %d, want %d: %s", changed, w.Code, status, w.Body)
			}
			if stored := authRequest[domain.Document](t, d.admin, http.MethodGet, d.host.URL+d.path, nil, d.workspace, http.StatusOK); stored.Title != "Kept" {
				t.Errorf("stored title %q", stored.Title)
			}
		})
	}
}

// A server without Redis saves a title or a text on the document's own row. The
// save checks its session, member, sign-in rules and feature again, whether
// they change before the writer reads them or before it commits.
func TestDocumentSaveOnASingleServer(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	d := newDocumentSaves(t, f.admin, f.host, workspace, team)
	sign, _ := d.session(f.admin)
	d.writesOneRecord(t, sign, f.admin)
	d.writesOneRecord(t, signedByKey(scaleKey(t, f, []string{"read", "write"}, nil)), f.admin)

	settings := func(change func(*domain.WorkspaceSettings)) func() {
		return func() {
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
				change(&data.WorkspaceSettings)
				return nil
			}); err != nil {
				t.Error(err)
			}
		}
	}
	member := func(change func(user, token string)) func(*testing.T) (func(*http.Request), func()) {
		return func(t *testing.T) (func(*http.Request), func()) {
			// The login route takes only so many requests from one address.
			user, verification, err := f.repository.Register(t.Context(), "Writer", idgen.New("single-save-")+"@example.test", streamTestPassword)
			if err != nil {
				t.Fatal(err)
			}
			f.resources.users = append(f.resources.users, user)
			if err := f.repository.VerifyEmail(t.Context(), verification); err != nil {
				t.Fatal(err)
			}
			if err := f.repository.EnsureWorkspaceMembership(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.repository.SetTeamMembership(t.Context(), f.data.Workspace.ID, team, user.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			_, token, err := f.repository.Login(t.Context(), user.Email, streamTestPassword)
			if err != nil {
				t.Fatal(err)
			}
			return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token}) }, func() { change(user.ID, token) }
		}
	}
	d.refusedAfter(t, f.repository, "member removed", http.StatusForbidden, member(func(user, _ string) {
		authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/workspaces/"+workspace+"/members/"+user, nil, workspace, http.StatusNoContent)
	}), nil)
	d.refusedAfter(t, f.repository, "session ended", http.StatusUnauthorized, member(func(_, token string) {
		if err := f.repository.Logout(t.Context(), token); err != nil {
			t.Error(err)
		}
	}), nil)
	d.refusedAfter(t, f.repository, "second factor required", http.StatusForbidden, member(func(string, string) {
		settings(func(s *domain.WorkspaceSettings) { s.RequireTwoFactor = true })()
	}), settings(func(s *domain.WorkspaceSettings) { s.RequireTwoFactor = false }))
	d.refusedAfter(t, f.repository, "documents switched off", http.StatusForbidden, member(func(string, string) {
		settings(func(s *domain.WorkspaceSettings) { s.FeatureFlags = map[string]bool{"documents": false} })()
	}), settings(func(s *domain.WorkspaceSettings) { s.FeatureFlags = nil }))
}

func signedByKey(secret string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+secret) }
}

// A key saves a title or a text on the document's own row, and is read again
// inside the save. This server shares Redis with another one.
func TestDocumentSaveWithAKey(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	d := newDocumentSaves(t, f.admin, f.host, f.key, f.public, f.private)
	type createdKey struct{ ID, Secret string }
	create := func(t *testing.T) createdKey {
		t.Helper()
		created := authRequest[struct {
			Key    domain.APIKey
			Secret string
		}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{
			"name": idgen.New("Save key "), "scopes": []string{"read", "write"}, "teamRestriction": "selected", "teamIds": []string{f.public}}, f.key, http.StatusCreated)
		return createdKey{created.Key.ID, created.Secret}
	}
	// The key is limited to one team of the document. Its own changes name the
	// document and not the other team.
	limited := create(t)
	reader := &http.Client{Transport: bearerTransport{limited.Secret, http.DefaultTransport}}
	d.writesOneRecord(t, signedByKey(limited.Secret), reader)
	if page := authRequest[syncV2ChangesResponse](t, reader, http.MethodGet, f.host.URL+"/api/sync/changes?after=0", nil, f.key, http.StatusOK); strings.Contains(string(mustJSON(t, page)), f.private) {
		t.Error("the key's changes name a team outside its limit")
	}

	patch := func(key createdKey, change map[string]any) {
		authRequest[any](t, f.admin, http.MethodPatch, f.host.URL+"/api/api-keys/"+key.ID, change, f.key, http.StatusOK)
	}
	for _, test := range []struct {
		name   string
		status int
		change func(createdKey)
	}{
		{"key revoked", http.StatusForbidden, func(key createdKey) {
			authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/api-keys/"+key.ID, nil, f.key, http.StatusNoContent)
		}},
		{"scopes narrowed", http.StatusForbidden, func(key createdKey) { patch(key, map[string]any{"scopes": []string{"read"}}) }},
		{"teams changed", http.StatusForbidden, func(key createdKey) { patch(key, map[string]any{"teamIds": []string{f.private}}) }},
		{"key expired", http.StatusForbidden, func(key createdKey) {
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.scope_key", key.ID, nil, func(data *domain.Bootstrap) error {
				past := time.Now().Add(-time.Minute)
				for i := range data.APIKeys {
					if data.APIKeys[i].ID == key.ID {
						data.APIKeys[i].ExpiresAt = &past
					}
				}
				return nil
			}); err != nil {
				t.Error(err)
			}
		}},
	} {
		d.refusedAfter(t, f.repository, test.name, test.status, func(t *testing.T) (func(*http.Request), func()) {
			key := create(t)
			return signedByKey(key.Secret), func() { test.change(key) }
		}, nil)
	}
	d.refusedAfter(t, f.repository, "application uninstalled", http.StatusForbidden, func(t *testing.T) (func(*http.Request), func()) {
		secret, key := f.application(t, "read", "write")
		return signedByKey(secret), func() {
			installed := authRequest[[]domain.ApplicationInstallation](t, f.admin, http.MethodGet, f.host.URL+"/api/application-installations", nil, f.key, http.StatusOK)
			index := slices.IndexFunc(installed, func(a domain.ApplicationInstallation) bool { return a.ClientID == key.OAuthClientID })
			if index < 0 {
				t.Error("the application is not installed")
				return
			}
			authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/application-installations/"+installed[index].ID, nil, f.key, http.StatusNoContent)
			// This erased the application's account. The fixture need not.
			f.resources.appUsers = slices.DeleteFunc(f.resources.appUsers, func(app struct{ workspace, id string }) bool { return app.id == key.SubjectUserID })
		}
	}, nil)
}

func TestDocumentInlineSaveWithOldSettings(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	fixture := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	f := initiativeLinkFixture{scalePlatformFixture: fixture, key: fixture.data.Workspace.URLKey, public: fixture.data.Teams[0].ID}
	client, _ := f.join(t, "Writer", "member", f.public)
	d := newDocumentSaves(t, f.admin, f.host, f.key, f.public)
	db := rtSQL(t, config)
	defer db.Close()
	inlineCollections(t, f, db, "repeated", "documents")
	placeholder := "?"
	if strings.HasPrefix(config.Driver, "postgres") {
		placeholder = "$1"
	}
	if _, err := db.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE field='workspaceSettings' AND workspace_key="+placeholder, f.key); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), f.key); err != nil {
		t.Fatal(err)
	}
	sign, _ := d.session(client)
	if w := d.save(t.Context(), sign, `{"title":"After"}`); w.Code != http.StatusOK {
		t.Fatalf("title save: %d %s", w.Code, w.Body)
	}
	if doc := f.storedDocument(t, strings.TrimPrefix(d.path, "/api/documents/")); doc.Title != "After" {
		t.Errorf("title %q", doc.Title)
	}
}
