package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type projectCredentialFixture struct {
	scalePlatformFixture
	peer *store.SQLiteStore
}

// A second server's store changes the access while a request is running.
func newProjectCredentialFixture(t *testing.T) projectCredentialFixture {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, config))
	if !f.repository.SmallRecordWritesEnabled() {
		t.Fatal("bounded project writer disabled")
	}
	return projectCredentialFixture{f, openScaleServerTestStore(t, config)}
}

func (f projectCredentialFixture) change(t *testing.T, repo *store.SQLiteStore, mutate func(*domain.Bootstrap)) {
	t.Helper()
	if err := scaleRetryWrite(t.Context(), func() error {
		return repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.credential_changed", "", nil, func(data *domain.Bootstrap) error {
			mutate(data)
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
}

// beforeProjectWrite runs change once, when the writer starts its attempt:
// the request is admitted and its credential is not rechecked yet.
func beforeProjectWrite(ctx context.Context, change func()) (context.Context, *bool) {
	ran := new(bool)
	return store.WithSQLStatementObserver(ctx, func(query string) {
		if !*ran && strings.HasPrefix(query, "SELECT m.generation,") && strings.Contains(query, "e.epoch") {
			*ran = true
			change()
		}
	}), ran
}

type projectCredentialWrite struct {
	name, path string
	body       map[string]any
}

func projectCredentialWrites(project, team string) []projectCredentialWrite {
	link := map[string]any{"title": "Plan", "url": "https://example.test/plan"}
	tool := func(args map[string]any) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "save_project", "arguments": args}}
	}
	return []projectCredentialWrite{
		{"link", "/api/projects/" + project + "/resources", link},
		{"create", "/api/projects", map[string]any{"name": "Credential project", "teamIds": []string{team}}},
		{"tool link", "/mcp", tool(map[string]any{"id": project, "links": []map[string]any{link}})},
		{"tool create", "/mcp", tool(map[string]any{"name": "Credential project", "setTeams": []string{team}})},
	}
}

func (f projectCredentialFixture) write(t *testing.T, ctx context.Context, secret string, w projectCredentialWrite) (bool, string) {
	t.Helper()
	body, err := json.Marshal(w.body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, w.path, strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	r.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(response, r)
	if w.path != "/mcp" {
		if response.Code != http.StatusCreated && response.Code != http.StatusForbidden {
			t.Fatalf("status=%d: %s", response.Code, response.Body)
		}
		return response.Code == http.StatusCreated, response.Body.String()
	}
	var result struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil {
		t.Fatalf("status=%d: %s", response.Code, response.Body)
	}
	return !result.Result.IsError && len(result.Error) == 0, response.Body.String()
}

// projectState counts the projects and the links of one of them.
func (f projectCredentialFixture) projectState(t *testing.T, id string) [2]int {
	t.Helper()
	data, ok := f.repository.BootstrapForContext(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey)
	if !ok {
		t.Fatal("workspace is missing")
	}
	state := [2]int{len(data.Projects), -1}
	for _, project := range data.Projects {
		if project.ID == id {
			state[1] = len(project.Resources)
		}
	}
	if state[1] < 0 {
		t.Fatalf("project %s is missing", id)
	}
	return state
}

func (f projectCredentialFixture) oauthUserToken(t *testing.T) (string, domain.APIKey) {
	t.Helper()
	secret, scopes := idgen.New("oauth-user-token-"), []string{"read", "write"}
	app := domain.OAuthApplication{ID: idgen.New("app-"), ClientID: idgen.New("flow_client_"), Name: "Project client", Scopes: scopes, CreatorID: f.data.Viewer.ID}
	key := domain.APIKey{ID: idgen.New("oauth-key-"), Name: app.Name, CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: secretHash(secret), Scopes: scopes, OAuthClientID: app.ClientID, AuthorizationID: idgen.New("grant-")}
	f.change(t, f.repository, func(data *domain.Bootstrap) {
		data.OAuthApplications = append(data.OAuthApplications, app)
		data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: key.AuthorizationID, ClientID: app.ClientID, ClientName: app.Name, UserID: key.CreatorID, Scopes: scopes})
		data.APIKeys = append(data.APIKeys, key)
	})
	return secret, key
}

