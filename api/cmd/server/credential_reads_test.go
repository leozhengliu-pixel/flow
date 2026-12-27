package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
	f.gitlab.refresh["fixture"] = true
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
