package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestPulseScheduleIdleReplica(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name, want := "off", 0
		if enabled {
			name, want = "idle", 1
		}
		t.Run(name, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			writer := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, writer)
			ws := f.data.Workspace.URLKey
			edit := func(change func(*domain.Bootstrap)) {
				t.Helper()
				if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error { change(data); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			edit(func(data *domain.Bootstrap) {
				data.WorkspaceSettings.FeatureFlags["pulse"] = enabled
				data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "never"
				for id, v := range data.UserSettings {
					v.PulseSchedule = "never"
					data.UserSettings[id] = v
				}
			})
			reader := openScaleServerTestStore(t, config)
			reader.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
			edit(func(data *domain.Bootstrap) { data.Settings["display"] = "changed" })
			svc := &server{store: reader}
			statements := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(string) { statements++ })
			if err := svc.preparePulseSummaries(ctx, ws, time.Now()); err != nil {
				t.Fatal(err)
			}
			if statements != want {
				t.Errorf("idle statements %d, want %d", statements, want)
			}
			if err := svc.preparePulseSummaries(t.Context(), ws+"-gone", time.Now()); err != nil {
				t.Errorf("missing workspace: %v", err)
			}
		})
	}
}

func TestSettingsReadOnReplica(t *testing.T) {
	f := newDiscussionLagFixture(t)
	const path = "/api/account/settings"
	authRequest[domain.UserSettings](t, f.member, http.MethodPatch, f.host.URL+path, map[string]string{"language": "fr"}, f.workspace, http.StatusOK)
	req := httptest.NewRequest(http.MethodGet, f.host.URL+path, nil)
	for _, cookie := range f.member.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	var got domain.UserSettings
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.UserID != f.actor.ID || got.Language != "fr" {
		t.Fatalf("settings GET %d, language %q", w.Code, got.Language)
	}
	f.checkBehind(t)
}

type settingsSnapshotContext struct {
	context.Context
	starts atomic.Int64
	moved  atomic.Bool
	move   func()
}

func (c *settingsSnapshotContext) Value(key any) any {
	value := c.Context.Value(key)
	// The store looks up the transaction counter after BEGIN. Membership
	// is selected, but the first snapshot statement's timer hasn't started.
	if value == &c.starts && calledFrom(".BeginIssueReadSnapshot") && !c.moved.Swap(true) {
		c.move()
	}
	return value
}

func TestAccountSettingsWorkspaceKeyReuse(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			f := pinnedRequestWorkspace(t, "redis", false)
			peer := openScaleServerTestStore(t, f.config)
			key, viewer := f.data.Workspace.URLKey, f.data.Viewer
			ctx := &settingsSnapshotContext{}
			ctx.Context = store.WithSQLTransactionCountForTesting(t.Context(), &ctx.starts)
			ctx.move = func() {
				if err := f.renameWorkspace(t, peer); err != nil {
					t.Fatal(err)
				}
				_, err := peer.CreateWorkspaceWith(store.ContextWithActor(t.Context(), viewer), "Second", key, "us", func(data *domain.Bootstrap) error {
					settings := store.DefaultUserSettings(viewer.ID)
					settings.Language = "fr"
					data.UserSettings = map[string]domain.UserSettings{viewer.ID: settings}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				f.resources.workspaces = append(f.resources.workspaces, key)
			}
			body := ""
			if method == http.MethodPatch {
				body = `{"language":"en"}`
			}
			var stamped atomic.Bool
			observed := store.WithSQLStatementObserver(ctx, func(q string) {
				if !strings.Contains(q, "FROM workspace_states CROSS JOIN record_journal_mode m") || stamped.Swap(true) {
					return
				}
				if !ctx.moved.Load() {
					t.Error("first snapshot read preceded workspace key reuse")
				}
			})
			req := httptest.NewRequestWithContext(observed, method, f.host.URL+"/api/account/settings", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", f.host.URL)
			f.sign(req)
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, req)
			if err := f.repository.ReloadAllWorkspaces(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !stamped.Load() || w.Code != http.StatusNotFound {
				t.Errorf("snapshot read %t, status %d", stamped.Load(), w.Code)
			}
			read, found, err := peer.BeginSavedSettingsRead(t.Context(), key, viewer.ID)
			if err != nil || !found {
				t.Fatalf("second workspace settings found %t, err %v", found, err)
			}
			defer read.Close()
			if read.Settings.Language != "fr" {
				t.Errorf("second workspace language %q", read.Settings.Language)
			}
		})
	}
}

func TestAccountSettingsPolicyOnReplica(t *testing.T) {
	f := newDiscussionLagFixture(t)
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.policy", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.RequireTwoFactor = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, f.host.URL+"/api/account/settings", nil)
	for _, cookie := range f.member.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	var refusal map[string]string
	if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal["code"] != "mfa_required" {
		t.Fatalf("expected the current two-factor policy, status %d", w.Code)
	}
	f.checkBehind(t)
}

