package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/go-jose/go-jose/v4"
)

func TestEnterpriseOIDCMembershipCallback(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ctx, finish := beginMetadataOutputReads(workspaceFixtureContext(t.Context()))
		defer finish()
		ws := f.data.Workspace
		provider := domain.IdentityProvider{
			ID: idgen.New("provider-"), Type: "oidc", Name: "Workspace provider",
			Issuer: oidcProviderVerificationIssuer, ClientID: "workspace-client",
			Enabled: true, DiscoveryStatus: "verified", DefaultRole: "member",
		}
		if err := repo.MutateWorkspace(ctx, ws.URLKey, "provider.created", provider.ID, nil, func(data *domain.Bootstrap) error {
			data.IdentityProviders = append(data.IdentityProviders, provider)
			data.WorkspaceSettings.SCIMEnabled = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, user := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Member", idgen.New("member-")+"@example.test")
		if err := repo.LinkExternalIdentity(ctx, user.ID, "enterprise:"+provider.ID, provider.Issuer, user.ID, "", "{}"); err != nil {
			t.Fatal(err)
		}
		state := loginState(false)
		state.Provider = enterpriseProviderKey(ws.URLKey, provider.ID)
		idp := newLinkTestIDP(t)
		idp.claims = map[string]any{"sub": user.ID, "name": user.Name, "iss": provider.Issuer, "aud": provider.ClientID, "exp": 4102444800, "iat": 1700000000, "nonce": state.Nonce}
		tokens := http.NewServeMux()
		tokens.Handle("/issuer/token", idp.server.Config.Handler)
		tokens.HandleFunc("/issuer/keys", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &idp.key.PublicKey}}})
		})
		oidcProviderVerificationServer(t, tokens)
		s := &server{store: repo, allowedOrigin: "https://flow.example.test", externalAuth: &externalAuth{config: config.AuthConfig{AutoProvision: true}}}
		defer s.Shutdown(t.Context())
		sessions := func() int {
			t.Helper()
			items, err := repo.ListSessions(ctx, user.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			return len(items)
		}
		callback := func(call context.Context, want int) {
			t.Helper()
			before := sessions()
			req := httptest.NewRequestWithContext(call, http.MethodGet, "/api/auth/enterprise/"+provider.ID+"/callback?code=c&workspace="+ws.URLKey+"&state="+state.State, nil)
			req.SetPathValue("id", provider.ID)
			req.AddCookie(&http.Cookie{Name: externalAuthCookie, Value: encodeExternalState(state)})
			rec := httptest.NewRecorder()
			s.finishEnterpriseOIDC(rec, req)
			if rec.Code != want || hasSessionCookie(rec) != (want == http.StatusFound) {
				t.Errorf("callback = %d, session cookie = %t, want %d", rec.Code, hasSessionCookie(rec), want)
			}
			if !slices.ContainsFunc(rec.Result().Cookies(), func(c *http.Cookie) bool { return c.Name == externalAuthCookie && c.MaxAge < 0 }) {
				t.Error("callback left external state")
			}
			if want == http.StatusFound {
				before++
			}
			if got := sessions(); got != before {
				t.Errorf("sessions = %d, want %d", got, before)
			}
		}
		// The new session is committed before the authentication context is saved.
		interrupted, cancel := context.WithCancel(ctx)
		defer cancel()
		callback(store.WithSQLStatementObserver(interrupted, func(query string) {
			if strings.HasPrefix(query, "INSERT INTO auth_session_security") && strings.Contains(query, "ON CONFLICT") {
				cancel()
			}
		}), http.StatusInternalServerError)
		if interrupted.Err() == nil {
			t.Fatal("did not reach the authentication context write")
		}
		callback(ctx, http.StatusFound)
		if err := repo.UpdateMemberRole(ctx, ws.ID, user.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		callback(ctx, http.StatusFound)
		if role, status, err := repo.WorkspaceRole(ctx, ws.ID, user.ID); err != nil || role != "member" || status != "active" {
			t.Fatalf("mapped role = %s/%s, %v", role, status, err)
		}
		if err := repo.UpdateMemberRole(ctx, ws.ID, user.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		// The provider checks directory ownership after joining and before applying its role.
		suspended := false
		callback(store.WithSQLStatementObserver(ctx, func(query string) {
			if !suspended && strings.HasPrefix(query, "SELECT COUNT(*) FROM workspace_memberships m WHERE m.workspace_id=? AND m.user_id=? AND ") {
				suspended = true
				if err := repo.SuspendMember(ctx, ws.ID, user.ID); err != nil {
					t.Fatal(err)
				}
			}
		}), http.StatusForbidden)
		if role, status, err := repo.WorkspaceRole(ctx, ws.ID, user.ID); !suspended || role != "admin" || status != "suspended" || err != nil {
			t.Errorf("role after suspension = %s/%s, %v", role, status, err)
		}
		callback(ctx, http.StatusForbidden)
		s.externalAuth.config.AutoProvision = false
		callback(ctx, http.StatusForbidden)
		s.externalAuth.config.AutoProvision = true
		if err := repo.ErasePersonFromWorkspace(ctx, ws.URLKey, user.ID); err != nil {
			t.Fatal(err)
		}
		callback(ctx, http.StatusForbidden)
	}
}

func TestSuspendedApplicationClientCredentials(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ws := f.data.Workspace
		app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, f.host.URL+"/api/oauth-applications", map[string]any{"name": "Automation", "scopes": []string{"read", "write"}, "supportsClientCredentials": true}, ws.URLKey, http.StatusCreated)
		id := applicationFormToken(t, f.host, app, "read", http.StatusOK).Subject
		f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws.URLKey, id})
		ctx, finish := beginMetadataOutputReads(t.Context())
		defer finish()
		installation, err := repo.ApplicationByUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.SuspendMember(ctx, ws.ID, id); err != nil {
			t.Fatal(err)
		}
		for _, scope := range []string{"read", "read write"} {
			t.Run(scope, func(t *testing.T) {
				status := authRequestStatus(t, f.host.Client(), http.MethodPost, f.host.URL+"/api/oauth/token", map[string]string{
					"grant_type": "client_credentials", "client_id": app.ClientID, "client_secret": app.ClientSecret, "scope": scope,
				}, ws.URLKey)
				if status != http.StatusUnauthorized {
					t.Errorf("token response = %d, want 401", status)
				}
				if _, status, err := repo.WorkspaceRole(ctx, ws.ID, id); err != nil || status != "suspended" {
					t.Errorf("application membership = %s, %v", status, err)
				}
			})
		}
		installation.InstalledBy = f.data.Viewer.ID
		if _, err := repo.InstallApplication(ctx, ws.URLKey, installation, ""); err != nil {
			t.Fatal(err)
		}
		if again := applicationFormToken(t, f.host, app, "read write", http.StatusOK); again.Subject != id {
			t.Error("administrator reinstall changed application identity")
		}
	}
}

