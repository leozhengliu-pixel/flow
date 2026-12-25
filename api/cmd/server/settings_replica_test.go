package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

func TestSettingsSessionExpiry(t *testing.T) {
	for _, stage := range []string{"admission", "commit"} {
		t.Run(stage, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			member, user := f.join(t, "Settings", "member", f.public)
			const path = "/api/account/settings"
			authRequest[domain.UserSettings](t, member, http.MethodPatch, f.host.URL+path, map[string]string{"language": "en"}, f.key, http.StatusOK)
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			db := openScaleDatabase(t, config.Driver, config.URL)
			defer db.Close()
			ctx := t.Context()
			expire := func(column string) {
				if _, err := db.Exec("UPDATE auth_sessions SET "+column+"=? WHERE user_id=?", time.Now().UTC().Add(-40*24*time.Hour).Format(time.RFC3339Nano), user.ID); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "admission" {
				expire("created_at")
			} else {
				ctx = afterAdmission(ctx, func() { expire("expires_at") })
			}
			w := f.serve(ctx, member, "", http.MethodPatch, path, `{"language":"fr"}`)
			cleared := false
			for _, c := range w.Result().Cookies() {
				if c.Name == sessionCookieName && c.MaxAge < 0 && c.Value == "" {
					cleared = true
				}
			}
			if w.Code != http.StatusUnauthorized || !cleared || !strings.Contains(w.Body.String(), "Your workspace session has expired") {
				t.Fatalf("session response %d, cookie cleared %t", w.Code, cleared)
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
