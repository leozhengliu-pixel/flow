package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestPublicReaderWorkspaceLookups(t *testing.T) {
	enableConnectorSecrets(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"access_token": "fixture"})
	}))
	t.Cleanup(provider.Close)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			resources := platformDatabaseFixtureScaleTrackResources(t, repo)
			owner := (&scaleDatabase{repo: repo}).register(t, "Reader owner")
			resources.users = append(resources.users, owner)
			prefix := idgen.New("lookup-")
			first, second := prefix+"-a", prefix+"-b"
			domainName := prefix + ".example.test"
			teams := map[string]string{}
			for _, key := range []string{first, second} {
				_, err := repo.CreateWorkspaceWith(store.ContextWithActor(t.Context(), owner), "Reader", key, "us", func(data *domain.Bootstrap) error {
					team, now := data.Teams[0], data.Workspace.CreatedAt
					teams[key] = team.ID
					data.Issues = []domain.Issue{{ID: key, Title: "One", Number: 1, Identifier: team.Key + "-1", Version: 1, State: data.States[0], Team: team, Creator: owner, CreatedAt: now, UpdatedAt: now}}
					data.Comments[key] = []domain.Comment{{ID: key + "-comment", Body: "Note", User: owner, CreatedAt: now}}
					saveSettingCollection(data, dashboardsSettingsKey, []domain.Dashboard{
						{ID: key, ShareToken: key, Widgets: []domain.DashboardWidget{{Type: "issue_count"}}},
					})
					data.IdentityProviders = []domain.IdentityProvider{
						{ID: key, Name: key, Type: "oidc", Enabled: true, DiscoveryStatus: "verified", Domains: []string{domainName, key + ".example.test"}},
						{ID: key + "-disabled", DiscoveryStatus: "verified", Domains: []string{domainName}},
						{ID: key + "-pending", Enabled: true, DiscoveryStatus: "pending", Domains: []string{domainName}},
					}
					data.EmailIntakeAddresses = []domain.EmailIntakeAddress{
						{ID: key, TeamID: team.ID, Enabled: true, VerificationState: "verified", InboundTokenHash: secretHash(key), Aliases: []domain.EmailIntakeAlias{
							{TokenHash: secretHash(key + "-alias"), ExpiresAt: now.Add(time.Hour)},
							{TokenHash: secretHash(key + "-expired"), ExpiresAt: now.Add(-time.Hour)},
						}},
						{ID: key + "-disabled", TeamID: team.ID, VerificationState: "verified", InboundTokenHash: secretHash(key + "-disabled")},
					}
					data.WorkspaceSettings.ReduceSupportPersonalInfo = key == second
					data.IntegrationConnections = []domain.IntegrationConnection{
						{ID: key, Provider: "fixture", Status: "oauth_pending", OAuthState: key, OAuthStartedAt: &now, ConnectedBy: owner.ID, Config: map[string]string{"tokenURL": provider.URL}},
						{ID: key + "-disabled", Provider: "fixture", Status: "disconnected", OAuthState: key + "-disabled"},
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				resources.workspaces = append(resources.workspaces, key)
			}

			svc := &server{store: repo}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/shared/dashboards/{token}", svc.getSharedDashboard)
			mux.HandleFunc("GET /api/auth/discovery", svc.discoverWorkspaceSSO)
			mux.HandleFunc("POST /api/email-intake/{token}/receive", svc.receiveEmailIntake)
			mux.HandleFunc("GET /api/integrations/{provider}/oauth/callback", svc.finishIntegrationOAuth)
			handler := svc.withColdMetadataRouteMux(mux, mux)

			t.Run("read failure", func(t *testing.T) {
				view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), first, second)
				if err != nil {
					t.Fatal(err)
				}
				svc.store = view
				defer func() { svc.store = repo }()
				// Call the handlers directly so the queue middleware cannot supply the 503.
				t.Run("dashboard", func(t *testing.T) {
					defer view.SetMetadataWorkLimitForTesting(1)()
					requestJSON[map[string]string](t, mux, http.MethodGet, "/api/shared/dashboards/"+first+"?workspace="+first, nil, http.StatusServiceUnavailable)
				})
				view.SetLegacyViewQueueForTesting(0, time.Minute)
				for _, tc := range []struct {
					name, method, path, body string
					status                   int
				}{
					{"discovery", http.MethodGet, "/api/auth/discovery?email=user@" + first + ".example.test", "", http.StatusServiceUnavailable},
					{"partial discovery", http.MethodGet, "/api/auth/discovery?email=user@" + domainName, "", http.StatusOK},
					{"intake", http.MethodPost, "/api/email-intake/" + first + "/receive", `{"messageId":"lookup","subject":"Received"}`, http.StatusServiceUnavailable},
					{"callback", http.MethodGet, "/api/integrations/fixture/oauth/callback?state=" + first, "", http.StatusServiceUnavailable},
				} {
					t.Run(tc.name, func(t *testing.T) {
						ctx, refused, end := store.WithLegacyViewBusyRecorder(t.Context())
						defer end()
						release := sync.OnceFunc(view.HoldLegacyViewLaneForTesting())
						defer release()
						view.SetSkeletalReadObserverForTesting(func(string) {
							if refused() {
								release()
							}
						})
						defer view.SetSkeletalReadObserverForTesting(nil)
						req := httptest.NewRequestWithContext(ctx, tc.method, tc.path, strings.NewReader(tc.body))
						req.Header.Set("Content-Type", "application/json")
						w := httptest.NewRecorder()
						mux.ServeHTTP(w, req)
						if !refused() || w.Code != tc.status {
							t.Fatalf("refused=%t, response %d %s", refused(), w.Code, w.Body)
						}
						if tc.status == http.StatusOK {
							var items []map[string]string
							if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil || len(items) != 1 || items[0]["workspace"] != second {
								t.Errorf("partial discovery = %s", w.Body)
							}
						} else if w.Header().Get("Retry-After") == "" {
							t.Error("missing Retry-After")
						}
					})
				}
			})

			t.Run("dashboard", func(t *testing.T) {
				var issues, content bool
				observe := func(query string) {
					issues = issues || strings.Contains(query, " issue_records ")
					content = content || strings.Contains(query, " workspace_content_records ")
				}
				data, ok := repo.BootstrapForContext(store.WithSQLStatementObserver(t.Context(), observe), second)
				if !ok || len(data.Issues) != 1 || len(data.Comments[second]) != 1 || !issues || !content {
					t.Fatal("missing issue or comment in bootstrap control")
				}
				path := func(token string) string { return "/api/shared/dashboards/" + token + "?workspace=" + second }
				rejected := func(token string) {
					t.Helper()
					issues, content = false, false
					// BootstrapFor uses a background context. Observe that accessor
					// too, since the request's SQL observer cannot see its queries.
					repo.SetSkeletalReadObserverForTesting(func(name string) {
						if name == "BootstrapFor" {
							issues, content = true, true
						}
					})
					defer repo.SetSkeletalReadObserverForTesting(nil)
					ctx := store.WithSQLStatementObserver(t.Context(), observe)
					req := httptest.NewRequestWithContext(ctx, http.MethodGet, path(token), nil)
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, req)
					if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"shared resource not found\"}\n" {
						t.Errorf("dashboard rejection = %d %s", w.Code, w.Body)
					}
					if issues || content {
						t.Errorf("rejected dashboard read issues=%t content=%t", issues, content)
					}
				}
				rejected(prefix + "-wrong")
				rejected(first)
				got := requestJSON[struct {
					Dashboard domain.Dashboard
					Results   []struct{ Value struct{ Count int } }
				}](t, handler, http.MethodGet, path(second), nil, http.StatusOK)
				if got.Dashboard.ID != second || len(got.Results) != 1 || got.Results[0].Value.Count != 1 {
					t.Error("wrong dashboard or issue count")
				}
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), second, "dashboard.share.updated", second, nil, func(data *domain.Bootstrap) error {
					items := settingCollection[domain.Dashboard](*data, dashboardsSettingsKey)
					items[0].ShareToken = ""
					saveSettingCollection(data, dashboardsSettingsKey, items)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				rejected(second)
			})

			checkMetadata := func(t *testing.T) {
				repo.SetSkeletalReadObserverForTesting(func(name string) {
					if name == "WorkspaceMetadata" {
						t.Error("copied all workspace metadata")
					}
				})
				t.Cleanup(func() { repo.SetSkeletalReadObserverForTesting(nil) })
			}
			t.Run("discovery", func(t *testing.T) {
				checkMetadata(t)
				for domain, keys := range map[string][]string{domainName: {first, second}, second + ".example.test": {second}, "missing." + domainName: {}} {
					got := requestJSON[[]map[string]string](t, handler, http.MethodGet, "/api/auth/discovery?email=user@"+strings.ToUpper(domain), nil, http.StatusOK)
					want := []map[string]string{}
					for _, key := range keys {
						want = append(want, map[string]string{"id": key, "name": key, "type": "oidc", "workspace": key, "startUrl": "/api/auth/enterprise/" + key + "/start?workspace=" + key})
					}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("discovery = %v, want %v", got, want)
					}
				}
			})

			t.Run("intake", func(t *testing.T) {
				checkMetadata(t)
				input := map[string]string{"messageId": prefix, "subject": "Received", "from": "person@example.test"}
				path := func(token string) string { return "/api/email-intake/" + token + "/receive?workspace=" + first }
				for _, token := range []string{prefix + "-wrong", second + "-disabled", second + "-expired"} {
					got := requestJSON[map[string]string](t, handler, http.MethodPost, path(token), input, http.StatusUnauthorized)
					if got["error"] != "invalid or unverified intake address" {
						t.Error(got)
					}
				}
				for _, key := range []string{second, first} {
					issue := requestJSON[domain.Issue](t, handler, http.MethodPost, path(key), input, http.StatusCreated)
					again := requestJSON[domain.Issue](t, handler, http.MethodPost, path(key+"-alias"), input, http.StatusOK)
					if issue.Team.ID != teams[key] || issue.Title != input["subject"] || issue.ID == "" || again.ID != issue.ID || again.Team.ID != teams[key] {
						t.Error("intake address or alias chose the wrong issue")
					}
					data, ok, err := repo.WorkspaceMetadataFieldsContext(t.Context(), key, "emailIntakeMessages")
					if err != nil || !ok || len(data.EmailIntakeMessages) != 1 || (data.EmailIntakeMessages[0].From == "") != (key == second) {
						t.Error("intake sender privacy", err)
					}
				}
			})

			t.Run("callback", func(t *testing.T) {
				checkMetadata(t)
				path := func(provider, state string) string {
					return "/api/integrations/" + provider + "/oauth/callback?workspace=" + first + "&code=fixture&state=" + state
				}
				rejected := func(path string) {
					got := requestJSON[map[string]string](t, handler, http.MethodGet, path, nil, http.StatusNotFound)
					if got["error"] != "resource not found" {
						t.Error(got)
					}
				}
				rejected(path("fixture", prefix+"-wrong"))
				rejected(path("fixture", second+"-disabled"))
				rejected(path("other", second))
				denied := requestJSON[map[string]string](t, handler, http.MethodGet, path("fixture", first)+"&error=declined", nil, http.StatusBadRequest)
				if denied["error"] != "declined" {
					t.Error(denied)
				}
				// The loopback exchange is available only in development mode.
				svc.authDisabled = true
				t.Cleanup(func() {
					if err := repo.DeleteIntegrationOAuthTokens(context.Background(), second, second); err != nil {
						t.Error(err)
					}
				})
				got := requestJSON[map[string]string](t, handler, http.MethodGet, path("fixture", second), nil, http.StatusOK)
				if !reflect.DeepEqual(got, map[string]string{"provider": "fixture", "connectionId": second, "status": "connected"}) {
					t.Error(got)
				}
				rejected(path("fixture", second))
			})
		})
	}
}
