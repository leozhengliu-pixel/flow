package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/codehost"
	githubhost "flow/api/internal/codehost/github"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestCodeHostLinkReadRecovery(t *testing.T) {
	f := newGitHubAppFixture(t)
	ctx, user := t.Context(), f.repo.Account().Viewer
	host := f.server.gitHubAppHost()
	id := githubhost.UserLinkSecretID(host.HostName(), user.ID)
	if err := f.repo.PutConnectorSecret(ctx, id, []byte(`{"id":1,"login":"previous"}`), time.Now().Add(time.Hour)); err != nil {
		t.Fatal("seed account link")
	}
	account, err := f.repo.UpsertCodeHostAccount(ctx, domain.CodeHostAccount{ID: "linked", UserID: user.ID, CodeHost: domain.CodeHostGitHub, HostName: host.HostName(), Login: "current", Scopes: []string{"read"}})
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		if got, err := f.repo.CodeHostAccount(ctx, user.ID, account.ID); err != nil || got.Login != account.Login || len(got.Scopes) != 1 {
			t.Fatal("expected the current account")
		}
		if _, err := host.UserLink(ctx, user.ID); err != nil {
			t.Fatal("expected the original link")
		}
	}
	fault := failSettingsRead(ctx, ".CodeHostAccountFor", context.DeadlineExceeded)
	f.server.importLegacyGitHubLink(fault, user.ID)
	if !fault.fired.Load() {
		t.Fatal("account read was not reached")
	}
	check()
	f.server.importLegacyGitHubLink(ctx, user.ID)
	check()
	r := oauthClientLookupRequest(f.server, "DELETE", "/", nil, "test-workspace", user)
	fault = failSettingsRead(r.Context(), ".CodeHostAccountFor", context.DeadlineExceeded)
	if w := oauthClientLookupServe(r.WithContext(fault), f.server.removeGitHubAppAuthorization); !fault.fired.Load() || w.Code != 503 {
		t.Fatalf("unlink returned %d", w.Code)
	}
	check()
	if w := oauthClientLookupServe(r, f.server.removeGitHubAppAuthorization); w.Code != 204 {
		t.Fatalf("retry returned %d", w.Code)
	}
	if _, err := f.repo.CodeHostAccount(ctx, user.ID, account.ID); !errors.Is(err, store.ErrCodeHostAccountNotFound) {
		t.Fatal("account still present")
	}
	if _, err := host.UserLink(ctx, user.ID); !errors.Is(err, codehost.ErrUserNotLinked) {
		t.Fatal("link still present")
	}
}

