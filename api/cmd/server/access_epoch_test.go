package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// An open stream keeps the last answer about its credential while the access
// epoch of its workspace stands still, so whatever ends a session or a key, or
// changes the member or account behind it, has to move the epoch.
func TestEndingACredentialMovesTheAccessEpoch(t *testing.T) {
	f := newStreamCredentialFixture(t)
	repo, workspaceID, base := f.peers.stores[0], f.data.Workspace.ID, f.peers.first.URL
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	epoch := func(t *testing.T) string {
		t.Helper()
		epochs, err := repo.AccessEpochs(t.Context(), []string{workspaceID})
		must(t, err)
		if epochs[workspaceID].Epoch == "" {
			t.Fatal("the workspace has no access epoch")
		}
		return epochs[workspaceID].Epoch
	}
	token := func(t *testing.T, client *http.Client) string {
		t.Helper()
		origin, _ := url.Parse(base)
		for _, cookie := range client.Jar.Cookies(origin) {
			if cookie.Name == sessionCookieName {
				return cookie.Value
			}
		}
		t.Fatal("no session")
		return ""
	}
	settings := func(patch map[string]any) func(*testing.T) {
		return func(t *testing.T) {
			authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, base+"/api/workspace/preferences", patch, f.workspace, http.StatusOK)
		}
	}
	key := func(t *testing.T) (string, func(map[string]any) func(*testing.T)) {
		created := authRequest[struct{ Key domain.APIKey }](t, f.admin, http.MethodPost, base+"/api/api-keys", map[string]any{"name": fmt.Sprintf("Epoch key %d", time.Now().UnixNano()), "scopes": []string{"read"}}, f.workspace, http.StatusCreated)
		return created.Key.ID, func(patch map[string]any) func(*testing.T) {
			return func(t *testing.T) {
				authRequest[domain.APIKey](t, f.admin, http.MethodPatch, base+"/api/api-keys/"+created.Key.ID, patch, f.workspace, http.StatusOK)
			}
		}
	}
	directoryUser := func(t *testing.T) (store.SCIMUserInput, string) {
		name := idgen.New("epoch-reader-") + "@example.test"
		input := store.SCIMUserInput{ExternalID: name, UserName: name, DisplayName: "Directory reader", Email: name, Active: true}
		created, err := repo.CreateSCIMUser(t.Context(), workspaceID, input)
		must(t, err)
		f.resources.users = append(f.resources.users, created.User)
		return input, created.User.ID
	}
	application := func(t *testing.T) domain.ApplicationInstallation {
		app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, base+"/api/oauth-applications", map[string]any{"name": fmt.Sprintf("Epoch app %d", time.Now().UnixNano()), "scopes": domain.ApplicationScopes()}, f.workspace, http.StatusCreated)
		authRequest[map[string]any](t, f.admin, http.MethodPost, base+"/api/oauth-applications/"+app.ID+"/developer-token", map[string]any{"actor": "app", "scopes": []string{"read"}}, f.workspace, http.StatusOK)
		for _, installed := range authRequest[[]domain.ApplicationInstallation](t, f.admin, http.MethodGet, base+"/api/application-installations", nil, f.workspace, http.StatusOK) {
			if installed.ClientID == app.ClientID {
				return installed
			}
		}
		t.Fatal("the application is not installed")
		return domain.ApplicationInstallation{}
	}
	grant := func(t *testing.T) (string, string) {
		id, hash := idgen.New("grant_"), store.SessionHash(idgen.New("secret_"))
		now := time.Now().UTC()
		must(t, repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.epoch_grant", "", nil, func(data *domain.Bootstrap) error {
			data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: id, ClientID: "epoch-client", ClientName: "Client", UserID: f.data.Viewer.ID, Scopes: []string{"read"}, CreatedAt: now})
			data.APIKeys = append(data.APIKeys, domain.APIKey{ID: idgen.New("key_"), Name: "Grant token", SecretHash: hash, CreatorID: f.data.Viewer.ID, SubjectUserID: f.data.Viewer.ID, OAuthClientID: "epoch-client", AuthorizationID: id, Scopes: []string{"read"}, CreatedAt: now})
			return nil
		}))
		return id, hash
	}

	type change struct {
		name  string
		moves bool
		start func(*testing.T) func(*testing.T)
	}
	changes := []change{
		{"other sessions ended", true, func(t *testing.T) func(*testing.T) {
			user := f.member(t)
			f.signIn(t, user)
			current := token(t, f.signIn(t, user))
			return func(t *testing.T) { must(t, repo.RevokeOtherSessions(t.Context(), user.ID, current)) }
		}},
		{"session older than its duration", true, func(t *testing.T) func(*testing.T) {
			session := token(t, f.signIn(t, f.member(t)))
			must(t, repo.BackdateSessionForTesting(t.Context(), session, 10*24*time.Hour))
			return func(t *testing.T) {
				if repo.EnforceSessionDuration(t.Context(), session, 7) == nil {
					t.Fatal("the session is still valid")
				}
			}
		}},
		{"sign-in recorded without a second factor", true, func(t *testing.T) func(*testing.T) {
			session := token(t, f.signIn(t, f.member(t)))
			must(t, repo.SetSessionAuthentication(t.Context(), session, "password", "", true))
			return func(t *testing.T) {
				must(t, repo.SetSessionAuthentication(t.Context(), session, "password", "", false))
			}
		}},
		{"account deactivated by the directory", true, func(t *testing.T) func(*testing.T) {
			input, id := directoryUser(t)
			return func(t *testing.T) {
				input.Active = false
				_, err := repo.UpdateSCIMUser(t.Context(), workspaceID, id, input)
				must(t, err)
			}
		}},
		{"account removed by the directory", true, func(t *testing.T) func(*testing.T) {
			_, id := directoryUser(t)
			return func(t *testing.T) {
				_, err := repo.DeprovisionSCIMUser(t.Context(), workspaceID, id)
				must(t, err)
			}
		}},
		{"account erased", true, func(t *testing.T) func(*testing.T) {
			user := f.member(t)
			f.signIn(t, user)
			return func(t *testing.T) {
				must(t, repo.ErasePersonFromWorkspace(t.Context(), f.workspace, user.ID))
				must(t, repo.EraseAccount(t.Context(), user.ID))
			}
		}},
		{"role changed", true, func(t *testing.T) func(*testing.T) {
			user := f.member(t)
			return func(t *testing.T) {
				must(t, repo.UpdateMemberRole(t.Context(), workspaceID, user.ID, "guest"))
			}
		}},
		{"key scopes edited", true, func(t *testing.T) func(*testing.T) {
			_, edit := key(t)
			return edit(map[string]any{"scopes": []string{"create_issues"}})
		}},
		{"key teams edited", true, func(t *testing.T) func(*testing.T) {
			_, edit := key(t)
			return edit(map[string]any{"teamIds": []string{f.data.Teams[0].ID}, "teamRestriction": "selected"})
		}},
		{"grant revoked", true, func(t *testing.T) func(*testing.T) {
			id, _ := grant(t)
			return func(t *testing.T) {
				must(t, repo.RevokeOAuthAuthorizationRecords(t.Context(), f.workspace, id, f.data.Viewer.ID))
			}
		}},
		{"access token revoked", true, func(t *testing.T) func(*testing.T) {
			_, hash := grant(t)
			return func(t *testing.T) { must(t, repo.RevokeOAuthAccessToken(t.Context(), hash)) }
		}},
		{"application switched off", true, func(t *testing.T) func(*testing.T) {
			installed := application(t)
			return func(t *testing.T) {
				authRequest[domain.ApplicationInstallation](t, f.admin, http.MethodPatch, base+"/api/application-installations/"+installed.ID, map[string]any{"scopes": []string{"read"}, "teamIds": []string{f.data.Teams[0].ID}, "active": false}, f.workspace, http.StatusOK)
			}
		}},
		{"application removed", true, func(t *testing.T) func(*testing.T) {
			installed := application(t)
			return func(t *testing.T) {
				_, err := repo.UninstallApplication(store.ContextWithActor(t.Context(), f.data.Viewer), f.workspace, installed.ID)
				must(t, err)
			}
		}},
		{"session duration shortened", true, func(*testing.T) func(*testing.T) { return settings(map[string]any{"sessionDurationDays": 7}) }},
		// The control: this test sees an epoch that stands still.
		{"key renamed", false, func(t *testing.T) func(*testing.T) {
			_, edit := key(t)
			return edit(map[string]any{"name": fmt.Sprintf("Renamed %d", time.Now().UnixNano())})
		}},
	}
	for _, ending := range credentialEndings {
		changes = append(changes, change{ending.name, true, func(t *testing.T) func(*testing.T) {
			_, end := ending.start(f, t)
			return func(*testing.T) { end(0) }
		}})
	}
	for _, change := range changes {
		t.Run(change.name, func(t *testing.T) {
			end := change.start(t)
			before := epoch(t)
			// What the start of the case still writes must not count.
			for settled := 0; settled < 5; settled++ {
				time.Sleep(20 * time.Millisecond)
				if now := epoch(t); now != before {
					before, settled = now, 0
				}
			}
			end(t)
			if after := epoch(t); (after != before) != change.moves {
				t.Errorf("epoch %s before and %s after, want it to move: %v", before, after, change.moves)
			}
		})
	}
}
