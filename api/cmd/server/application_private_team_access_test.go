package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// These tests pin how installed applications reach private teams, as measured in the reference app on
// 2026-12-04 with an OAuth application's own tokens against its public API:
//
//   - actor=user: the consent screen offers no team choice; the token reads what the authorizing user can read,
//     live (a private team the user creates or joins later is readable at once, one the user leaves is not).
//   - actor=app: the consent screen and the installed application's page offer "All public teams" (default),
//     "All public teams and select other teams…", "Only select teams…" and "No team access". A private team is
//     reached only when an admin selects it (even when the installer is one of its members), a private team created
//     after the install is not added, and the installer leaving a granted team does not change the app's access.
//     "No team access" leaves the app user with no teams at all.
//   - client_credentials on an installed application keeps the team access an admin chose.

func applicationStatus(t *testing.T, base, token, method, path, body string) int {
	t.Helper()
	request, _ := http.NewRequest(method, base+path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}

func applicationVisibleTeams(t *testing.T, base, token string) []string {
	t.Helper()
	request, _ := http.NewRequest("GET", base+"/api/bootstrap", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("bootstrap: %d", response.StatusCode)
	}
	var data domain.Bootstrap
	if err := json.NewDecoder(response.Body).Decode(&data); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, team := range data.Teams {
		ids = append(ids, team.ID)
	}
	return ids
}

func TestApplicationPrivateTeamAccessFollowsInstallationNotInstaller(t *testing.T) {
	s, host, admin, data := applicationHTTPFixture(t)
	workspace, public := data.Workspace.URLKey, data.Teams[0].ID
	privateA := authRequest[domain.Team](t, admin, "POST", host.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Private A", "key": "PRA", "private": true}, "", 201)
	issueA := authRequest[domain.Issue](t, admin, "POST", host.URL+"/api/issues", map[string]any{"title": "Private A issue", "teamId": privateA.ID}, workspace, 201)
	app := authRequest[domain.OAuthApplication](t, admin, "POST", host.URL+"/api/oauth-applications", map[string]any{"name": "Integration", "scopes": []string{"read", "write"}, "supportsClientCredentials": true}, workspace, 201)
	// Reference: a client_credentials token "has access to all public teams in the workspace".
	machine := applicationFormToken(t, host, app, "read write", 200)
	personal := authRequest[applicationTokenResponse](t, admin, "POST", host.URL+"/api/oauth-applications/"+app.ID+"/developer-token", map[string]any{"actor": "user", "scopes": []string{"read", "write"}}, workspace, 200)
	readable := func(token, issueID string) bool {
		return applicationStatus(t, host.URL, token, "GET", "/api/issue-records/"+issueID, "") == 200
	}

	// Reference: "All public teams" does not include a private team the installer is a member of; the user actor does.
	if teams := applicationVisibleTeams(t, host.URL, machine.Token); slices.Contains(teams, privateA.ID) || !slices.Contains(teams, public) || readable(machine.Token, issueA.ID) {
		t.Fatalf("all-public app reached the installer's private team: %v", teams)
	}
	if !readable(personal.Token, issueA.ID) {
		t.Fatal("user-actor token lost the installer's private team")
	}

	// Reference: a private team created after the install is not granted to the app; the user actor reads it at once.
	privateB := authRequest[domain.Team](t, admin, "POST", host.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Private B", "key": "PRB", "private": true}, "", 201)
	issueB := authRequest[domain.Issue](t, admin, "POST", host.URL+"/api/issues", map[string]any{"title": "Private B issue", "teamId": privateB.ID}, workspace, 201)
	if teams := applicationVisibleTeams(t, host.URL, machine.Token); slices.Contains(teams, privateB.ID) || readable(machine.Token, issueB.ID) {
		t.Fatalf("new private team was granted to the app: %v", teams)
	}
	if !readable(personal.Token, issueB.ID) {
		t.Fatal("user-actor token cannot read the installer's new private team")
	}

	installations := authRequest[[]domain.ApplicationInstallation](t, admin, "GET", host.URL+"/api/application-installations", nil, workspace, 200)
	index := slices.IndexFunc(installations, func(item domain.ApplicationInstallation) bool { return item.ClientID == app.ClientID })
	if index < 0 || !installations[index].AllPublicTeams || len(installations[index].TeamIDs) != 0 {
		t.Fatalf("client_credentials install is not all public teams: %+v", installations)
	}
	installation := installations[index]
	configure := func(allPublic bool, teamIDs []string, status int) {
		t.Helper()
		next := installation
		next.AllPublicTeams, next.TeamIDs = allPublic, teamIDs
		authRequest[map[string]any](t, admin, "PATCH", host.URL+"/api/application-installations/"+installation.ID, next, workspace, status)
	}

	// Reference: the admin grants a private team with "All public teams and select other teams…"; the new private
	// team B stays out until it is selected too.
	configure(true, []string{privateA.ID}, 200)
	if teams := applicationVisibleTeams(t, host.URL, machine.Token); !slices.Contains(teams, privateA.ID) || !slices.Contains(teams, public) || slices.Contains(teams, privateB.ID) || !readable(machine.Token, issueA.ID) || readable(machine.Token, issueB.ID) {
		t.Fatalf("selected private team: %v", teams)
	}

	// Reference: the installer leaving the granted team leaves the app's access unchanged; the user actor loses it.
	other, _, err := s.store.Register(t.Context(), "Second owner", "second-owner@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.EnsureWorkspaceMembership(t.Context(), data.Workspace.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	authRequest[map[string]any](t, admin, "PUT", host.URL+"/api/workspaces/"+workspace+"/teams/"+privateA.ID+"/members/"+other.ID, map[string]any{"member": true, "role": "owner"}, workspace, 204)
	authRequest[map[string]any](t, admin, "PUT", host.URL+"/api/workspaces/"+workspace+"/teams/"+privateA.ID+"/members/"+data.Viewer.ID, map[string]any{"member": false}, workspace, 204)
	if !readable(machine.Token, issueA.ID) {
		t.Fatal("the app lost a granted private team when its installer left it")
	}
	if readable(personal.Token, issueA.ID) {
		t.Fatal("user-actor token still reads a private team its user left")
	}

	// Reference: client_credentials on the installed application keeps the admin's team selection.
	renewed := applicationFormToken(t, host, app, "read write", 200)
	if !readable(renewed.Token, issueA.ID) || readable(renewed.Token, issueB.ID) {
		t.Fatal("client_credentials reset the installation's team access")
	}

	// Reference: "Only select teams…" drops the public teams.
	configure(false, []string{privateB.ID}, 200)
	if teams := applicationVisibleTeams(t, host.URL, renewed.Token); !slices.Equal(teams, []string{privateB.ID}) {
		t.Fatalf("only select teams: %v", teams)
	}

	// Reference: "No team access" is accepted and leaves the app with no teams.
	configure(false, []string{}, 200)
	if teams := applicationVisibleTeams(t, host.URL, renewed.Token); len(teams) != 0 || readable(renewed.Token, issueB.ID) {
		t.Fatalf("no team access still reaches teams: %v", teams)
	}
	if status := applicationStatus(t, host.URL, renewed.Token, "POST", "/api/issues", `{"title":"No access","teamId":"`+public+`"}`); status != 403 {
		t.Fatalf("app without team access created an issue: %d", status)
	}
}

// Reference: the actor=app consent screen offers "No team access" for a first install.
func TestApplicationConsentAcceptsNoTeamAccess(t *testing.T) {
	_, host, admin, data := applicationHTTPFixture(t)
	registered := authRequest[domain.OAuthClient](t, admin, "POST", host.URL+"/oauth/register", map[string]any{"client_name": "No teams worker", "redirect_uris": []string{"https://example.test/callback"}, "token_endpoint_auth_method": "none"}, "", 201)
	verifier := strings.Repeat("n", 48)
	digest := sha256.Sum256([]byte(verifier))
	input := map[string]any{"actor": "app", "clientId": registered.ClientID, "redirectUri": registered.RedirectURIs[0], "responseType": "code", "scope": "read", "codeChallenge": base64.RawURLEncoding.EncodeToString(digest[:]), "codeChallengeMethod": "S256", "workspaceKey": data.Workspace.URLKey, "approve": true}
	// Without any team choice the first install is still refused.
	authRequest[map[string]any](t, admin, "POST", host.URL+"/api/oauth/authorization-request", input, "", 403)
	input["noTeamAccess"] = true
	decision := authRequest[map[string]string](t, admin, "POST", host.URL+"/api/oauth/authorization-request", input, "", 200)
	redirect, err := url.Parse(decision["redirect"])
	if err != nil || redirect.Query().Get("code") == "" {
		t.Fatal("missing authorization code")
	}
	tokens := postOAuthForm[struct {
		AccessToken string `json:"access_token"`
	}](t, host.URL+"/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {redirect.Query().Get("code")}, "client_id": {registered.ClientID}, "redirect_uri": {registered.RedirectURIs[0]}, "code_verifier": {verifier}}, 200)
	if teams := applicationVisibleTeams(t, host.URL, tokens.AccessToken); len(teams) != 0 {
		t.Fatalf("no-team-access install reaches teams: %v", teams)
	}
}

// An application's managed webhook follows its installation's team access: a private team is delivered only once
// granted, a private team created later is not, and "No team access" delivers no team's events (the reference's
// app user with no teams reads nothing, so its webhook must not carry any team's data either).
func TestApplicationWebhookFollowsInstallationTeamAccess(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{91}, 32)))
	s, host, admin, data := applicationHTTPFixture(t)
	oldSlots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = oldSlots })
	workspace, public := data.Workspace.URLKey, data.Teams[0].ID
	privateA := authRequest[domain.Team](t, admin, "POST", host.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Private A", "key": "PRA", "private": true}, "", 201)
	app := authRequest[domain.OAuthApplication](t, admin, "POST", host.URL+"/api/oauth-applications", map[string]any{"name": "Hooked", "scopes": []string{"read"}, "supportsClientCredentials": true}, workspace, 201)
	authRequest[map[string]any](t, admin, "PUT", host.URL+"/api/oauth-applications/"+app.ID+"/webhook", map[string]any{"enabled": true, "url": "https://hooks.example.test/app", "resourceTypes": []string{"Issue"}}, workspace, 200)
	applicationFormToken(t, host, app, "read", 200)
	privateB := authRequest[domain.Team](t, admin, "POST", host.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Private B", "key": "PRB", "private": true}, "", 201)
	installations := authRequest[[]domain.ApplicationInstallation](t, admin, "GET", host.URL+"/api/application-installations", nil, workspace, 200)
	index := slices.IndexFunc(installations, func(item domain.ApplicationInstallation) bool { return item.ClientID == app.ClientID })
	if index < 0 {
		t.Fatal("application not installed")
	}
	installation := installations[index]
	sequence := 0
	delivered := func(allPublic bool, teamIDs []string) map[string]bool {
		t.Helper()
		next := installation
		next.AllPublicTeams, next.TeamIDs = allPublic, teamIDs
		authRequest[map[string]any](t, admin, "PATCH", host.URL+"/api/application-installations/"+installation.ID, next, workspace, 200)
		s.reconcileApplicationWebhooks(t.Context(), workspace)
		metadata, _ := s.store.WorkspaceMetadata(workspace)
		hook := domain.Webhook{}
		for _, item := range metadata.Webhooks {
			if item.ManagedBy == "application" && item.ApplicationClientID == app.ClientID {
				hook = item
			}
		}
		if hook.ID == "" {
			t.Fatal("no managed webhook for the installation")
		}
		got := map[string]bool{}
		for name, team := range map[string]string{"public": public, "privateA": privateA.ID, "privateB": privateB.ID} {
			sequence++
			eventID := hook.ID + "-event-" + name + "-" + time.Now().Format("150405.000000000") + "-" + string(rune('a'+sequence))
			s.enqueueWebhookEvent(t.Context(), workspace, []domain.Webhook{hook}, webhookEvent{
				eventID: eventID, eventType: "issue.updated", resource: "issues", legacy: "issues", action: "update", createdAt: time.Now().UTC(),
				data: json.RawMessage(`{"id":"` + eventID + `"}`), payload: json.RawMessage(`{"teamId":"` + team + `"}`), teamIDs: []string{team},
			})
			page, err := s.store.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: workspace, WebhookID: hook.ID, Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			got[name] = slices.ContainsFunc(page.Items, func(item domain.WebhookDelivery) bool { return item.EventID == eventID })
		}
		return got
	}
	if got := delivered(true, []string{privateA.ID}); !got["public"] || !got["privateA"] || got["privateB"] {
		t.Fatalf("public teams and selected private team: %v", got)
	}
	if got := delivered(false, []string{privateB.ID}); got["public"] || got["privateA"] || !got["privateB"] {
		t.Fatalf("only select teams: %v", got)
	}
	if got := delivered(false, []string{}); got["public"] || got["privateA"] || got["privateB"] {
		t.Fatalf("no team access still delivers team events: %v", got)
	}
}
