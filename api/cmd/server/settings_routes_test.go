package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// TestSettingsRouteAccess must also pass on 8b94fe546. The credential tests
// cover owner and read-only key behavior. Here a different admin and that
// admin's write-scoped key read the same settings as a member and a guest.
func TestSettingsRouteAccess(t *testing.T) {
	enableConnectorSecrets(t)
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws, handler := f.data.Workspace.URLKey, f.host.Config.Handler
	session := func(role string) func(*http.Request) {
		client, _ := resourceAccessScaleJoin(t, f, "Settings "+role, idgen.New("settings-"+role+"-")+"@example.test", role, f.data.Teams[0].ID)
		return outageCookie(ws, sessionTokenOf(t, client, f.host.URL))
	}
	member, guest, admin := session("member"), session("guest"), session("admin")
	owner := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	app := outageResponse[domain.OAuthApplication](t, handler, outageRequest{"POST", "/api/oauth-applications", `{"name":"Settings","scopes":["read"]}`, owner}, 201)
	base := "/api/oauth-applications/" + app.ID
	token := outageResponse[applicationTokenResponse](t, handler, outageRequest{"POST", base + "/developer-token", `{"actor":"app","scopes":["read"]}`, owner}, 200)
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws, token.Subject})
	secret, err := randomWebhookSecret()
	if err != nil || repo.SetWebhookSigningSecret(t.Context(), store.ApplicationWebhookSecretRef(app.ClientID), ws, secret) != nil {
		t.Fatal("could not store webhook fixture")
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.settings_routes", "", nil, func(data *domain.Bootstrap) error {
		data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{
			ID: "provider", Provider: "gitlab", Status: "connected",
			Config: map[string]string{"memberOAuthApplicationId": app.ClientID, "memberOAuthConfigured": "true", "secret": "redact"},
		})
		return nil
	}); err != nil {
		t.Fatal("could not store integration fixture")
	}
	key := outageResponse[struct{ Secret string }](t, handler, outageRequest{"POST", "/api/api-keys", `{"name":"Settings writer","scopes":["write"]}`, admin}, 201)
	principals := []struct {
		name    string
		headers func(*http.Request)
	}{
		{"member", member}, {"guest", guest}, {"admin", admin},
		{"write key", func(r *http.Request) {
			r.Header.Set("X-Workspace-Key", ws)
			outageBearer(key.Secret)(r)
		}},
	}
	for _, route := range []struct {
		path       string
		status     [4]int // member, guest, admin, write key
		adminField string
	}{
		{base + "/webhook/secret", [4]int{403, 403, 200, 403}, "secret"},
		{base + "/installs", [4]int{403, 403, 200, 401}, ""},
		{base + "/failures", [4]int{403, 403, 200, 401}, ""},
		{base + "/sync-groups", [4]int{403, 403, 200, 401}, ""},
		{base + "/developer-token", [4]int{403, 403, 200, 403}, "access_token"},
		{"/api/identity-providers", [4]int{403, 403, 200, 401}, ""},
		{"/api/integrations", [4]int{200, 200, 200, 200}, ""},
		{"/api/integrations/gitlab/provider/oauth-application", [4]int{200, 200, 200, 200}, ""},
	} {
		for i, actor := range principals {
			t.Run(actor.name+route.path, func(t *testing.T) {
				body := outageResponse[any](t, handler, outageRequest{"GET", route.path, "", actor.headers}, route.status[i])
				want := ""
				if actor.name == "admin" {
					want = route.adminField
				}
				var check func(any, string)
				check = func(value any, expected string) {
					switch v := value.(type) {
					case map[string]any:
						for _, field := range []string{"secret", "access_token", "clientSecret", "webhookSecret"} {
							if _, present := v[field]; present != (field == expected) {
								t.Errorf("unexpected presence of %s field", field)
							}
						}
						for _, child := range v {
							check(child, "")
						}
					case []any:
						for _, child := range v {
							check(child, "")
						}
					}
				}
				if _, object := body.(map[string]any); want != "" && !object {
					t.Fatal("missing credential response object")
				}
				check(body, want)
			})
		}
	}
}
