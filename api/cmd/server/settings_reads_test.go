package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

func TestSettingsReadsSQLBudget(t *testing.T) {
	db := newScaleDatabase(t)
	seed, found := db.repo.BootstrapFor(db.key)
	if !found {
		t.Fatal("workspace fixture missing")
	}
	owner := seed.Viewer
	member := db.users[slices.IndexFunc(db.users, func(user domain.User) bool { return user.ID != owner.ID })]
	login := func(user domain.User) string {
		t.Helper()
		_, token, err := db.repo.Login(t.Context(), user.Email, scalePassword)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	ownerToken, memberToken := login(owner), login(member)
	at := time.Now().UTC()
	const (
		applicationID       = "settings-read-application"
		applicationClientID = "settings-read-client"
		appHook             = "settings-read-app"
		workspaceHook       = "settings-read-workspace"
		auditHook           = "settings-read-audit"
		retiredHook         = "settings-read-retired"
		grantedHook         = "settings-read-granted"
		privateTeam         = "settings-read-private"
		retiredTeam         = "settings-read-unjoined"
		grantedTeam         = "settings-read-joined"
		ownerKey            = "settings-read-owner-key"
		memberKey           = "settings-read-member-key"
		revokedKey          = "settings-read-revoked-key"
	)
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.settings_reads", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams,
			domain.Team{ID: privateTeam, Key: "PRV", Private: true},
			domain.Team{ID: retiredTeam, Key: "RTD", RetiredAt: &at},
			domain.Team{ID: grantedTeam, Key: "GRT", RetiredAt: &at},
		)
		data.Webhooks = []domain.Webhook{
			{ID: workspaceHook, CreatorID: owner.ID, TeamRestriction: "all", SigningEnabled: true},
			{ID: appHook, ApplicationID: applicationID, ApplicationClientID: applicationClientID, CreatorID: member.ID, ManagedBy: "application", TeamRestriction: "selected", TeamIDs: []string{privateTeam}},
			{ID: auditHook, CreatorID: owner.ID, TeamRestriction: "all", AuditLog: true},
			{ID: retiredHook, CreatorID: owner.ID, TeamRestriction: "selected", TeamIDs: []string{retiredTeam}},
			{ID: grantedHook, CreatorID: owner.ID, TeamRestriction: "selected", TeamIDs: []string{grantedTeam}},
		}
		data.WebhookFailureEvents = []domain.WebhookFailureEvent{
			{ID: "workspace-failure", WebhookID: workspaceHook, CreatedAt: at},
			{ID: "app-failure", WebhookID: appHook, CreatedAt: at},
		}
		data.OAuthApplications = []domain.OAuthApplication{{ID: applicationID, ClientID: applicationClientID, WebhookEnabled: true}}
		data.APIKeys = []domain.APIKey{
			{ID: ownerKey, CreatorID: owner.ID, TeamRestriction: "all"},
			{ID: memberKey, CreatorID: member.ID, TeamRestriction: "all", Scopes: []string{}},
			{ID: revokedKey, CreatorID: member.ID, RevokedAt: &at},
		}
		data.UserSettings[owner.ID] = domain.UserSettings{UserID: owner.ID, Language: "en-US"}
		data.UserSettings[member.ID] = domain.UserSettings{UserID: member.ID, Language: "de-DE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.SetTeamMembership(t.Context(), db.workspaceID, grantedTeam, owner.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	for _, size := range []string{"small", "enlarged"} {
		t.Run(size, func(t *testing.T) {
			if size == "enlarged" {
				if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.settings_read_noise", "", nil, func(data *domain.Bootstrap) error {
					body := strings.Repeat("unrelated fixture content ", 256)
					for i := range 100 {
						id := fmt.Sprintf("settings-noise-%d", i)
						data.Documents = append(data.Documents, domain.Document{ID: id, Title: id, Content: body, Creator: member})
						data.Passkeys = append(data.Passkeys, domain.Passkey{ID: id, UserID: member.ID, CredentialJSON: body})
						data.UserSettings[id] = domain.UserSettings{UserID: id, AgentInstructions: body}
						data.WebhookFailureEvents = append(data.WebhookFailureEvents, domain.WebhookFailureEvent{ID: id, WebhookID: retiredHook, ResponseOrError: body})
						data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: id, Description: body})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			bounded, err := db.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), db.key)
			if err != nil {
				t.Fatal(err)
			}
			for _, mode := range []struct {
				name string
				repo *store.SQLiteStore
			}{{"off", db.repo}, {"on", bounded}} {
				t.Run(mode.name, func(t *testing.T) {
					service := &server{store: mode.repo, uploadPath: t.TempDir()}
					handler := newHandler(service)
					read := func(token, path string, status int, extra settingsReadQueries) *httptest.ResponseRecorder {
						t.Helper()
						return observeSettingsRead(t, handler, mode.repo, db.config.Driver, db.key, token, path, status, extra)
					}
					noExtra := settingsReadQueries{}
					teamPolicy := settingsReadQueries{teams: 1}
					deliveryHistory := settingsReadQueries{deliveries: 1}
					list := decodeSettingsRead[[]publicapi.Webhook](t, read(ownerToken, "/api/webhooks", http.StatusOK, teamPolicy))
					if len(list) != 3 || list[0].ID != workspaceHook || list[1].ID != appHook || list[1].ManagedBy != "application" || list[2].ID != grantedHook {
						t.Fatal("webhook list changed subscription order or visibility")
					}
					page := decodeSettingsRead[connection[publicapi.Webhook]](t, read(ownerToken, "/api/webhooks?first=20", http.StatusOK, teamPolicy))
					byID := func(a, b publicapi.Webhook) int { return strings.Compare(a.ID, b.ID) }
					sortedList := slices.Clone(list)
					slices.SortFunc(sortedList, byID)
					slices.SortFunc(page.Nodes, byID)
					if !reflect.DeepEqual(page.Nodes, sortedList) {
						t.Fatal("webhook connection and array contain different subscriptions")
					}
					for _, want := range list[:2] {
						point := decodeSettingsRead[publicapi.Webhook](t, read(ownerToken, "/api/webhooks/"+want.ID, http.StatusOK, noExtra))
						if !reflect.DeepEqual(point, want) {
							t.Fatal("webhook point and array differ")
						}
					}
					read(ownerToken, "/api/webhooks/"+auditHook, http.StatusNotFound, noExtra)
					read(ownerToken, "/api/webhooks/"+retiredHook, http.StatusNotFound, teamPolicy)
					read(memberToken, "/api/webhooks", http.StatusForbidden, noExtra)
					failures := decodeSettingsRead[[]domain.WebhookFailureEvent](t, read(ownerToken, "/api/webhooks/"+appHook+"/failures", http.StatusOK, deliveryHistory))
					if len(failures) != 1 || failures[0].ID != "app-failure" {
						t.Fatal("webhook failures did not select the subscription's history")
					}
					read(ownerToken, "/api/webhooks/"+appHook+"/deliveries", http.StatusOK, deliveryHistory)
					appPath := "/api/oauth-applications/" + applicationID + "/webhook"
					app := decodeSettingsRead[applicationWebhookSettings](t, read(ownerToken, appPath, http.StatusOK, settingsReadQueries{applicationWebhook: true}))
					if app.ApplicationID != applicationID || app.Installations != 1 || !app.Enabled || app.Secret != "" {
						t.Fatal("application webhook settings did not use the selected application and its installation count")
					}
					read(memberToken, appPath, http.StatusForbidden, noExtra)
					for _, actor := range []struct {
						token, userID, language string
						keyIDs                  []string
					}{
						{ownerToken, owner.ID, "en-US", []string{ownerKey, memberKey}},
						{memberToken, member.ID, "de-DE", []string{memberKey}},
					} {
						keys := decodeSettingsRead[[]domain.APIKey](t, read(actor.token, "/api/api-keys", http.StatusOK, noExtra))
						ids := make([]string, 0, len(keys))
						for _, key := range keys {
							ids = append(ids, key.ID)
						}
						if !slices.Equal(ids, actor.keyIDs) {
							t.Fatal("API-key list returned the wrong live credentials")
						}
						settings := decodeSettingsRead[domain.UserSettings](t, read(actor.token, "/api/account/settings", http.StatusOK, noExtra))
						if settings.UserID != actor.userID || settings.Language != actor.language {
							t.Fatal("account settings returned the wrong user's preferences")
						}
					}
					if service.projectionGate.served.Load() != 0 || service.coldGate().served.Load() != 0 {
						t.Fatal("settings reads acquired a workspace projection slot")
					}
				})
			}
		})
	}
}