func TestSuspendedMemberInviteLink(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ws := f.data.Workspace
		client, user := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Member", idgen.New("member-")+"@example.test")
		ctx := workspaceFixtureContext(t.Context())
		if err := repo.EnsureWorkspaceMembership(ctx, ws.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		if err := repo.SuspendMember(ctx, ws.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		link := idgen.New("invite-")
		if err := repo.MutateWorkspace(ctx, ws.URLKey, "invite_link.created", "", nil, func(data *domain.Bootstrap) error {
			// Keep an explicit list so the join handler checks a new welcome delivery.
			data.Members = []domain.WorkspaceMember{{User: f.data.Viewer, Role: "owner", Status: "active", JoinedAt: ws.CreatedAt}}
			data.WorkspaceSettings.InviteLinksEnabled = true
			data.WorkspaceSettings.WelcomeMessageEnabled = true
			data.WorkspaceSettings.WelcomeMessage = "Welcome"
			data.WorkspaceInviteLink = &domain.WorkspaceInviteLink{Token: link, Enabled: true}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if status := authRequestStatus(t, client, http.MethodPost, f.host.URL+"/api/invite-links/join", map[string]string{"token": link}, ""); status != http.StatusForbidden {
			t.Errorf("join = %d, want 403", status)
		}
		data, ok := repo.BootstrapFor(ws.URLKey)
		if !ok || slices.ContainsFunc(data.Members, func(m domain.WorkspaceMember) bool { return m.User.ID == user.ID && m.Status == "active" }) {
			t.Error("expected workspace without an active member entry")
		}
		if slices.ContainsFunc(data.Notifications, func(n domain.Notification) bool { return n.RecipientID == user.ID && n.Type == "welcomeMessage" }) {
			t.Error("unexpected welcome message for the suspended member")
		}
	}
}

func TestExternalProviderEnrolment(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ctx := t.Context()
		_, member := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Member", idgen.New("member-")+"@example.test")
		if err := repo.EnsureWorkspaceMembership(ctx, f.data.Workspace.ID, member.ID); err != nil {
			t.Fatal(err)
		}
		other, err := repo.CreateWorkspace(store.ContextWithActor(ctx, f.data.Viewer), "Other", idgen.New("other-"), "us")
		if err != nil {
			t.Fatal(err)
		}
		f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
		checkTeam := func(id string, want bool) {
			t.Helper()
			roles, err := repo.TeamMemberRoles(ctx, other.Workspace.ID, other.Teams[0].ID)
			if _, found := roles[id]; err != nil || found != want {
				t.Errorf("team member = %t, want %t, %v", found, want, err)
			}
		}
		login := func(provider, email string, policy store.ExternalLinkPolicy) string {
			t.Helper()
			session, _, err := repo.LoginExternalIdentityWithPolicy(ctx, provider, "https://id.example.test", idgen.New("subject-"), "", email, "Member", "", "{}", true, policy)
			if err != nil {
				t.Fatal(err)
			}
			if email == member.Email {
				if session.User.ID != member.ID {
					t.Fatal("expected existing account")
				}
			} else {
				f.resources.users = append(f.resources.users, session.User)
			}
			return session.User.ID
		}
		local := store.ExternalLinkPolicy{MembershipWorkspaceID: f.data.Workspace.ID, TrustedEmail: true}
		for _, email := range []string{member.Email, idgen.New("new-") + "@example.test", ""} {
			id := login("enterprise:"+f.data.Workspace.ID, email, local)
			if joined, err := repo.HasWorkspaceMembership(ctx, other.Workspace.ID, id); err != nil || joined {
				t.Errorf("membership in other workspace = %t, %v", joined, err)
			}
			checkTeam(id, false)
		}
		global := store.ExternalLinkPolicy{TrustedEmail: true}
		checkTeam(login("oidc", idgen.New("global-")+"@example.test", global), true)
		checkTeam(login("saml", "", global), true)
		for _, provider := range []string{"saml", "oidc", "email"} {
			_, user := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Suspended", idgen.New("member-")+"@example.test")
			if err := repo.EnsureWorkspaceMembership(ctx, other.Workspace.ID, user.ID); err != nil {
				t.Fatal(err)
			}
			if err := repo.SuspendMember(ctx, other.Workspace.ID, user.ID); err != nil {
				t.Fatal(err)
			}
			checkTeam(user.ID, false)
			if provider == "email" {
				_, _, err = repo.LoginExternal(ctx, user.Email, user.Name, "", true)
			} else {
				_, _, err = repo.LoginExternalIdentityWithPolicy(ctx, provider, "https://id.example.test", user.ID, "", user.Email, user.Name, "", "{}", true, global)
			}
			if err != nil {
				t.Fatal(err)
			}
			checkTeam(user.ID, false)
			if _, status, err := repo.WorkspaceRole(ctx, other.Workspace.ID, user.ID); status != "suspended" || err != nil {
				t.Errorf("%s membership = %s, %v", provider, status, err)
			}
		}
	}
}
