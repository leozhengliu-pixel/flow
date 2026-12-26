package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewjam/saml/samlsp"

	"flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/go-jose/go-jose/v4"
)

func interruptSessionRead(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	t.Cleanup(cancel)
	reached := false
	t.Cleanup(func() {
		if !reached {
			t.Error("did not reach the account read")
		}
	})
	return store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "m.role,m.joined_at FROM workspace_memberships") {
			reached = true
			<-ctx.Done()
		}
		if strings.HasPrefix(query, "INSERT INTO auth_sessions") || outageInWriter("recordSignInFailure") {
			t.Error("interrupted sign-in reached a session insert or failure audit")
		}
	})
}

func TestProviderSessionAccountOutage(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		user := f.data.Viewer
		e := newLinkTestEnvWithStore(t, repo)
		defer e.s.Shutdown(t.Context())
		e.s.externalAuth.config.AutoProvision = false
		for _, method := range []string{"oidc", "saml"} {
			t.Run(method, func(t *testing.T) {
				before, err := repo.ListSessions(t.Context(), user.ID, "")
				if err != nil {
					t.Fatal(err)
				}
				call := interruptSessionRead(t, t.Context())
				var w *httptest.ResponseRecorder
				if method == "oidc" {
					w = e.callbackContext(call, map[string]any{"sub": user.ID, "email": user.Email, "email_verified": true}, loginState(false), "")
				} else {
					call = samlsp.ContextWithSession(call, samlsp.JWTSessionClaims{Attributes: samlsp.Attributes{"email": {user.Email}, "uid": {user.ID}}})
					w = httptest.NewRecorder()
					e.s.finishSAML(w, httptest.NewRequestWithContext(call, http.MethodGet, "/api/auth/saml/complete", nil))
				}
				if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || hasSessionCookie(w) {
					t.Errorf("provider returned %d, want busy without a session", w.Code)
				}
				if after, err := repo.ListSessions(t.Context(), user.ID, ""); err != nil || len(after) != len(before) {
					t.Error("interrupted provider sign-in changed sessions", err)
				}
				if len(e.identities(t, user.ID)) != 0 {
					t.Error("interrupted provider sign-in linked an identity")
				}
			})
		}
	}
}