// The writer reads the live credential in its own transaction. A token that
// is revoked or loses the write scope after admission must not commit.
func TestProjectWriteRefusesTokenLostAfterAdmission(t *testing.T) {
	f := newProjectCredentialFixture(t)
	const project, team = "scope-allowed-project", "scope-public"
	revoke := func(t *testing.T, key domain.APIKey) {
		f.change(t, f.peer, func(data *domain.Bootstrap) {
			for i := range data.APIKeys {
				if data.APIKeys[i].ID == key.ID {
					at := time.Now().UTC()
					data.APIKeys[i].RevokedAt = &at
				}
			}
		})
	}
	for _, token := range []struct {
		name      string
		mint      func(*testing.T) (string, domain.APIKey)
		loseScope func(*testing.T, domain.APIKey)
	}{
		{"OAuth user token", f.oauthUserToken, func(t *testing.T, key domain.APIKey) {
			f.change(t, f.peer, func(data *domain.Bootstrap) {
				for i := range data.OAuthApplications {
					if data.OAuthApplications[i].ClientID == key.OAuthClientID {
						data.OAuthApplications[i].Scopes = []string{"read"}
					}
				}
			})
		}},
		{"app token", func(t *testing.T) (string, domain.APIKey) {
			return apiKeyScopeCredential(t, f.scalePlatformFixture, "app", "selected", []string{team}, []string{"read", "write"})
		}, func(t *testing.T, key domain.APIKey) {
			if err := scaleRetryWrite(t.Context(), func() error {
				_, err := f.peer.InstallApplication(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, domain.ApplicationInstallation{
					ClientID: key.OAuthClientID, Name: "Scope app", Active: true, InstalledBy: f.data.Viewer.ID, TeamIDs: []string{team}, Scopes: []string{"read"},
				}, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(token.name, func(t *testing.T) {
			for _, loss := range []struct {
				name string
				run  func(*testing.T, domain.APIKey)
			}{{"revoked", revoke}, {"write scope lost", token.loseScope}} {
				t.Run(loss.name, func(t *testing.T) {
					for _, write := range projectCredentialWrites(project, team) {
						t.Run(write.name, func(t *testing.T) {
							secret, key := token.mint(t)
							if allowed, body := f.write(t, t.Context(), secret, write); !allowed {
								t.Fatalf("a live token was refused: %s", body)
							}
							before := f.projectState(t, project)
							ctx, ran := beforeProjectWrite(t.Context(), func() { loss.run(t, key) })
							allowed, body := f.write(t, ctx, secret, write)
							if !*ran {
								t.Fatalf("the request never reached the writer: %s", body)
							}
							if after := f.projectState(t, project); allowed || after != before {
								t.Fatalf("a lost token wrote: allowed=%t projects=%v, want %v", allowed, after, before)
							}
						})
					}
				})
			}
		})
	}
}

func TestProjectWriteKeepsAPIKeyTeams(t *testing.T) {
	f := newProjectCredentialFixture(t)
	secret, _ := apiKeyScopeCredential(t, f.scalePlatformFixture, "user", "selected", []string{"scope-public"}, []string{"read", "write"})
	before := f.projectState(t, "scope-hidden-project")
	for _, write := range projectCredentialWrites("scope-hidden-project", "scope-private") {
		if allowed, _ := f.write(t, t.Context(), secret, write); allowed {
			t.Errorf("%s: the key saved a project of another team", write.name)
		}
	}
	if after := f.projectState(t, "scope-hidden-project"); after != before {
		t.Fatalf("projects=%v, want %v", after, before)
	}
	for _, write := range projectCredentialWrites("scope-allowed-project", "scope-public") {
		if allowed, body := f.write(t, t.Context(), secret, write); !allowed {
			t.Errorf("%s: the key's own team was refused: %s", write.name, body)
		}
	}
}

// A run holds no stored key. Both the person it acts for and its own actor
// must still have the project's team when the write commits.
func TestProjectWriteRefusesRunThatLostItsTeam(t *testing.T) {
	f := newProjectCredentialFixture(t)
	f.service.agent.Enabled, f.service.agent.ToolsEnabled, f.service.agent.WriteTools = true, true, true
	const project, team = "scope-hidden-project", "scope-private"
	_, app := apiKeyScopeCredential(t, f.scalePlatformFixture, "app", "selected", []string{team}, []string{"read", "write"})
	read, finish := beginMetadataOutputReads(t.Context())
	installed, err := f.repository.ApplicationByUser(read, app.SubjectUserID)
	finish()
	if err != nil {
		t.Fatal(err)
	}
	// The person of an application run can arrive with the tool's caller, as the
	// session's invoker, or as the invoker of a request a handler gets directly.
	for _, mode := range []string{"chat", "application", "application session", "application handler"} {
		t.Run(mode, func(t *testing.T) {
			f.service.authLimiter = newAuthRateLimiter() // Every write signs a new person in.
			for _, write := range []struct {
				name string
				args map[string]any
			}{
				{"link", map[string]any{"id": project, "links": []map[string]any{{"title": "Plan", "url": "https://example.test/run"}}}},
				{"create", map[string]any{"name": "Run project", "setTeams": []string{team}}},
			} {
				t.Run(write.name, func(t *testing.T) {
					_, person := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Run person", idgen.New("run-person-")+"@example.test", "member", team)
					raw, err := json.Marshal(write.args)
					if err != nil {
						t.Fatal(err)
					}
					run := func(ctx context.Context) error {
						ctx = context.WithValue(ctx, workspaceKeyContextKey{}, f.data.Workspace.URLKey)
						if mode == "chat" {
							ctx = store.ContextWithActor(context.WithValue(ctx, authUserContextKey{}, person), person)
							data := domain.Bootstrap{Workspace: f.data.Workspace, WorkspaceSettings: f.data.WorkspaceSettings, Viewer: person, ViewerRole: "member"}
							r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agent?workspace="+f.data.Workspace.URLKey, nil)
							_, err := f.service.executeAgentTool(r, data, domain.AgentToolCall{Name: "save_project", Arguments: raw})
							return err
						}
						actor := mcpActor{WorkspaceKey: f.data.Workspace.URLKey, User: installed.User(), AuthorizationUserID: person.ID,
							APIKey: domain.APIKey{Actor: "app", OAuthClientID: installed.ClientID, Scopes: installed.Scopes, TeamRestriction: "selected", TeamIDs: installed.AccessTeamIDs()}}
						ctx = store.ContextWithActor(context.WithValue(ctx, authUserContextKey{}, actor.User), actor.User)
						if mode != "application" {
							ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey)
							ctx = context.WithValue(ctx, builtinInvokerContextKey{}, person)
						}
						if mode == "application session" {
							data := domain.Bootstrap{Workspace: f.data.Workspace, WorkspaceSettings: f.data.WorkspaceSettings, Viewer: actor.User, ViewerRole: "app"}
							r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agent?workspace="+f.data.Workspace.URLKey, nil)
							_, err := f.service.executeAgentTool(r, data, domain.AgentToolCall{Name: "save_project", Arguments: raw})
							return err
						}
						if mode == "application handler" {
							ctx, finish := beginMetadataOutputReads(store.WithColdWork(ctx, "application run"))
							defer finish()
							handler, body := f.service.createProject, map[string]any{"name": "Run project", "teamIds": []string{team}}
							if write.name == "link" {
								handler, body = f.service.createProjectResource, map[string]any{"title": "Plan", "url": "https://example.test/run"}
							}
							raw, err := json.Marshal(body)
							if err != nil {
								return err
							}
							r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(string(raw)))
							r.SetPathValue("id", project)
							w := httptest.NewRecorder()
							if handler(w, r); w.Code != http.StatusCreated {
								return fmt.Errorf("status %d: %s", w.Code, w.Body)
							}
							return nil
						}
						args := map[string]any{}
						if err := json.Unmarshal(raw, &args); err != nil {
							return err
						}
						_, err := f.service.callFlowTool(ctx, actor, "save_project", args)
						return err
					}
					if err := run(t.Context()); err != nil {
						t.Fatalf("a run with access was refused: %v", err)
					}
					before := f.projectState(t, project)
					ctx, ran := beforeProjectWrite(t.Context(), func() {
						if err := f.peer.SetTeamMembership(t.Context(), f.data.Workspace.ID, team, person.ID, "member", false); err != nil {
							t.Error(err)
						}
					})
					err = run(ctx)
					if !*ran {
						t.Fatalf("the run never reached the writer: %v", err)
					}
					if after := f.projectState(t, project); err == nil || after != before {
						t.Fatalf("the run wrote without its team: err=%v projects=%v, want %v", err, after, before)
					}
				})
			}
		})
	}
}

// No person starts a scheduled or an event-triggered loop. It acts as the
// loop's owner, so its project writes pass the owner's live access check.
func TestProjectWriteOfUnattendedLoops(t *testing.T) {
	f := newProjectCredentialFixture(t)
	provider := &fakeLoopProvider{}
	upstream := httptest.NewServer(http.HandlerFunc(provider.serve))
	t.Cleanup(upstream.Close)
	f.service.agent = appconfig.AgentConfig{Enabled: true, Protocol: "openai-responses", BaseURL: upstream.URL, Model: "flow-test", MaxOutputTokens: 256, ToolsEnabled: true, WriteTools: true}
	f.service.agentClient = upstream.Client()
	const project, team = "scope-allowed-project", "scope-public"
	workspace := f.data.Workspace.URLKey
	for _, start := range []struct {
		trigger string
		loop    map[string]any
		run     func()
	}{
		{"schedule", map[string]any{"triggerType": "schedule"}, func() {
			// The first tick plans the next run; a later one starts it.
			now := time.Now().UTC()
			f.service.runDueLoops(workspace, now)
			f.service.runDueLoops(workspace, now.AddDate(1, 0, 0))
		}},
		{"event", map[string]any{"triggerType": "issue", "triggerConfig": map[string]any{"event": "created"}, "teamId": team}, func() {
			event := domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.created", AggregateID: "scope-issue", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
			if err := f.service.dispatchLoopTriggers(t.Context(), &routedEvent{workspace: workspace, event: event}); err != nil {
				t.Error(err)
			}
		}},
	} {
		t.Run(start.trigger, func(t *testing.T) {
			input := map[string]any{"name": "Project loop " + start.trigger, "instructions": "Create a project and link the plan.", "status": "published", "allowChangesOutsideTrigger": true}
			maps.Copy(input, start.loop)
			loop := authRequest[domain.Loop](t, f.admin, http.MethodPost, f.host.URL+"/api/loops", input, workspace, http.StatusCreated)
			before := f.projectState(t, project)
			provider.mu.Lock()
			provider.replies = []string{
				`tool:save_project {"id":"` + project + `","links":[{"title":"Plan","url":"https://example.test/loop"}]}`,
				`tool:save_project {"name":"Loop project","setTeams":["` + team + `"]}`,
				`tool:finish_run {"status":"done","summary":"Saved."}`,
			}
			provider.mu.Unlock()
			start.run()
			var runs []domain.LoopRun
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				runs = authRequest[[]domain.LoopRun](t, f.admin, http.MethodGet, f.host.URL+"/api/loops/"+loop.ID+"/runs", nil, workspace, http.StatusOK)
				if len(runs) == 1 && runs[0].Status != "running" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the loop did not finish: %+v", runs)
				}
			}
			provider.mu.Lock()
			inputs := strings.Join(provider.inputs, "\n")
			provider.mu.Unlock()
			after := f.projectState(t, project)
			if runs[0].Trigger != start.trigger || runs[0].Status != "completed" || after != [2]int{before[0] + 1, before[1] + 1} {
				t.Fatalf("run=%+v projects=%v, had %v\n%s", runs[0], after, before, inputs)
			}
		})
	}
}
