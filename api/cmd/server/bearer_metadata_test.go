package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func writeUnrelatedAgentSkill(t *testing.T, db *scaleDatabase, id string) {
	t.Helper()
	ctx := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "agentSkills")
	if err := db.repo.MutateWorkspace(ctx, db.key, "test.personal_skill_saved", id, nil, func(data *domain.Bootstrap) error {
		data.AgentSkills = append(data.AgentSkills, domain.PersonalAgentSkill{ID: id, UserID: db.users[0].ID, Name: id, Instructions: "An unrelated personal skill"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBearerAuthorizationAfterMetadataWrite(t *testing.T) {
	db := newScaleDatabase(t)
	s := &server{store: db.repo, uploadPath: t.TempDir()}
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WriteTools, s.agent.WorkerSecret = true, true, true, testWorkerSecret
	handler := newTestHandler(t, s)
	host := httptest.NewServer(handler)
	t.Cleanup(host.Close)
	owner := db.login(t, host.URL, db.users[0])
	const projectID = "bearer-metadata-project"
	var team string
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.bearer_metadata_seed", projectID, nil, func(data *domain.Bootstrap) error {
		team = data.Teams[0].ID
		data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "Bearer metadata project", TeamIDs: []string{team}})
		data.WorkspaceSettings.PreventGuestAgents = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	key := authRequest[struct{ ID, Secret string }](t, owner, http.MethodPost, host.URL+"/api/api-keys", map[string]any{"name": "Bearer metadata key", "scopes": []string{"read", "write"}}, db.key, http.StatusCreated)
	client := createConfidentialApp(t, host, owner, db.key, []string{"read"})
	code := authorizeCode(t, host, owner, db.key, client.ClientID, "read", "")
	oauth := oauthForm[oauthTokenPair](t, host.URL+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {oauthTestRedirect},
	}, client.ClientID, client.ClientSecret, http.StatusOK)
	app := authRequest[domain.OAuthApplication](t, owner, http.MethodPost, host.URL+"/api/oauth-applications", map[string]any{
		"name": "Bearer metadata app", "scopes": []string{"read"}, "supportsClientCredentials": true,
	}, db.key, http.StatusCreated)
	appToken := applicationFormToken(t, host, app, "read", http.StatusOK)
	if appToken.Actor != "app" || appToken.Subject == "" || appToken.Subject == db.users[0].ID || oauth.AccessToken == "" {
		t.Fatal("fixtures did not mint distinct user and app credentials")
	}
	agentUser := db.users[1]
	_, runToken := startWorkerTestRun(t, s, handler, store.AgentRunInput{
		WorkspaceKey: db.key, SessionID: "bearer-metadata-run", Kind: store.AgentRunKindChat,
	}, agentRunPrincipal{Mode: agentRunModeUser, UserID: agentUser.ID})

	callMCP := func(t *testing.T, token, name string, args map[string]any, wantError bool) map[string]any {
		t.Helper()
		status, response := mcpWithToken(t, handler, token, "tools/call", map[string]any{"name": name, "arguments": args}, nil)
		result, ok := response["result"].(map[string]any)
		if status != http.StatusOK || !ok || result["isError"] != wantError {
			t.Fatalf("%s returned %d: %v", name, status, response)
		}
		return result
	}
	readProject := func(t *testing.T, token string) {
		t.Helper()
		got := runtimeJSON[domain.Project](t, handler, runtimeCall{method: http.MethodGet, path: "/api/projects/" + projectID, bearer: token}, http.StatusOK)
		if got.ID != projectID {
			t.Fatalf("wrong project %q", got.ID)
		}
	}
	skillArgs := func(name string) map[string]any {
		return map[string]any{"team": team, "name": name, "instructions": "Team instructions"}
	}
	projectArgs := map[string]any{"query": projectID}
	for _, tc := range []struct {
		name string
		call func(*testing.T, string)
	}{
		{"mcp", func(t *testing.T, phase string) {
			name := "Team skill " + phase
			result := callMCP(t, key.Secret, "save_agent_skill", skillArgs(name), false)
			if item, ok := result["structuredContent"].(map[string]any); !ok || item["name"] != name || item["scope"] != "team" {
				t.Fatalf("wrong saved skill: %v", result)
			}
		}},
		{"rest-api-key", func(t *testing.T, _ string) { readProject(t, key.Secret) }},
		{"rest-user-oauth", func(t *testing.T, _ string) { readProject(t, oauth.AccessToken) }},
		{"rest-app-user", func(t *testing.T, _ string) { readProject(t, appToken.Token) }},
		{"agent-run", func(t *testing.T, _ string) {
			result := callMCP(t, runToken, "get_project", projectArgs, false)
			if item, ok := result["structuredContent"].(map[string]any); !ok || item["id"] != projectID {
				t.Fatalf("wrong project: %v", result)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.call(t, "before")
			if err := db.repo.DrainCredentialActivity(t.Context()); err != nil {
				t.Fatal(err)
			}
			writeUnrelatedAgentSkill(t, db, "between-"+tc.name)
			tc.call(t, "after")
		})
	}
	t.Run("demoted-member", func(t *testing.T) {
		if err := db.repo.UpdateMemberRole(t.Context(), db.workspaceID, agentUser.ID, "guest"); err != nil {
			t.Fatal(err)
		}
		result := callMCP(t, runToken, "get_project", projectArgs, true)
		if !strings.Contains(runToolText(result), "no longer has access") || result["structuredContent"] != nil {
			t.Fatalf("demoted member returned %v", result)
		}
	})
}

func TestMCPProjectReadReauthorizesAfterMetadataWrite(t *testing.T) {
	db := newScaleDatabase(t)
	s := &server{store: db.repo, uploadPath: t.TempDir()}
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WorkerSecret = true, true, testWorkerSecret
	handler := newTestHandler(t, s)
	const id, bearer = "project-recheck-key", "project-recheck-test-only"
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.project_recheck_seed", id, nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: id, CreatorID: db.users[0].ID, Scopes: []string{"read"}, SecretHash: secretHash(bearer)})
		data.Projects = append(data.Projects, domain.Project{ID: "mcp-recheck-project", Name: "MCP recheck project"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, runToken := startWorkerTestRun(t, s, handler, store.AgentRunInput{
		WorkspaceKey: db.key, SessionID: "project-recheck-run", Kind: store.AgentRunKindChat,
	}, agentRunPrincipal{Mode: agentRunModeUser, UserID: db.users[0].ID})
	for _, tc := range []struct{ name, token string }{{"api-key", bearer}, {"agent-run", runToken}, {"scope-removed", bearer}, {"revoked", bearer}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "revoked" {
				if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.project_recheck_rescoped", id, nil, func(data *domain.Bootstrap) error {
					for i := range data.APIKeys {
						if data.APIKeys[i].ID == id {
							data.APIKeys[i].Scopes = []string{"read"}
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			before, err := db.repo.AuthzEpoch(t.Context(), db.workspaceID)
			if err != nil || before == "" {
				t.Fatalf("read admitted authorization epoch: %q, %v", before, err)
			}
			head, err := db.repo.WorkspaceChangeHead(t.Context(), db.key)
			if err != nil {
				t.Fatal(err)
			}
			observations := 0
			deny := tc.name == "scope-removed" || tc.name == "revoked"
			observed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := store.WithSQLStatementObserver(r.Context(), func(query string) {
					// ResolveAccess has read the journal epoch and is
					// about to read the principal. No snapshot is pinned yet.
					if !strings.Contains(query, "m.role,m.status,t.team_id,t.role") {
						return
					}
					observations++
					if observations != 1 {
						return
					}
					if !deny {
						writeUnrelatedAgentSkill(t, db, "during-"+tc.name)
						return
					}
					if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.project_recheck_denied", id, nil, func(data *domain.Bootstrap) error {
						for i := range data.APIKeys {
							key := &data.APIKeys[i]
							if key.ID != id {
								continue
							}
							if tc.name == "scope-removed" {
								key.Scopes = []string{"create_issues"}
							} else {
								key.RevokedAt = new(time.Now().UTC())
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				})
				handler.ServeHTTP(w, r.WithContext(ctx))
			})
			status, response := mcpWithToken(t, observed, tc.token, "tools/call", map[string]any{
				"name": "list_projects", "arguments": map[string]any{"query": "MCP recheck project"},
			}, nil)
			if err := db.repo.DrainCredentialActivity(t.Context()); err != nil {
				t.Fatal(err)
			}
			result, ok := response["result"].(map[string]any)
			body, _ := json.Marshal(result["structuredContent"])
			if status != http.StatusOK || !ok || result["isError"] != deny || strings.Contains(string(body), "mcp-recheck-project") == deny {
				t.Fatalf("list_projects returned %d after %d policy reads: %v", status, observations, response)
			}
			if observations == 0 || deny && (runToolText(result) != store.ErrAuthForbidden.Error() || result["structuredContent"] != nil) {
				t.Fatalf("list_projects authorization: observations=%d result=%v", observations, result)
			}
			after, err := db.repo.AuthzEpoch(t.Context(), db.workspaceID)
			if err != nil || (after != before) != deny {
				t.Fatalf("authorization epoch after %s: %q to %q, %v", tc.name, before, after, err)
			}
			changes, err := db.repo.WorkspaceChanges(t.Context(), db.workspaceID, head, 2)
			if err != nil || changes.ResyncRequired || changes.HasMore || changes.Head != head+1 || len(changes.Records) != 1 {
				t.Fatalf("expected one committed interleaved write after %d: %+v, %v", head, changes, err)
			}
			wantType, wantID := "test.personal_skill_saved", "during-"+tc.name
			if deny {
				wantType, wantID = "test.project_recheck_denied", id
			}
			if change := changes.Records[0]; change.Seq != changes.Head || change.Event.Type != wantType || change.Event.AggregateID != wantID {
				t.Fatalf("interleaved write: %+v, want %s for %s", change, wantType, wantID)
			}
		})
	}
}
