package main

import (
	"maps"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestAdminActionConflicts(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace
	base := f.host.URL + "/api/workspaces/" + ws.URLKey
	member, _ := resourceAccessScaleJoin(t, f, "Member", idgen.New("member-")+"@example.test", "member")
	authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspace/preferences", map[string]string{"invitePermission": "admins"}, ws.URLKey, http.StatusOK)
	client, target := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Target", idgen.New("target-")+"@example.test")
	invites := authRequest[[]domain.Invitation](t, f.admin, http.MethodPost, base+"/invitations", map[string]any{"emails": []string{target.Email, idgen.New("other-") + "@example.test"}}, ws.URLKey, http.StatusCreated)
	authRequest[domain.WorkspaceMembership](t, client, http.MethodPost, f.host.URL+"/api/invitations/accept", map[string]string{"token": invites[0].Token}, "", http.StatusOK)
	accepted, revoked := base+"/invitations/"+invites[0].ID, base+"/invitations/"+invites[1].ID
	authRequest[any](t, f.admin, http.MethodDelete, revoked, nil, ws.URLKey, http.StatusNoContent)

	const invitation = "This invitation is no longer pending. Refresh the list."
	const status = "Member status changed. Refresh the list."
	if _, err := repo.ReissueInvitation(t.Context(), invites[1], f.data.Viewer.ID); err == nil || err.Error() != invitation {
		t.Errorf("reissuing a previously checked invitation: %v", err)
	}
	person := base + "/members/" + target.ID
	for _, tc := range []struct{ name, method, path, want string }{
		{"resend accepted", http.MethodPost, accepted + "/resend", invitation},
		{"revoke accepted", http.MethodDelete, accepted, invitation},
		{"resend revoked", http.MethodPost, revoked + "/resend", invitation},
		{"revoke revoked", http.MethodDelete, revoked, invitation},
		{"already active", http.MethodPost, person + "/resume", status},
		{"already suspended", http.MethodPost, person + "/suspend", status},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path == person+"/suspend" {
				authRequest[any](t, f.admin, tc.method, tc.path, nil, ws.URLKey, http.StatusNoContent)
			}
			denied := authRequest[apiErrorBody](t, member, tc.method, tc.path, nil, ws.URLKey, http.StatusForbidden)
			if denied.Error != "Workspace admin access required" && denied.Error != "Your workspace role cannot perform this action" {
				t.Errorf("unexpected detail in permission error: %q", denied.Error)
			}
			got := authRequest[apiErrorBody](t, f.admin, tc.method, tc.path, nil, ws.URLKey, http.StatusConflict)
			if got.Error != tc.want {
				t.Errorf("got %q, want %q", got.Error, tc.want)
			}
		})
	}
}

func TestAdminSettingsValidation(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	key := f.data.Workspace.URLKey
	providers := f.host.URL + "/api/identity-providers"
	valid := map[string]any{"type": "oidc", "name": "SSO", "issuer": "https://id.example.test", "clientId": "test"}
	provider := authRequest[domain.IdentityProvider](t, f.admin, http.MethodPost, providers, valid, key, http.StatusCreated)
	check := func(t *testing.T, method, url string, input any, code int, want string) {
		t.Helper()
		if got := authRequest[apiErrorBody](t, f.admin, method, url, input, key, code); got.Error != want {
			t.Errorf("%s %s got %q, want %q", method, url, got.Error, want)
		}
	}
	for _, tc := range []struct {
		field string
		value any
		want  string
	}{
		{"type", "other", "Provider type must be OIDC or SAML."},
		{"name", " ", "Provider name is required."},
		{"issuer", "http://id.example.test", "The issuer or metadata URL must use HTTPS without a username or password."},
		{"clientId", "", "OIDC requires a client ID."},
		{"clientSecretEnv", "IDP_VAR", "The client secret environment variable must start with FLOW_IDP_."},
		{"domains", []string{"@example.test"}, "Discovery domains need a dot. Remove spaces, @, / and colons."},
		{"domains", []string{"example"}, "Discovery domains need a dot. Remove spaces, @, / and colons."},
		{"defaultRole", "other", "Default role must be owner, admin, member or guest."},
		{"roleMapping", map[string]string{"staff": "other"}, "Mapped roles must be owner, admin, member or guest."},
	} {
		t.Run(tc.field, func(t *testing.T) {
			input := maps.Clone(valid)
			input[tc.field] = tc.value
			check(t, http.MethodPost, providers, input, http.StatusUnprocessableEntity, tc.want)
			// Edits discard unknown role mappings.
			if tc.field != "roleMapping" {
				check(t, http.MethodPatch, providers+"/"+provider.ID, map[string]any{tc.field: tc.value}, http.StatusBadRequest, tc.want)
			}
		})
	}
	check(t, http.MethodPatch, f.host.URL+"/api/workspace/preferences", map[string]any{"allowedDomains": []string{"example"}}, http.StatusBadRequest, "Approved domains must include a dot.")
	teams := f.host.URL + "/api/workspaces/" + key + "/teams"
	team := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]string{"name": "Support", "key": "SUPT"}, key, http.StatusCreated)
	for _, invalid := range []string{"A", "ABCDEF", "2AB", "A-B"} {
		check(t, http.MethodPatch, teams+"/"+team.ID, map[string]string{"key": invalid}, http.StatusBadRequest, "Team keys must be 2–5 letters (A–Z) or digits and start with a letter.")
	}
}