func TestMemberRefreshApplicationReadRecovery(t *testing.T) {
	f := newMemberAccountsFixture(t)
	ctx := t.Context()
	rec := f.do(http.MethodPut, "/api/integrations/gitlab/"+f.conn+"/oauth-application?workspace=test-workspace", map[string]string{"applicationId": "app-1", "secret": "app-secret"})
	if rec.Code != 200 {
		t.Fatalf("application setup returned %d", rec.Code)
	}
	account, err := f.repo.UpsertCodeHostAccount(ctx, domain.CodeHostAccount{ID: "linked", UserID: f.viewer.ID, CodeHost: domain.CodeHostGitLab, AuthType: domain.CodeHostAuthOAuth, HostName: "local", BaseURL: f.gitlab.URL, Login: "member", WorkspaceKey: "test-workspace", ConnectionID: f.conn})
	if err != nil {
		t.Fatal(err)
	}
	f.gitlab.mu.Lock()
	f.gitlab.refresh["fixture"] = true
	f.gitlab.mu.Unlock()
	if err := f.server.writeCodeHostTokens(ctx, account.ID, codeHostAccountTokens{AccessToken: "expired", RefreshToken: "fixture", ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal("seed member tokens")
	}
	fault := failSettingsRead(ctx, ".ReadConnectorSecret", context.DeadlineExceeded)
	fault.caller = "gitlabMemberOAuthApp"
	if _, err := f.server.memberHostTokens(fault, account); !fault.fired.Load() || !errors.Is(err, codehost.ErrTransient) {
		t.Error("expected a temporary application read failure")
	}
	current, err := f.repo.CodeHostAccount(ctx, account.UserID, account.ID)
	if err != nil || current.Status != domain.CodeHostAccountActive {
		t.Fatal("expected active account")
	}
	if _, err := f.server.memberHostTokens(ctx, current); err != nil {
		t.Fatal("refresh failed after recovery")
	}
	f.gitlab.mu.Lock()
	defer f.gitlab.mu.Unlock()
	if f.gitlab.refreshes != 1 {
		t.Fatalf("refresh calls = %d", f.gitlab.refreshes)
	}
}

func TestIntegrationRevocationReadRecovery(t *testing.T) {
	enableConnectorSecrets(t)
	repo := selectedFixtureStore(t)
	s := &server{store: repo, authDisabled: true}
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(204)
	}))
	defer provider.Close()
	const ws = "test-workspace"
	connection := domain.IntegrationConnection{ID: "revoke", Provider: "slack", OAuthAuthorized: true, Config: map[string]string{"revokeURL": provider.URL + "/revoke"}}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.integration", "", nil, func(b *domain.Bootstrap) error {
		b.IntegrationConnections = append(b.IntegrationConnections, connection)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutIntegrationOAuthTokens(t.Context(), ws, connection.ID, store.IntegrationOAuthTokens{RefreshToken: "fixture"}); err != nil {
		t.Fatal("seed provider tokens")
	}
	r := oauthClientLookupRequest(s, "DELETE", "/", nil, ws, repo.DefaultViewer())
	r.SetPathValue("id", connection.ID)
	r.SetPathValue("provider", connection.Provider)
	r = r.WithContext(workspaceFixtureContext(r.Context()))
	fault := failSettingsRead(r.Context(), ".IntegrationOAuthTokens", context.DeadlineExceeded)
	if w := oauthClientLookupServe(r.WithContext(fault), s.revokeIntegrationOAuth); !fault.fired.Load() || w.Code != 503 || calls.Load() != 0 {
		t.Fatalf("revocation returned %d, calls %d", w.Code, calls.Load())
	}
	if _, found, err := repo.IntegrationOAuthTokens(t.Context(), ws, connection.ID); err != nil || !found {
		t.Fatal("expected tokens for retry")
	}
	if w := oauthClientLookupServe(r, s.revokeIntegrationOAuth); w.Code != 204 || calls.Load() != 1 {
		t.Fatalf("retry returned %d, calls %d", w.Code, calls.Load())
	}
	if _, found, err := repo.IntegrationOAuthTokens(t.Context(), ws, connection.ID); err != nil || found {
		t.Fatal("expected local cleanup")
	}
}

type settingsAdmissionFault struct {
	context.Context
	fired atomic.Bool
}

func (c *settingsAdmissionFault) Err() error {
	if calledFrom(".BeginAccountCollectionRead") && c.fired.CompareAndSwap(false, true) {
		return store.ErrMetadataWorkBudget
	}
	return c.Context.Err()
}

