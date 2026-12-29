package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestAuthenticationPolicyDifferential(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21_sw2.auth", "", nil, func(data *domain.Bootstrap) error {
			data.IdentityProviders = make([]domain.IdentityProvider, 75)
			for i := range data.IdentityProviders {
				data.IdentityProviders[i] = domain.IdentityProvider{ID: fmt.Sprintf("sw2-provider-%d", i), Enabled: true, Enforced: true, Issuer: fmt.Sprintf("https://idp.example.test/%d///", i)}
			}
			data.IdentityProviders[0].Name = strings.Repeat("large ignored provider name ", 15000)
			data.IdentityProviders[1].Enabled = false
			data.IdentityProviders[2].Enforced = false
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			for _, settings := range []domain.WorkspaceSettings{
				{EmailAuthEnabled: true, GoogleAuthEnabled: true},
				{DisableAdminBypass: true, EmailAuthEnabled: true, GoogleAuthEnabled: true},
				{DisableAdminBypass: true, RequireTwoFactor: true, EmailAuthEnabled: true, GoogleAuthEnabled: true},
				{DisableAdminBypass: true},
			} {
				for _, auth := range []domain.ChatIdentity{
					{AuthProvider: "password"},
					{AuthProvider: "legacy"},
					{AuthProvider: "google"},
					{AuthProvider: "enterprise:sw2-provider-74"},
					{AuthProvider: "enterprise:SW2-provider-74"},
					{AuthProvider: "enterprise:sw2-provider-1"},
					{AuthProvider: "enterprise:sw2-provider-2"},
					{AuthProvider: "oidc", AuthIssuer: "https://idp.example.test/74"},
					{AuthProvider: "saml", AuthIssuer: "https://idp.example.test/74////"},
					{AuthProvider: "oidc", AuthIssuer: "https://IDP.example.test/74"},
				} {
					var outcomes []any
					for _, s := range []*server{{store: repo}, {store: f.probe}} {
						r, w := f.request(user, key, nil), httptest.NewRecorder()
						auth.UserID = user.ID
						r = r.WithContext(withChatIdentityAuthentication(r.Context(), auth))
						role, _, err := repo.WorkspaceRole(t.Context(), f.data.Workspace.ID, user.ID)
						if err != nil {
							t.Fatal(err)
						}
						allowed := s.authorizeAuthenticationPolicy(w, r, domain.Bootstrap{WorkspaceSettings: settings}, role)
						outcomes = append(outcomes, []any{allowed, w.Code, policyDifferentialResponse(t, w, false)})
					}
					if !reflect.DeepEqual(outcomes[0], outcomes[1]) {
						t.Fatalf("auth %s/%s settings=%+v: %s", auth.AuthProvider, auth.AuthIssuer, settings, policyFirstDifference(outcomes[0], outcomes[1]))
					}
				}
			}
		})
		if f.probe.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("authentication policy decoded full workspace metadata")
		}
		for _, s := range []*server{{store: repo}, {store: f.probe}} {
			r, w := f.request(f.data.Viewer, nil, nil), httptest.NewRecorder()
			r.Header.Set("X-Workspace-Key", workspace+"-missing")
			r = r.WithContext(withChatIdentityAuthentication(r.Context(), domain.ChatIdentity{UserID: f.data.Viewer.ID, AuthProvider: "password"}))
			if s.authorizeAuthenticationPolicy(w, r, domain.Bootstrap{}, "member") || w.Code != http.StatusForbidden {
				t.Fatalf("missing workspace policy: %d %s", w.Code, w.Body.String())
			}
		}
	}
}

func TestJoinedSignInDifferential(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	_, token := (documentSaves{host: f.host}).session(f.admin)
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	ctx := t.Context()
	wantRole, wantStatus, err := repo.WorkspaceRole(ctx, f.data.Workspace.ID, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, evidence := range []string{"password", "mfa", "missing"} {
		if evidence == "missing" {
			if _, err := db.ExecContext(ctx, pinnedRequestRebind(config.Driver, "DELETE FROM auth_session_security WHERE token_hash=?"), store.SessionHash(token)); err != nil {
				t.Fatal(err)
			}
		} else if err := repo.SetSessionAuthentication(ctx, token, "password", "", evidence == "mfa"); err != nil {
			t.Fatal(err)
		}
		want, err := repo.SessionAuthentication(ctx, token)
		if err != nil || evidence == "missing" && want.Provider != "legacy" {
			t.Fatalf("reference evidence %s: %v", evidence, err)
		}
		for _, document := range []bool{false, true} {
			calls := 0
			traced := store.WithSQLStatementObserver(ctx, func(string) { calls++ })
			auth, role, status, err := repo.EnforceReadSession(traced, token, 30, f.data.Workspace.ID, f.data.Viewer.ID, document)
			wantCalls := 1
			if config.Driver == "sqlite" {
				wantCalls = 2
				if document {
					wantCalls++
				}
			}
			if err != nil || calls != wantCalls || !reflect.DeepEqual(auth, want) || document && (role != wantRole || status != wantStatus) {
				t.Fatalf("document=%t evidence=%s reads=%d role=%q status=%q err=%v", document, evidence, calls, role, status, err)
			}
			for _, role := range []string{"owner", "admin", "member", "guest", "app"} {
				for _, settings := range []domain.WorkspaceSettings{
					{EmailAuthEnabled: true, GoogleAuthEnabled: true}, {EmailAuthEnabled: true},
					{EmailAuthEnabled: true, GoogleAuthEnabled: true, RequireTwoFactor: true}, {DisableAdminBypass: true},
				} {
					data := domain.Bootstrap{Workspace: f.data.Workspace, WorkspaceSettings: settings}
					r := scaleSmallReadRequest(f, "/api/issue-records")
					old, joined := httptest.NewRecorder(), httptest.NewRecorder()
					allowed := f.service.authorizeAuthenticationPolicy(old, r, data, role)
					if got := f.service.authorizeSignIn(joined, r, data, role, &auth); got != allowed || joined.Code != old.Code || joined.Body.String() != old.Body.String() {
						t.Fatalf("policy answer changed for %s/%s, settings %+v", role, evidence, settings)
					}
				}
			}
		}
	}
}