func TestProviderSignInCommitReply(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		user := f.data.Viewer
		for _, cause := range []error{context.Canceled, sql.ErrTxDone} {
			_, token, err := repo.LoginExternal(t.Context(), user.Email, user.Name, "", false)
			if err != nil || token == "" {
				t.Fatal("provider sign-in", err)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/callback", nil)
			f.service.refuseExternalSession(w, r, token, errors.Join(store.ErrCommitOutcomeUnknown, cause), http.StatusForbidden, "could not apply identity role")
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), unconfirmedChangeMessage) {
				t.Errorf("provider sign-in with %v returned %d, want unconfirmed 503 without retry", cause, w.Code)
			}
			if valid, err := repo.SessionValid(t.Context(), token, user.ID); err != nil || valid {
				t.Error("provider session cleanup", err)
			}
		}
	}
}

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
		callback(interruptSessionRead(t, ctx), http.StatusServiceUnavailable)
		// The new session is committed before the workspace admits it.
		interrupted, cancel := context.WithCancel(ctx)
		defer cancel()
		callback(store.WithSQLStatementObserver(interrupted, func(string) {
			if calledFrom(".EnsureWorkspaceMembership") {
				cancel()
			}
		}), http.StatusInternalServerError)
		if interrupted.Err() == nil {
			t.Fatal("did not reach the membership check")
		}
		callback(ctx, http.StatusFound)
		s.externalAuth.config.AutoProvision = false
		roleCtx, cancelRole := context.WithTimeout(ctx, time.Second)
		defer cancelRole()
		reachedRole := false
		callback(store.WithSQLStatementObserver(roleCtx, func(query string) {
			if strings.Contains(query, "role,status FROM workspace_memberships") {
				reachedRole = true
				<-roleCtx.Done()
			}
		}), http.StatusServiceUnavailable)
		if !reachedRole {
			t.Fatal("did not reach the invitation check")
		}
		s.externalAuth.config.AutoProvision = true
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
		ownership, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		checked := false
		callback(store.WithSQLStatementObserver(ownership, func(query string) {
			if calledFrom(".IsSCIMManagedMember") {
				checked = true
				<-ownership.Done()
			}
			if calledFrom(".UpdateProviderRole") {
				t.Error("role mapping started without a directory answer")
			}
		}), http.StatusServiceUnavailable)
		if !checked {
			t.Fatal("directory ownership was not checked")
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
		request := outageRequest{http.MethodPost, "/api/invite-links/join", outageFixtureJSON(t, map[string]string{"token": link}), nil}
		asUser := context.WithValue(ctx, authUserContextKey{}, user)
		w := serveAtWriterRead(t, asUser, http.HandlerFunc(f.service.joinOrganization), request, "joinOrganization", "SELECT role,status FROM workspace_memberships", func() {
			if outageInWriter("MutateWorkspaceWithAggregate") {
				t.Error("membership read inside workspace mutation")
			}
		})
		if w.Code != http.StatusForbidden {
			t.Errorf("suspended join returned %d", w.Code)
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

func TestGlobalOIDCRoleAfterSuspension(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ctx, finish := beginMetadataOutputReads(workspaceFixtureContext(t.Context()))
		defer finish()
		e := newLinkTestEnvWithStore(t, repo)
		defer e.s.Shutdown(t.Context())
		e.s.externalAuth.config.OIDC.RoleClaim = "group"
		e.s.externalAuth.config.OIDC.RoleMapping = map[string]string{"staff": "admin"}
		_, user := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Member", idgen.New("member-")+"@example.test")
		if err := repo.LinkExternalIdentity(ctx, user.ID, "oidc", linkTestIssuer, user.ID, "", "{}"); err != nil {
			t.Fatal(err)
		}
		workspaces := []string{f.data.Workspace.ID}
		for range 2 {
			data, err := repo.CreateWorkspace(store.ContextWithActor(ctx, f.data.Viewer), "Other", idgen.New("other-"), "us")
			if err != nil {
				t.Fatal(err)
			}
			f.resources.workspaces = append(f.resources.workspaces, data.Workspace.URLKey)
			workspaces = append(workspaces, data.Workspace.ID)
		}
		for _, ws := range workspaces {
			if err := repo.EnsureWorkspaceMembership(ctx, ws, user.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := repo.SuspendMember(ctx, workspaces[0], user.ID); err != nil {
			t.Fatal(err)
		}
		// Suspend one of the listed memberships just before its role check.
		suspended := false
		call := store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
			if !suspended && strings.HasPrefix(query, "SELECT role,status FROM workspace_memberships") && len(args) == 2 && args[0] == workspaces[1] && args[1] == user.ID {
				suspended = true
				if err := repo.SuspendMember(ctx, workspaces[1], user.ID); err != nil {
					t.Fatal(err)
				}
			}
		})
		w := e.callbackContext(call, map[string]any{"sub": user.ID, "name": user.Name, "group": "staff"}, loginState(false), "")
		if !suspended || w.Code != http.StatusFound || !hasSessionCookie(w) {
			t.Errorf("global sign-in returned %d, suspended during sign-in = %t, session = %t", w.Code, suspended, hasSessionCookie(w))
		}
		for index, ws := range workspaces {
			wantRole, wantStatus := "member", "suspended"
			if index == 2 {
				wantRole, wantStatus = "admin", "active"
			}
			if role, status, err := repo.WorkspaceRole(ctx, ws, user.ID); err != nil || role != wantRole || status != wantStatus {
				t.Errorf("workspace %d: %s/%s, %v, want %s/%s", index, role, status, err, wantRole, wantStatus)
			}
		}
	}
}

func TestApplicationCredentialRetry(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	newApp := func(name string) (domain.OAuthApplication, outageRequest) {
		app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, f.host.URL+"/api/oauth-applications", map[string]any{"name": name, "scopes": []string{"read"}, "supportsClientCredentials": true}, ws, http.StatusCreated)
		return app, outageOAuth("/oauth/token", url.Values{"grant_type": {"client_credentials"}, "scope": {"read"}}, app.ClientID, app.ClientSecret)
	}
	app, request := newApp("Automation")
	id := applicationFormToken(t, f.host, app, "read", http.StatusOK).Subject
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws, id})
	handler := f.host.Config.Handler
	statements := 0
	ctx := store.WithSQLStatementObserver(t.Context(), func(string) { statements++ })
	if w := request.serve(ctx, handler); w.Code != http.StatusOK || statements == 0 {
		t.Fatalf("same-scope token returned %d with %d statements", w.Code, statements)
	}
	t.Logf("same-scope token request: %d SQL statements", statements)
	if config.Driver == "sqlite" {
		return
	}
	db := rtSQL(t, config)
	defer db.Close()
	query := "SELECT user_id FROM application_installations WHERE user_id=? FOR UPDATE"
	if strings.HasPrefix(config.Driver, "postgres") {
		query = strings.Replace(query, "?", "$1", 1)
	}
	for _, name := range []string{"busy", "released"} {
		t.Run(name, func(t *testing.T) {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var found string
			if err := tx.QueryRowContext(t.Context(), query, id).Scan(&found); err != nil {
				t.Fatal(err)
			}
			attempts := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.HasPrefix(q, "SELECT user_id FROM application_installations WHERE workspace_key=") {
					attempts++
					if name == "released" && attempts == 2 {
						if err := tx.Rollback(); err != nil {
							t.Fatal(err)
						}
					}
				}
			})
			w := request.serve(ctx, handler)
			if name == "busy" {
				if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "temporarily_unavailable") || attempts != 5 {
					t.Errorf("busy installation returned %d after %d attempts, want retryable 503 after five", w.Code, attempts)
				}
			} else if w.Code != http.StatusOK || attempts != 2 {
				t.Errorf("released installation returned %d after %d attempts", w.Code, attempts)
			}
		})
	}
	other, first := newApp("New installation")
	t.Run("installed during planning", func(t *testing.T) {
		peer, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		attempts := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if !strings.HasPrefix(q, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id IN") {
				return
			}
			attempts++
			if attempts == 1 {
				installed, err := peer.InstallApplication(t.Context(), ws, domain.ApplicationInstallation{ClientID: other.ClientID, Name: other.Name, Active: true, InstalledBy: f.data.Viewer.ID, AllPublicTeams: true, Scopes: []string{"read"}}, "")
				if err != nil {
					t.Fatal(err)
				}
				f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws, installed.UserID})
			}
		})
		if w := first.serve(ctx, handler); w.Code != http.StatusOK || attempts != 2 {
			t.Errorf("new installation returned %d after %d attempts", w.Code, attempts)
		}
	})
}