func TestSigningKeyRemovalReadRecovery(t *testing.T) {
	enableConnectorSecrets(t)
	repo := selectedFixtureStore(t)
	const ws = "test-workspace"
	user := repo.DefaultViewer()
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.signing", "", nil, func(b *domain.Bootstrap) error {
		if b.UserSettings == nil {
			b.UserSettings = map[string]domain.UserSettings{}
		}
		b.UserSettings[user.ID] = domain.UserSettings{UserID: user.ID, CommitSigningKey: &domain.CommitSigningKey{Name: "fixture", Type: "ssh"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutSigningKeyMaterial(t.Context(), user.ID, "ssh", []byte("fixture")); err != nil {
		t.Fatal("seed signing material")
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view, authDisabled: true}
	r := oauthClientLookupRequest(s, "DELETE", "/", nil, ws, user)
	r = r.WithContext(workspaceFixtureContext(r.Context()))
	fault := &settingsAdmissionFault{Context: r.Context()}
	if w := oauthClientLookupServe(r.WithContext(fault), s.removeCommitSigningKey); !fault.fired.Load() || w.Code != 503 {
		t.Fatalf("removal returned %d", w.Code)
	}
	if found, err := repo.HasSigningKeyMaterial(t.Context(), user.ID); err != nil || !found {
		t.Fatal("signing material missing before retry")
	}
	if w := oauthClientLookupServe(r, s.removeCommitSigningKey); w.Code != 204 {
		t.Fatalf("retry returned %d", w.Code)
	}
	if found, err := repo.HasSigningKeyMaterial(t.Context(), user.ID); err != nil || found {
		t.Fatal("expected signing material removal")
	}
	if w := oauthClientLookupServe(r, s.removeCommitSigningKey); w.Code != 404 {
		t.Fatalf("repeat returned %d", w.Code)
	}
}

func TestConsentClientReadRecovery(t *testing.T) {
	for _, review := range []bool{false, true} {
		t.Run(map[bool]string{true: "home", false: "realtime"}[review], func(t *testing.T) {
			repo := selectedFixtureStore(t)
			const ws = "test-workspace"
			owner := repo.DefaultViewer()
			app := domain.OAuthApplication{ID: "app-read", ClientID: "client-read", Name: "Fixture", CreatorID: owner.ID, RedirectURIs: []string{oauthTestRedirect}, Scopes: []string{"read"}, WebhookEnabled: true, WebhookURL: "https://hooks.example.test/event", CreatedAt: time.Now().UTC()}
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.consent", "", nil, func(b *domain.Bootstrap) error {
				b.OAuthApplications = append(b.OAuthApplications, app)
				b.WorkspaceSettings.ReviewThirdPartyApplications = review
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			s := &server{store: view, authDisabled: true}
			body, _ := json.Marshal(oauthAuthorizationRequest{ClientID: app.ClientID, WorkspaceKey: ws, RedirectURI: oauthTestRedirect, ResponseType: "code", Scope: "read", Actor: "app", AllPublicTeams: true, Approve: true, CodeChallenge: strings.Repeat("a", 43), CodeChallengeMethod: "S256"})
			authorize := func(refuse bool) {
				r := oauthClientLookupRequest(s, "POST", "/api/oauth/authorization-request", bytes.NewReader(body), ws, owner)
				r, closeReads := beginRequestResourceReads(r)
				defer closeReads()
				var restore func()
				if refuse {
					// Refuse redundant application reads between the installation
					// check and the next SQL write. The client is already validated.
					ownerCtx := r.Context()
					ctx := store.WithMetadataOutputOwner(ownerCtx, func(close func()) bool {
						if calledFrom(".ListApplications") && restore == nil {
							restore = view.SetMetadataWorkLimitForTesting(1)
							if _, found, err := view.LookupOAuthApplicationHome(t.Context(), app.ClientID); found || !errors.Is(err, store.ErrMetadataWorkBudget) {
								t.Error("expected home lookup refusal")
							}
							if _, found := view.OAuthApplicationByClientID(app.ClientID); found {
								t.Error("expected full application read refusal")
							}
						}
						return registerRequestReadClose(ownerCtx, close)
					})
					var once sync.Once
					recoverReads := func() {
						if restore != nil {
							once.Do(restore)
						}
					}
					defer recoverReads()
					r = r.WithContext(store.WithSQLStatementObserver(ctx, func(string) { recoverReads() }))
				}
				w := oauthClientLookupServe(r, s.decideOAuthAuthorization)
				if refuse && restore == nil {
					t.Fatal("installation read was not reached")
				}
				if w.Code != 200 {
					t.Fatalf("consent returned %d", w.Code)
				}
			}
			for _, refuse := range []bool{true, false} {
				authorize(refuse)
				read, err := view.BeginApplicationListRead(t.Context(), ws)
				if err != nil {
					t.Fatal(err)
				}
				var count int
				for _, item := range read.Applications {
					if item.ClientID == app.ClientID && item.Active && !item.WithoutRealtime {
						count++
					}
				}
				read.Close()
				if count != 1 {
					t.Fatalf("active installations with realtime = %d", count)
				}
			}
		})
	}
}

func TestApplicationSigningWithUnavailableInstallationCount(t *testing.T) {
	enableConnectorSecrets(t)
	repo := selectedFixtureStore(t)
	const ws = "test-workspace"
	owner := repo.DefaultViewer()
	app := domain.OAuthApplication{ID: "app-count", ClientID: "client-count", Name: "Fixture", CreatorID: owner.ID, WebhookURL: "https://hooks.example.test/event", CreatedAt: time.Now().UTC()}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.application", "", nil, func(b *domain.Bootstrap) error {
		b.OAuthApplications = append(b.OAuthApplications, app)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view, authDisabled: true}
	<-s.backgroundWork().stop()
	for attempt := range 3 {
		r := oauthClientLookupRequest(s, http.MethodPut, "/", strings.NewReader(`{"enabled":true}`), ws, owner)
		r.SetPathValue("id", app.ID)
		r = r.WithContext(workspaceFixtureContext(r.Context()))
		fault := failSettingsRead(r.Context(), ".ApplicationWebhookWorkspaceCount", context.DeadlineExceeded)
		if attempt < 2 {
			r = r.WithContext(fault)
		}
		w := oauthClientLookupServe(r, s.updateApplicationWebhook)
		var settings applicationWebhookSettings
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &settings) != nil || fault.fired.Load() != (attempt < 2) {
			t.Fatalf("attempt %d returned %d, count failure %t", attempt, w.Code, fault.fired.Load())
		}
		if !settings.Enabled || !settings.SigningEnabled || settings.SecretPrefix == "" || (settings.Secret != "") != (attempt == 0) {
			t.Fatalf("attempt %d expected signing enabled and a key only on the first save", attempt)
		}
		if attempt == 0 && w.Header().Get("Cache-Control") != "no-store" {
			t.Error("first save must prevent caching")
		}
		if warning := w.Header().Get("Warning"); (warning != "") != (attempt < 2) || strings.Contains(warning, "signing") {
			t.Fatalf("attempt %d expected a warning only for an unavailable count", attempt)
		}
	}
}