func patchInferredSettings(ctx context.Context, host *httptest.Server, member *http.Client) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPatch, host.URL+"/api/account/settings", strings.NewReader(`{"language":"fr"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", host.URL)
	for _, cookie := range member.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	host.Config.Handler.ServeHTTP(w, req)
	return w
}

func TestAccountSettingsLogoutAfterAdmission(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, _ := f.join(t, "Settings", "member", f.public)
	authRequest[domain.UserSettings](t, member, http.MethodPatch, f.host.URL+"/api/account/settings", map[string]string{"language": "en"}, f.key, http.StatusOK)
	token := sessionTokenOf(t, member, f.host.URL)
	ended := false
	ctx := afterAdmission(t.Context(), func() {
		if err := f.peers.stores[1].Logout(t.Context(), token); err != nil {
			t.Fatal(err)
		}
		ended = true
	})
	w := patchInferredSettings(ctx, f.host, member)
	if !ended || w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "Your workspace session has expired") {
		t.Fatalf("logout after admission %t, status %d", ended, w.Code)
	}
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == sessionCookieName {
			t.Error("account response changed the session cookie")
		}
	}
}

func TestAccountSettingsSessionOnFallback(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, user := f.join(t, "Settings", "member", f.public)
	repo := f.peers.stores[0]
	// A first settings row needs the installed writer and a second policy check.
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.settings", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.SessionDurationDays = 1
		delete(data.UserSettings, user.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checks := 0
	ctx := store.WithSessionDurationClockForTesting(t.Context(), func() time.Time {
		checks++
		if checks == 1 {
			return time.Now()
		}
		return time.Now().Add(48 * time.Hour)
	})
	w := patchInferredSettings(ctx, f.host, member)
	if checks != 2 || w.Code != http.StatusUnauthorized {
		t.Fatalf("duration checks %d, status %d", checks, w.Code)
	}
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == sessionCookieName && cookie.MaxAge < 0 {
			t.Error("account session cookie cleared on fallback")
		}
	}
	if valid, err := repo.SessionValid(t.Context(), sessionTokenOf(t, member, f.host.URL), user.ID); err != nil || !valid {
		t.Fatalf("account session after fallback: valid=%t, err=%v", valid, err)
	}
}

func TestSettingsSessionExpiry(t *testing.T) {
	for _, stage := range []string{"admission", "commit", "logout", "journal gap"} {
		t.Run(stage, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			member, user := f.join(t, "Settings", "member", f.public)
			const path = "/api/account/settings"
			authRequest[domain.UserSettings](t, member, http.MethodPatch, f.host.URL+path, map[string]string{"language": "en"}, f.key, http.StatusOK)
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			if config.Driver == "postgresql" {
				config.Driver = "postgres"
			}
			db := scaleDB{DB: (&scaleDatabase{config: config}).sqlDB(t), driver: config.Driver}
			defer db.Close()
			ctx := t.Context()
			expire := func(column string) {
				if _, err := db.Exec("UPDATE auth_sessions SET "+column+"=? WHERE user_id=?", time.Now().UTC().Add(-40*24*time.Hour).Format(time.RFC3339Nano), user.ID); err != nil {
					t.Fatal(err)
				}
			}
			switch stage {
			case "admission":
				expire("created_at")
			case "commit":
				// A session update outside the store can also leave journal work pending.
				ctx = afterAdmission(ctx, func() { expire("expires_at") })
			case "logout":
				token := sessionTokenOf(t, member, f.host.URL)
				ctx = afterAdmission(ctx, func() {
					if err := f.peers.stores[1].Logout(t.Context(), token); err != nil {
						t.Fatal(err)
					}
				})
			case "journal gap":
				ctx = afterAdmission(ctx, func() {
					if n, err := f.peers.stores[1].ScheduleRecordJournalResync(t.Context(), f.key); err != nil || n != 1 {
						t.Fatalf("schedule journal repair: %d, %v", n, err)
					}
				})
			}
			w := f.serve(ctx, member, "", http.MethodPatch, path, `{"language":"fr"}`)
			cleared := false
			for _, c := range w.Result().Cookies() {
				if c.Name == sessionCookieName && c.MaxAge < 0 && c.Value == "" {
					cleared = true
				}
			}
			if stage == "journal gap" {
				if w.Code != http.StatusServiceUnavailable || cleared || w.Header().Get("Retry-After") == "" {
					t.Fatalf("journal response %d, cookie cleared %t", w.Code, cleared)
				}
			} else if w.Code != http.StatusUnauthorized || !cleared || !strings.Contains(w.Body.String(), "Your workspace session has expired") {
				t.Fatalf("session response %d, cookie cleared %t", w.Code, cleared)
			}
			var raw []byte
			var saved domain.UserSettings
			err := db.QueryRow("SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?", f.key, user.ID).Scan(&raw)
			if err != nil || json.Unmarshal(raw, &saved) != nil || saved.Language != "en" {
				t.Fatalf("stored language %q after refusal: %v", saved.Language, err)
			}
		})
	}
}

func TestSettingsUnavailableWorkspace(t *testing.T) {
	f := newDiscussionLagFixture(t)
	ctx := context.WithValue(t.Context(), authUserContextKey{}, f.actor)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/account/settings", nil)
	req.Header.Set("X-Workspace-Key", f.workspace)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	w := httptest.NewRecorder()
	f.peer.getUserSettings(w, req.WithContext(canceled))
	want := httptest.NewRecorder()
	respondMutationWithFallback(want, context.Canceled, http.StatusOK, nil, "Could not read account settings")
	if w.Code != want.Code || w.Body.String() != want.Body.String() {
		t.Errorf("cancelled settings status %d want %d", w.Code, want.Code)
	}
	if err := f.writer.DeleteWorkspace(workspaceFixtureContext(t.Context()), f.workspace); err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = slices.DeleteFunc(f.resources.workspaces, func(ws string) bool { return ws == f.workspace })
	w = httptest.NewRecorder()
	f.peer.getUserSettings(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatal("deleted workspace", w.Code)
	}
}

func TestSettingsReplicaMatchesInstalled(t *testing.T) {
	for _, mode := range []string{"missing", "legacy", "inline", "large"} {
		t.Run(mode, func(t *testing.T) {
			f := newDiscussionLagFixture(t)
			id := f.actor.ID
			if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
				if !slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == id }) {
					data.Users = append(data.Users, f.actor)
				}
				data.UserSettings[id] = domain.UserSettings{UserID: id, Language: "fr"}
				switch mode {
				case "missing":
					delete(data.UserSettings, id)
				case "inline", "large":
					long := strings.Repeat("x", 192)
					pad := "test"
					if mode == "large" {
						pad = strings.Repeat("x", store.MetadataRecordPageMaxBytes+1)
					}
					data.UserSettings[long] = domain.UserSettings{UserID: long, Language: pad}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "missing" {
				// Establish the generated default (including its creation time)
				// before an unrelated change leaves the installed copy behind.
				if err := f.reader.ReloadWorkspace(t.Context(), f.workspace); err != nil {
					t.Fatal(err)
				}
				if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
					data.Settings["display"] = "settings fixture"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			get := func() string {
				req := httptest.NewRequest(http.MethodGet, f.host.URL+"/api/account/settings", nil)
				for _, cookie := range f.member.Jar.Cookies(req.URL) {
					req.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				f.handler.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatal("settings status", w.Code)
				}
				return w.Body.String()
			}
			behind := get()
			f.checkBehind(t)
			if err := f.reader.ReloadWorkspace(t.Context(), f.workspace); err != nil {
				t.Fatal(err)
			}
			read, found, err := f.reader.BeginAccountCollectionRead(t.Context(), f.workspace, id, false)
			if err != nil || !found {
				t.Fatal("installed settings", err)
			}
			defer read.Close()
			w := httptest.NewRecorder()
			writeJSON(w, http.StatusOK, read.Settings)
			installed := w.Body.String()
			var v domain.UserSettings
			if json.Unmarshal([]byte(installed), &v) != nil || v.UserID != id || v.PersonalSettingsVersion != 1 || !v.CodeReviewsEnabled || v.PulseSchedule != "default" {
				t.Fatal("expected normalized installed settings")
			}
			if behind != installed {
				t.Fatal("settings changed on reload")
			}
		})
	}
}

func TestPulseSchedulePeerDisabled(t *testing.T) {
	f := newDiscussionLagFixture(t)
	ws := f.workspace
	edit := func(on bool) {
		t.Helper()
		if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.FeatureFlags["pulse"] = on
			data.UserSettings[f.actor.ID] = domain.UserSettings{UserID: f.actor.ID, PulseSchedule: "daily", Timezone: "UTC"}
			delete(data.Settings, "pulseDeliveryCursors")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	edit(true)
	if err := f.reader.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	edit(false)
	f.peer.reloadWorkspaceFn = nil
	tick := func() int {
		t.Helper()
		calls := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { calls++ })
		if err := f.peer.preparePulseSummaries(ctx, ws, time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		return calls
	}
	first := tick()
	versions := &f.peer.workspaceVersions
	versions.mu.Lock()
	load := versions.loading[ws]
	versions.mu.Unlock()
	if load != nil {
		select {
		case <-load.done:
			if load.err != nil {
				t.Fatal(load.err)
			}
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
	if second := tick(); first == 0 || second != 0 {
		t.Fatalf("statements on first and second tick: %d, %d", first, second)
	}
}