func TestProviderLinkLookupOutage(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		e := newLinkTestEnvWithStore(t, repo)
		defer e.s.Shutdown(t.Context())
		token := sessionTokenOf(t, f.admin, f.host.URL)
		user := f.data.Viewer
		claims := map[string]any{"sub": user.ID, "email": user.Email, "email_verified": true}
		for _, lookup := range []string{".authenticatedSession", ".LinkExternalIdentity"} {
			ctx := interruptStoreLookup(t, t.Context(), lookup)
			w := e.callbackContext(ctx, claims, loginState(true), token)
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), databaseUnavailableMessage) || hasSessionCookie(w) {
				t.Errorf("%s returned %d", lookup, w.Code)
			}
			if len(e.identities(t, user.ID)) != 0 {
				t.Error("failed lookup changed the identity")
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "INSERT INTO auth_identities") {
				<-ctx.Done()
			}
		})
		w := e.callbackContext(ctx, claims, loginState(true), token)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), databaseUnavailableMessage) || w.Header().Get("Retry-After") == "" || len(e.identities(t, user.ID)) != 0 {
			t.Errorf("interrupted identity insert returned %d", w.Code)
		}
		var inserting atomic.Bool
		observed := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.HasPrefix(query, "INSERT INTO auth_identities") {
				inserting.Store(true)
			}
		})
		restore := repo.SetObservedCommitAnswerForTesting(func() error {
			if inserting.Swap(false) {
				return sql.ErrConnDone
			}
			return nil
		})
		w = e.callbackContext(observed, claims, loginState(true), token)
		restore()
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), unconfirmedChangeMessage) || w.Header().Get("Retry-After") != "" || len(e.identities(t, user.ID)) != 1 {
			t.Errorf("lost identity commit reply returned %d", w.Code)
		}
		update, stop := context.WithCancel(t.Context())
		defer stop()
		update = store.WithSQLStatementObserver(update, func(query string) {
			if strings.HasPrefix(query, "UPDATE auth_identities") {
				stop()
			}
		})
		w = e.callbackContext(update, claims, loginState(true), token)
		if w.Code != http.StatusRequestTimeout || strings.Contains(w.Body.String(), unconfirmedChangeMessage) {
			t.Errorf("canceled identity update returned %d", w.Code)
		}
		w = e.callback(t, claims, loginState(true), token)
		if w.Code != http.StatusFound || len(e.identities(t, user.ID)) != 1 {
			t.Error("provider link did not recover")
		}
	}
}
