package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/webauthn"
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

// Issue a test passkey in the first workspace and exercise the browser
// verification endpoints with a signed assertion from that key.
func accountFactor(t *testing.T, db *scaleDatabase, user domain.User) func(*http.Client, string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	// COSE OKP, EdDSA, Ed25519.
	cose, err := cbor.Marshal(map[int]any{1: 1, 3: -8, -1: 6, -2: []byte(public)})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := json.Marshal(webauthn.Credential{ID: []byte{1, 2, 3}, PublicKey: cose})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.factor", "", nil, func(data *domain.Bootstrap) error {
		data.Passkeys = append(data.Passkeys, domain.Passkey{ID: idgen.New("passkey_"), UserID: user.ID, Name: "Account key", CredentialJSON: string(credential)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return func(client *http.Client, base string) {
		t.Helper()
		const origin = "http://localhost:5173"
		transport := client.Transport
		defer func() { client.Transport = transport }()
		client.Transport = chatTestTransport(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Header.Set("Origin", origin)
			return http.DefaultTransport.RoundTrip(r)
		})
		start := authRequest[struct {
			ChallengeID string
			Options     struct{ PublicKey struct{ Challenge string } }
		}](t, client, "POST", base+"/api/account/mfa/start", nil, "", 200)
		clientData, err := json.Marshal(map[string]string{"type": "webauthn.get", "challenge": start.Options.PublicKey.Challenge, "origin": origin})
		if err != nil {
			t.Fatal(err)
		}
		rp := sha256.Sum256([]byte("localhost"))
		authData := append(rp[:], 0x05, 0, 0, 0, 1) // Present, verified, first use.
		digest := sha256.Sum256(clientData)
		signature := ed25519.Sign(private, append(authData, digest[:]...))
		encode := base64.RawURLEncoding.EncodeToString
		body := map[string]any{"challengeId": start.ChallengeID, "credential": map[string]any{
			"id": "AQID", "rawId": "AQID", "type": "public-key",
			"response": map[string]string{"authenticatorData": encode(authData), "clientDataJSON": encode(clientData), "signature": encode(signature)},
		}}
		if got := authRequest[map[string]bool](t, client, "POST", base+"/api/account/mfa/finish", body, "", 200); !got["verified"] {
			t.Fatal("second factor was not verified")
		}
	}
}

func TestAccountFactorWithDifferentSignInMethod(t *testing.T) {
	checkAccountFactorPolicy(t, false)
}

func TestAccountFactorWithShorterSession(t *testing.T) {
	checkAccountFactorPolicy(t, true)
}

func TestBootstrapWithoutWorkspaceEnforcesSessionDuration(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	client := db.login(t, base, db.users[0])
	token := sessionTokenOf(t, client, base)
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.policy", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.SessionDurationDays = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.BackdateSessionForTesting(t.Context(), token, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	authRequest[any](t, client, "GET", base+"/api/bootstrap", nil, "", http.StatusUnauthorized)
	if _, err := db.repo.SessionCreatedAt(t.Context(), token); err != sql.ErrNoRows {
		t.Errorf("expected session deletion, got %v", err)
	}
	origin, _ := url.Parse(base)
	for _, cookie := range client.Jar.Cookies(origin) {
		if cookie.Name == sessionCookieName {
			t.Error("session cookie was not cleared")
		}
	}
}

func checkAccountFactorPolicy(t *testing.T, short bool) {
	t.Helper()
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	user := db.users[0]
	client := db.login(t, base, user)
	selected := authRequest[domain.Bootstrap](t, client, "POST", base+"/api/workspaces", map[string]string{"name": "Selected", "urlKey": idgen.New("selected-")}, "", 201)
	key := selected.Workspace.URLKey
	db.workspaces = append(db.workspaces, key)
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.policy", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.RequireTwoFactor = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.policy", "", nil, func(data *domain.Bootstrap) error {
		if short {
			data.WorkspaceSettings.SessionDurationDays = 1
		} else {
			data.WorkspaceSettings.DisableAdminBypass = true
			data.WorkspaceSettings.EmailAuthEnabled = false
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f := policyScopeFixture{baseURL: base, admin: client}
	f.factorRequest(t, "POST", "/api/account/passkeys/register/start", "", 200)
	verify := accountFactor(t, db, user)
	denied := http.StatusForbidden
	if short {
		denied = http.StatusUnauthorized
		if err := db.repo.BackdateSessionForTesting(t.Context(), sessionTokenOf(t, client, base), 48*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	settings := base + "/api/account/settings"
	authRequest[any](t, client, "GET", settings, nil, "", denied)
	if got := authRequest[map[string]string](t, client, "GET", settings, nil, db.key, 403); got["code"] != "mfa_required" {
		t.Fatal("expected a second-factor check for the first workspace")
	}
	if keys := authRequest[[]domain.Passkey](t, client, "GET", base+"/api/account/passkeys", nil, "", 200); len(keys) != 1 || keys[0].CredentialJSON != "" {
		t.Fatal("expected the public account passkey")
	}
	verify(client, base)
	authRequest[domain.UserSettings](t, client, "GET", settings, nil, db.key, 200)
	f.factorRequest(t, "POST", "/api/account/passkeys/register/start", "", 200)
	f.factorRequest(t, "POST", "/api/account/passkeys/register/start", key, denied)
	if short {
		authRequest[any](t, client, "GET", settings, nil, db.key, 401)
	}
}

func TestAccountSecondFactorAfterSuspension(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	user := db.register(t, "Account with a factor")
	if err := db.repo.EnsureWorkspaceMembership(t.Context(), db.workspaceID, user.ID); err != nil {
		t.Fatal(err)
	}
	verify := accountFactor(t, db, user)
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
	next := f.factorRequest(t, "POST", "/api/account/mfa/start", "", 200)
	finish(client, "authentication challenge expired")
	body["challengeId"] = next["challengeId"]
	finish(db.login(t, base, user), "authentication challenge expired")
	finish(client, "authentication origin changed")
	finish(client, "authentication challenge expired")
	verify(client, base)
	auth, err := db.repo.SessionAuthentication(t.Context(), sessionTokenOf(t, client, base))
	if err != nil || auth.MFAVerifiedAt == nil {
		t.Fatalf("session verification missing, err %v", err)
	}
}

func setDeviceReceiptKey(client *http.Client) {
	client.Transport = chatTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			r = r.Clone(r.Context())
			r.Header.Set("Idempotency-Key", "device")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
}

func TestAccountReceiptWithAndWithoutHeader(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	client := db.login(t, base, db.users[0])
	setDeviceReceiptKey(client)
	input := map[string]string{"endpoint": "https://push.example.test/device", "p256dh": "test", "auth": "test"}
	for _, key := range []string{"", db.key} {
		authRequest[domain.PushSubscription](t, client, "POST", base+"/api/push-subscriptions", input, key, 201)
	}
	checkSubscriptionWrite(t, db, db.workspaceID)
}

func TestAccountReceiptInTwoWorkspaces(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	client := db.login(t, base, db.users[0])
	other := authRequest[domain.Bootstrap](t, client, "POST", base+"/api/workspaces", map[string]string{"name": "Other", "urlKey": idgen.New("other-")}, "", 201)
	db.workspaces = append(db.workspaces, other.Workspace.URLKey)
	setDeviceReceiptKey(client)
	input := map[string]string{"endpoint": "https://push.example.test/device", "p256dh": "test", "auth": "test"}
	for _, key := range []string{db.key, other.Workspace.URLKey} {
		authRequest[domain.PushSubscription](t, client, "POST", base+"/api/push-subscriptions", input, key, 201)
	}
	checkSubscriptionWrite(t, db, db.workspaceID)
	checkSubscriptionWrite(t, db, other.Workspace.ID)
}

func checkSubscriptionWrite(t *testing.T, db *scaleDatabase, workspaceID string) {
	t.Helper()
	reader := scaleDB{db.sqlDB(t), db.config.Driver}
	var count int
	if err := reader.QueryRow("SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='push_subscription.created'", workspaceID).Scan(&count); err != nil || count != 1 {
		t.Errorf("expected one subscription write in %s, got %d, err %v", workspaceID, count, err)
	}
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
	setDeviceReceiptKey(client)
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

func setWorkspaceSessionDays(t *testing.T, db *scaleDatabase, key string, days int) {
	t.Helper()
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.policy", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.SessionDurationDays = days
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func loginWithSessionDays(t *testing.T, db *scaleDatabase, base string, wantDays int) (*http.Client, string, time.Time) {
	t.Helper()
	client := authClient(t)
	session := authRequest[domain.AuthSession](t, client, http.MethodPost, base+"/api/auth/login", map[string]string{"email": db.users[0].Email, "password": scalePassword}, "", http.StatusOK)
	token := sessionTokenOf(t, client, base)
	created, err := db.repo.SessionCreatedAt(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	want := created.Add(time.Duration(wantDays) * 24 * time.Hour)
	if !session.ExpiresAt.Equal(want) {
		t.Errorf("sign-in lifetime = %s, want %d days", session.ExpiresAt.Sub(created), wantDays)
	}
	return client, token, want
}

func TestSessionDurationAtSignIn(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	setWorkspaceSessionDays(t, db, db.key, 7)
	_, old, oldExpiry := loginWithSessionDays(t, db, base, 30)
	setWorkspaceSessionDays(t, db, db.key, 90)
	client, token, expiry := loginWithSessionDays(t, db, base, 90)
	for id, want := range map[string]time.Time{old: oldExpiry, token: expiry} {
		session, err := db.repo.Session(t.Context(), id)
		if err != nil || !session.ExpiresAt.Equal(want) {
			t.Errorf("stored expiry = %v, want %v, error %v", session.ExpiresAt, want, err)
		}
	}
	if err := db.repo.BackdateSessionForTesting(t.Context(), token, 31*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	authRequest[any](t, client, "GET", base+"/api/bootstrap", nil, db.key, http.StatusOK)
	setWorkspaceSessionDays(t, db, db.key, 7)
	authRequest[any](t, client, "GET", base+"/api/bootstrap", nil, db.key, http.StatusUnauthorized)
}

func TestSessionDurationAcrossWorkspaces(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	owner := db.login(t, base, db.users[0])
	create := func() string {
		t.Helper()
		created := authRequest[domain.Bootstrap](t, owner, http.MethodPost, base+"/api/workspaces",
			map[string]string{"name": "Session policy", "urlKey": idgen.New("session-")}, "", http.StatusCreated)
		db.workspaces = append(db.workspaces, created.Workspace.URLKey)
		return created.Workspace.URLKey
	}
	second, third := create(), create()
	setWorkspaceSessionDays(t, db, second, 30)
	// Swap the longest and shortest policies without changing membership order.
	for _, tc := range []struct {
		long, short string
		age         int
	}{
		{db.key, third, 8},
		{third, db.key, 31},
	} {
		setWorkspaceSessionDays(t, db, tc.long, 90)
		setWorkspaceSessionDays(t, db, tc.short, 7)
		client, token, want := loginWithSessionDays(t, db, base, 90)
		session, err := db.repo.Session(t.Context(), token)
		if err != nil || len(session.Memberships) != 3 || !session.ExpiresAt.Equal(want) {
			t.Fatalf("stored session: memberships=%d expiry=%v, want %v, err=%v", len(session.Memberships), session.ExpiresAt, want, err)
		}
		if err := db.repo.BackdateSessionForTesting(t.Context(), token, time.Duration(tc.age)*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		authRequest[any](t, client, http.MethodGet, base+"/api/bootstrap", nil, tc.long, http.StatusOK)
		if tc.age == 8 {
			authRequest[any](t, client, http.MethodGet, base+"/api/bootstrap", nil, second, http.StatusOK)
			authRequest[any](t, client, http.MethodGet, base+"/api/bootstrap", nil, tc.short, http.StatusUnauthorized)
		} else {
			authRequest[any](t, client, http.MethodGet, base+"/api/bootstrap", nil, second, http.StatusUnauthorized)
		}
	}
}