type settingsReadQueries struct {
	teams, deliveries  int
	applicationWebhook bool
}

func observeSettingsRead(t *testing.T, handler http.Handler, repo *store.SQLiteStore, dialect, workspace, session, path string, status int, extra settingsReadQueries) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	r.Header.Set("X-Workspace-Key", workspace)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	statements, roles, teams, deliveries := 0, 0, 0, 0
	signing, installations := 0, 0
	r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
		statements++
		switch {
		case strings.Contains(query, "FROM workspace_memberships WHERE workspace_id=? AND user_id=?"):
			roles++
		case strings.Contains(query, "FROM team_memberships WHERE workspace_id=? AND user_id=?"):
			teams++
		case strings.Contains(query, "FROM webhook_deliveries WHERE workspace_key=? AND webhook_id=?"):
			deliveries++
		case strings.Contains(query, "FROM webhook_signing_secrets WHERE ref=?"):
			signing++
		case strings.Contains(query, "COUNT(DISTINCT r.workspace_key)") && strings.Contains(query, "r.field='webhooks'"):
			installations++
		case strings.Contains(query, "FROM auth_sessions s LEFT JOIN auth_users u ON u.id=s.user_id WHERE s.token_hash=?"), strings.Contains(query, "FROM auth_sessions WHERE token_hash=?"), strings.Contains(query, "FROM auth_users WHERE id=?"),
			strings.Contains(query, "FROM auth_session_security WHERE token_hash=?"), strings.Contains(query, "r.field='identityProviders'"):
		default:
			t.Errorf("%s read unrelated SQL: %s", path, query)
		}
	}))
	clones, decodes, work := store.WorkspaceMetadataClonesForTesting(), repo.WorkspaceMetadataDecodes(), repo.MetadataWorkUsedForTesting()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s: got status %d, want %d", path, w.Code, status)
	}
	budget := 4 + extra.teams + extra.deliveries // Session and user, duration, role, sign-in policy.
	if dialect == "sqlite" {
		budget++ // Separate session and profile.
	}
	wantSigning, wantInstallations := 0, 0
	if extra.applicationWebhook {
		wantSigning = 1
		if repo.BoundedMetadataEnabled() {
			wantInstallations = 1
		}
		budget += wantSigning + wantInstallations
	}
	if repo.BoundedMetadataEnabled() {
		budget++ // Identity provider policy aggregate.
	}
	if statements > budget || roles != 1 || teams != extra.teams || deliveries != extra.deliveries || signing != wantSigning || installations != wantInstallations {
		t.Errorf("%s: SQL=%d (budget %d), workspace role=%d, teams=%d, deliveries=%d, signing=%d, installations=%d", path, statements, budget, roles, teams, deliveries, signing, installations)
	}
	if store.WorkspaceMetadataClonesForTesting() != clones || repo.WorkspaceMetadataDecodes() != decodes || repo.MetadataWorkUsedForTesting() != work {
		t.Errorf("%s cloned or decoded workspace metadata or leaked read work", path)
	}
	return w
}

func decodeSettingsRead[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var data T
	if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	return data
}
