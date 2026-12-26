package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Use the real mux directly. scaleDatabase.handler supplies a workspace
// header even when the client sent none.
func accountWorkspaceServer(t *testing.T, db *scaleDatabase) string {
	t.Helper()
	s := &server{store: db.repo, uploadPath: t.TempDir()}
	host := httptest.NewServer(newHandler(s))
	t.Cleanup(host.Close)
	if err := s.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	return host.URL
}

func checkAccountWorkspaceUnchanged(t *testing.T, db *scaleDatabase, workspace domain.Workspace, userID string) func() {
	t.Helper()
	reader := scaleDB{db.sqlDB(t), db.config.Driver}
	events := func() int {
		var count int
		if err := reader.QueryRow("SELECT COUNT(*) FROM domain_events WHERE workspace_id=?", workspace.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := events()
	return func() {
		if after := events(); after != before {
			t.Errorf("workspace events changed from %d to %d", before, after)
		}
		var count int
		if err := reader.QueryRow("SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?", workspace.URLKey, userID).Scan(&count); err != nil || count != 0 {
			t.Errorf("unexpected settings row count %d, err %v", count, err)
		}
		data, ok := db.repo.WorkspaceMetadataFields(workspace.URLKey, "userSettings", "users")
		if settings, found := data.UserSettings[userID]; !ok || found || settings.Username != "" {
			t.Errorf("workspace found=%v, settings present=%v, username=%q", ok, found, settings.Username)
		}
		for _, user := range data.Users {
			if user.ID == userID {
				t.Error("account added to the workspace directory")
			}
		}
	}
}

func TestAccountUsesLastActiveWorkspace(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	actor := db.users[0]
	client := db.login(t, base, actor)
	settings := base + "/api/account/settings"
	authRequest[domain.UserSettings](t, client, "PATCH", settings, map[string]string{"jobTitle": "Editor"}, db.key, 200)
	other := db.login(t, base, db.register(t, "Other owner"))
	created := authRequest[domain.Bootstrap](t, other, "POST", base+"/api/workspaces", map[string]string{"name": "Other", "urlKey": idgen.New("other-")}, "", 201)
	db.workspaces = append(db.workspaces, created.Workspace.URLKey)
	authRequest[domain.UserSettings](t, other, "PATCH", settings, map[string]string{"username": "editor"}, created.Workspace.URLKey, 200)
	if current, ok := db.repo.WorkspaceSettingsMetadata(""); !ok || current.Workspace.ID != created.Workspace.ID {
		t.Fatal("expected the other workspace to be current in the store")
	}
	defer checkAccountWorkspaceUnchanged(t, db, created.Workspace, actor.ID)()
	if got := authRequest[domain.UserSettings](t, client, "GET", settings, nil, "", 200); got.JobTitle != "Editor" || got.UserID != actor.ID {
		t.Error("did not read the member's selected settings")
	}
	t.Run("patch settings", func(t *testing.T) {
		authRequest[domain.UserSettings](t, client, "PATCH", settings, map[string]string{"timezone": "Etc/UTC"}, "", 200)
	})
	t.Run("profile", func(t *testing.T) {
		authRequest[domain.User](t, client, "PATCH", base+"/api/account/profile", map[string]string{"displayName": "Editor", "username": "editor", "jobTitle": "Writer"}, "", 200)
	})
	got := authRequest[domain.UserSettings](t, client, "GET", settings, nil, db.key, 200)
	if got.Username != "editor" || got.JobTitle != "Writer" || got.Timezone != "Etc/UTC" {
		t.Error("profile and settings were not saved together in the selected workspace")
	}
	authRequest[any](t, client, "GET", settings, nil, created.Workspace.URLKey, http.StatusForbidden)
	authRequest[any](t, client, "PATCH", settings, map[string]string{"username": "editor"}, created.Workspace.URLKey, http.StatusForbidden)
}

func TestAccountWithoutActiveWorkspace(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	user := db.register(t, "New account")
	client := db.login(t, base, user)
	defer checkAccountWorkspaceUnchanged(t, db, db.bootstrap(t).Workspace, user.ID)()
	settings := authRequest[domain.UserSettings](t, client, "GET", base+"/api/account/settings", nil, "", 200)
	if settings.UserID != user.ID || settings.PersonalSettingsVersion == 0 || settings.Language == "" {
		t.Error("expected new account defaults")
	}
	authRequest[any](t, client, "PATCH", base+"/api/account/settings", map[string]string{"username": "writer"}, "", 403)
	authRequest[domain.User](t, client, "PATCH", base+"/api/account/profile", map[string]string{"displayName": "Writer", "username": "writer"}, "", 200)
	account := authRequest[domain.AccountBootstrap](t, client, "GET", base+"/api/account/bootstrap", nil, "", 200)
	if account.Viewer.DisplayName != "Writer" || len(account.Workspaces) != 0 {
		t.Error("expected only the account profile to change")
	}
	authRequest[any](t, client, "GET", base+"/api/account/sessions", nil, "", 200)
	authRequest[any](t, client, "PUT", base+"/api/account/last-workspace", map[string]string{}, "", 400)
	authRequest[any](t, client, "POST", base+"/api/account/signing-key", map[string]string{}, "", 403)
	authRequest[any](t, client, "POST", base+"/api/push-subscriptions", map[string]string{}, "", 403)
	if got := authRequest[any](t, client, "GET", base+"/api/account/signing-key", nil, "", 200); got != nil {
		t.Error("expected no signing key")
	}
	if got := authRequest[[]domain.PushSubscription](t, client, "GET", base+"/api/push-subscriptions", nil, "", 200); got == nil || len(got) != 0 {
		t.Error("expected an empty subscription list")
	}
	authRequest[any](t, client, "POST", base+"/api/desktop-notifications/ack", map[string][]string{"notificationIds": {"missing"}}, "", 204)
	authRequest[any](t, client, "POST", base+"/api/account/mfa/start", nil, "", 409)
}

func TestAccountSuspendedMembership(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	user := db.register(t, "Suspended member")
	if err := db.repo.EnsureWorkspaceMembership(t.Context(), db.workspaceID, user.ID); err != nil {
		t.Fatal(err)
	}
	client := db.login(t, base, user)
	settings := base + "/api/account/settings"
	authRequest[domain.UserSettings](t, client, "PATCH", settings, map[string]string{"jobTitle": "Editor"}, db.key, 200)
	if err := db.repo.SuspendMember(t.Context(), db.workspaceID, user.ID); err != nil {
		t.Fatal(err)
	}
	authRequest[any](t, client, "GET", settings, nil, db.key, 403)
	if got := authRequest[domain.UserSettings](t, client, "GET", settings, nil, "", 200); got.UserID != user.ID || got.JobTitle != "" {
		t.Error("expected defaults after suspension")
	}
	authRequest[any](t, client, "PATCH", settings, map[string]string{"jobTitle": "Writer"}, "", 403)
	authRequest[any](t, client, "GET", base+"/api/account/sessions", nil, "", 200)
	authRequest[any](t, client, "GET", base+"/api/account/bootstrap", nil, "", 200)
	created := authRequest[domain.Bootstrap](t, client, "POST", base+"/api/workspaces", map[string]string{"name": "New", "urlKey": idgen.New("new-")}, "", 201)
	db.workspaces = append(db.workspaces, created.Workspace.URLKey)
}

func TestAccountImplicitWorkspacePolicy(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	client := db.login(t, base, db.users[0])
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.policy", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.RequireTwoFactor = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, route := range []struct{ method, path string }{
		{"GET", "/api/account/settings"}, {"PATCH", "/api/account/settings"}, {"PATCH", "/api/account/profile"},
		{"GET", "/api/account/signing-key"}, {"POST", "/api/account/signing-key"}, {"DELETE", "/api/account/signing-key"},
		{"GET", "/api/push-subscriptions"}, {"POST", "/api/push-subscriptions"}, {"DELETE", "/api/push-subscriptions/missing"},
		{"POST", "/api/desktop-notifications/ack"}, {"GET", "/api/account/code-host-accounts"},
		{"GET", "/api/account/identities/link/enterprise/missing/start"},
	} {
		for _, key := range []string{db.key, ""} {
			got := authRequest[map[string]string](t, client, route.method, base+route.path, nil, key, http.StatusForbidden)
			if got["code"] != "mfa_required" {
				t.Errorf("%s %s with workspace %q did not apply the two-step policy", route.method, route.path, key)
			}
		}
	}
	authRequest[any](t, client, "GET", base+"/api/account/passkeys", nil, "", 200)
	authRequest[any](t, client, "GET", base+"/api/account/sessions", nil, "", 200)
}

func TestAccountSecondFactorAfterSuspension(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	user := db.register(t, "Account with a factor")
	if err := db.repo.EnsureWorkspaceMembership(t.Context(), db.workspaceID, user.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.factor", "", nil, func(data *domain.Bootstrap) error {
		data.Passkeys = append(data.Passkeys, domain.Passkey{ID: idgen.New("passkey_"), UserID: user.ID, Name: "Account key", CredentialJSON: `{"id":"AQID"}`})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.SuspendMember(t.Context(), db.workspaceID, user.ID); err != nil {
		t.Fatal(err)
	}
	client := db.login(t, base, user)
	other := db.login(t, base, db.register(t, "Other owner"))
	created := authRequest[domain.Bootstrap](t, other, "POST", base+"/api/workspaces", map[string]string{"name": "Other", "urlKey": idgen.New("other-")}, "", 201)
	db.workspaces = append(db.workspaces, created.Workspace.URLKey)
	defer checkAccountWorkspaceUnchanged(t, db, created.Workspace, user.ID)()
	keys := authRequest[[]domain.Passkey](t, client, "GET", base+"/api/account/passkeys", nil, "", 200)
	if len(keys) != 1 || keys[0].Name != "Account key" || keys[0].CredentialJSON != "" {
		t.Error("expected the account's public factor")
	}
	f := policyScopeFixture{baseURL: base, admin: client}
	start := f.factorRequest(t, "POST", "/api/account/mfa/start", "", 200)
	if start["challengeId"] == "" {
		t.Fatal("missing second-factor challenge")
	}
	body := map[string]any{"challengeId": start["challengeId"], "credential": map[string]any{}}
	finish := func(client *http.Client, want string) {
		t.Helper()
		got := authRequest[map[string]string](t, client, "POST", base+"/api/account/mfa/finish", body, "", 400)
		if got["error"] != want {
			t.Errorf("challenge check returned %q, want %q", got["error"], want)
		}
	}
	finish(db.login(t, base, user), "authentication challenge expired")
	finish(client, "authentication origin changed")
	finish(client, "authentication challenge expired")
}

func TestAccountNotificationWorkspace(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	client := db.login(t, base, db.users[0])
	selected := authRequest[domain.Bootstrap](t, client, "POST", base+"/api/workspaces", map[string]string{"name": "Selected", "urlKey": idgen.New("selected-")}, "", 201)
	key := selected.Workspace.URLKey
	db.workspaces = append(db.workspaces, key)
	subscriptions := base + "/api/push-subscriptions"
	input := map[string]string{"endpoint": "https://push.example.test/device", "p256dh": "test", "auth": "test"}
	created := authRequest[domain.PushSubscription](t, client, "POST", subscriptions, input, key, 201)
	authRequest[domain.UserSettings](t, client, "PATCH", base+"/api/account/settings", map[string]string{"jobTitle": "Editor"}, db.key, 200)
	if got := authRequest[[]domain.PushSubscription](t, client, "GET", subscriptions, nil, "", 200); len(got) != 1 || got[0].ID != created.ID {
		t.Error("expected subscriptions in the selected workspace")
	}
	client.Transport = chatTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			r = r.Clone(r.Context())
			r.Header.Set("Idempotency-Key", "device")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	updated := authRequest[domain.PushSubscription](t, client, "POST", subscriptions, input, "", 201)
	if updated.ID != created.ID {
		t.Error("did not update the existing subscription")
	}
	authRequest[any](t, client, "DELETE", subscriptions+"/"+created.ID, nil, "", 204)
	if got := authRequest[[]domain.PushSubscription](t, client, "GET", subscriptions, nil, key, 200); len(got) != 0 {
		t.Error("subscription was not deleted")
	}
	authRequest[any](t, client, "PUT", base+"/api/account/last-workspace", map[string]string{"workspaceKey": db.key}, "", 204)
	next := authRequest[domain.PushSubscription](t, client, "POST", subscriptions, input, "", 201)
	if next.ID == created.ID {
		t.Error("expected a separate subscription after switching workspaces")
	}
}