func TestApplicationSigningReadRecovery(t *testing.T) {
	enableConnectorSecrets(t)
	repo := selectedFixtureStore(t)
	s := &server{store: repo, authDisabled: true}
	<-s.backgroundWork().stop()
	const ws = "test-workspace"
	owner := repo.DefaultViewer()
	app := domain.OAuthApplication{ID: "app-signing", ClientID: "client-signing", Name: "Fixture", CreatorID: owner.ID, WebhookEnabled: true, WebhookURL: "https://hooks.example.test/event", WebhookSecretPrefix: "existing", CreatedAt: time.Now().UTC()}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.application", "", nil, func(b *domain.Bootstrap) error {
		b.OAuthApplications = append(b.OAuthApplications, app)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ref := store.ApplicationWebhookSecretRef(app.ClientID)
	if err := repo.SetWebhookSigningSecret(t.Context(), ref, ws, "fixture"); err != nil {
		t.Fatal("seed webhook signing")
	}
	for _, manifest := range []bool{false, true} {
		for _, refuse := range []bool{true, false} {
			r := oauthClientLookupRequest(s, "PUT", "/", strings.NewReader(`{"enabled":true}`), ws, owner)
			r.SetPathValue("id", app.ID)
			r = r.WithContext(workspaceFixtureContext(r.Context()))
			fault := failSettingsRead(r.Context(), ".WebhookSigningSecret", context.DeadlineExceeded)
			if refuse {
				r = r.WithContext(fault)
			}
			handler := s.updateApplicationWebhook
			if manifest {
				handler = func(w http.ResponseWriter, r *http.Request) { s.respondManifestApplication(w, r, 200, app, "") }
			}
			w := oauthClientLookupServe(r, handler)
			if w.Code != 200 || fault.fired.Load() != refuse || (w.Header().Get("Warning") != "") != refuse {
				t.Errorf("manifest=%t refused=%t status=%d", manifest, refuse, w.Code)
			}
			if !manifest {
				var settings applicationWebhookSettings
				if json.Unmarshal(w.Body.Bytes(), &settings) != nil || !settings.SigningEnabled || settings.Secret != "" {
					t.Error("expected the existing signing settings")
				}
			}
			if value, found, err := repo.WebhookSigningSecret(t.Context(), ref); err != nil || !found || value != "fixture" {
				t.Fatal("expected unchanged signing material")
			}
		}
	}
	// A first enablement with no stored key can be retried on the saved application.
	if err := repo.DeleteWebhookSigningSecret(t.Context(), ref); err != nil {
		t.Fatal("clear fixture")
	}
	var issued int
	for attempt := range 3 {
		r := oauthClientLookupRequest(s, "PUT", "/", nil, ws, owner)
		r = r.WithContext(workspaceFixtureContext(r.Context()))
		if attempt == 0 {
			r = r.WithContext(failSettingsRead(r.Context(), ".WebhookSigningSecret", context.DeadlineExceeded))
		}
		w := httptest.NewRecorder()
		s.respondManifestApplication(w, r, http.StatusOK, app, "")
		var response manifestApplicationResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil {
			t.Fatalf("manifest update returned %d", w.Code)
		}
		if response.WebhookSecret != "" {
			issued++
		}
		if issued != min(attempt, 1) {
			t.Fatalf("attempt %d issued %d secrets in total", attempt, issued)
		}
	}
}
