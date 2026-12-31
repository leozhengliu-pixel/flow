package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIssueCreateDefaultTeamAccess(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		ws, first := f.data.Workspace.URLKey, f.data.Teams[0].ID
		api := f.host.URL + "/api"
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.default_team", "", nil, func(data *domain.Bootstrap) error {
			data.Teams[0].Private = true
			settings := data.TeamSettings[first]
			settings.Access = "private"
			data.TeamSettings[first] = settings
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		join := func(role string, teams ...string) *http.Client {
			client, _ := resourceAccessScaleJoin(t, f, "Issue "+role, idgen.New("issue-")+"@example.test", role, teams...)
			return client
		}
		outside := join("admin")
		t.Run("admin without a permitted team", func(t *testing.T) {
			body := authRequest[json.RawMessage](t, outside, http.MethodPost, api+"/issues", map[string]string{"title": "Needs a team"}, ws, http.StatusBadRequest)
			if !strings.Contains(string(body), "teamId is required") {
				t.Fatalf("missing teamId guidance: %s", body)
			}
		})

		parent := createReferenceTeam(t, f, "PAR", false)
		setupCreate[domain.WorkflowState](t, f.admin, api+"/teams/"+parent.ID+"/states", map[string]any{"name": "Ready", "type": "unstarted", "default": true}, ws)
		child := authRequest[domain.Team](t, f.admin, http.MethodPost, api+"/workspaces/"+ws+"/teams",
			map[string]string{"name": "Child", "key": "CHD", "parentTeamId": parent.ID}, "", http.StatusCreated)
		admin := join("admin", parent.ID)
		for _, tc := range []struct {
			name, route, team string
			client            *http.Client
		}{
			{"admin", "/issues", parent.ID, admin},
			{"admin records", "/issue-records", parent.ID, admin},
			{"member", "/issues", parent.ID, join("member", parent.ID)},
			{"guest inheriting workflow", "/issues", child.ID, join("guest", child.ID)},
			{"owner joined first team", "/issues", first, f.admin},
		} {
			t.Run(tc.name, func(t *testing.T) {
				before := f.repository.WorkspaceMetadataDecodes()
				created := authRequest[domain.Issue](t, tc.client, http.MethodPost, api+tc.route, map[string]any{"title": tc.name, "priority": 3}, ws, http.StatusCreated)
				if f.repository.BoundedMetadataEnabled() && f.repository.WorkspaceMetadataDecodes() != before {
					t.Error("issue creation decoded full workspace metadata")
				}
				read := authRequest[domain.Issue](t, tc.client, http.MethodGet, api+"/issue-records/"+created.ID, nil, ws, http.StatusOK)
				edited := authRequest[domain.Issue](t, tc.client, http.MethodPatch, api+tc.route+"/"+created.ID,
					map[string]any{"title": "Edited", "expectedVersion": read.Version}, ws, http.StatusOK)
				if created.Team.ID != tc.team || read.Team.ID != tc.team || edited.Team.ID != tc.team || edited.Title != "Edited" {
					t.Fatalf("created, read and edited teams = %q, %q, %q, want %q, title = %q", created.Team.ID, read.Team.ID, edited.Team.ID, tc.team, edited.Title)
				}
				if tc.team == child.ID && created.State.TeamID != parent.ID {
					t.Fatalf("workflow team = %q, want %q", created.State.TeamID, parent.ID)
				}
			})
		}
		t.Run("key limited to child", func(t *testing.T) {
			key := scaleKey(t, f, []string{"read", "write"}, []string{child.ID})
			created := bearerCustomerJSON[domain.Issue](t, api+"/issues", http.MethodPost, key, ws, map[string]string{"title": "Scoped"}, http.StatusCreated)
			if created.Team.ID != child.ID || created.State.TeamID != parent.ID {
				t.Fatalf("issue team %q, workflow team %q, want %q and %q", created.Team.ID, created.State.TeamID, child.ID, parent.ID)
			}
		})
		authRequest[any](t, admin, http.MethodPost, api+"/issues", map[string]string{"title": "Explicit", "teamId": first}, ws, http.StatusForbidden)
	})
}

func TestIssueCreateDefaultTeamSources(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		ws, api := f.data.Workspace.URLKey, f.host.URL+"/api"
		joined := createReferenceTeam(t, f, "JOIN", false)
		admin, user := resourceAccessScaleJoin(t, f, "Issue admin", idgen.New("issue-")+"@example.test", "admin", joined.ID)
		bundle, err := json.Marshal(domain.MigrationBundle{Issues: []domain.Issue{{ID: "source", Title: "Imported"}}})
		if err != nil {
			t.Fatal(err)
		}
		const jobID = "default-team-import"
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.default_team_sources", "", nil, func(data *domain.Bootstrap) error {
			first := &data.Teams[0]
			first.Private = true
			settings := data.TeamSettings[first.ID]
			settings.Access = "private"
			data.TeamSettings[first.ID] = settings
			data.MigrationJobs = append(data.MigrationJobs, domain.MigrationJob{ID: jobID, UserID: user.ID, Target: "flow", Status: "mapping", Bundle: bundle})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		check := func(t *testing.T, id string) {
			t.Helper()
			issue := authRequest[domain.Issue](t, admin, http.MethodGet, api+"/issue-records/"+id, nil, ws, http.StatusOK)
			if issue.Team.ID != joined.ID {
				t.Fatalf("team = %q, want %q", issue.Team.ID, joined.ID)
			}
		}
		t.Run("ask approval", func(t *testing.T) {
			authRequest[any](t, f.admin, http.MethodPatch, api+"/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"asks": true}}, ws, http.StatusOK)
			ask := authRequest[domain.Ask](t, admin, http.MethodPost, api+"/asks", map[string]string{"title": "Request"}, ws, http.StatusCreated)
			approved := authRequest[domain.Ask](t, admin, http.MethodPost, api+"/asks/"+ask.ID+"/decision", map[string]string{"decision": "approved"}, ws, http.StatusOK)
			check(t, approved.IssueID)
		})
		t.Run("project template", func(t *testing.T) {
			template := authRequest[domain.ProjectTemplate](t, admin, http.MethodPost, api+"/project-templates", map[string]any{"name": "Plan", "issues": []map[string]string{{"title": "Start"}}}, ws, http.StatusCreated)
			project := authRequest[domain.Project](t, admin, http.MethodPost, api+"/projects", map[string]string{"templateId": template.ID}, ws, http.StatusCreated)
			page := authRequest[store.IssueRecordPage](t, admin, http.MethodGet, api+"/issue-records?projectId="+project.ID, nil, ws, http.StatusOK)
			if len(page.Items) != 1 || page.Items[0].Team.ID != joined.ID {
				t.Fatalf("expected one template issue in %q, got %d issues", joined.ID, len(page.Items))
			}
		})
		t.Run("unmapped import", func(t *testing.T) {
			job := authRequest[domain.MigrationJob](t, admin, http.MethodPost, api+"/migrations/"+jobID+"/execute", map[string]string{"target": "flow"}, ws, http.StatusOK)
			check(t, findMigrationMapping(&job, "issue", "source").TargetID)
		})
	})
}

func TestIssueCreateDefaultTeamApplication(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := apiKeyScopeFixture(t, repo)
			token, _ := apiKeyScopeCredential(t, f, "app", "selected", []string{"scope-public"}, []string{"read", "write"})
			issue := bearerCustomerJSON[domain.Issue](t, f.host.URL+"/api/issues", http.MethodPost, token, f.data.Workspace.URLKey, map[string]string{"title": "Application"}, http.StatusCreated)
			if issue.Team.ID != "scope-public" {
				t.Fatalf("application default team = %q", issue.Team.ID)
			}
		})
	}
}

func TestIssueCreateDefaultTeamActive(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	unavailable := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Teams = append([]domain.Team{
			{ID: "archived-default", Key: "ARC", ArchivedAt: &unavailable},
			{ID: "retired-default", Key: "RET", RetiredAt: &unavailable},
		}, data.Teams...)
	}
	for _, source := range []string{"installed", "warm", "reloaded"} {
		t.Run(source, func(t *testing.T) {
			service := f.reset(t, source)
			// The key names only the child. Its private parent still governs content.
			key := &domain.APIKey{ID: "child-only", TeamRestriction: "selected", TeamIDs: []string{f.child}, Scopes: []string{"read", "write"}}
			closed := issueCreationCreate(t, f, service, f.data.Viewer, key, map[string]any{"title": "Child"}, false, false)
			if closed.Code != http.StatusBadRequest || !strings.Contains(closed.Body.String(), "teamId is required") {
				t.Errorf("child-only create = %d, want 400 requiring teamId", closed.Code)
			}
			w := issueCreationCreate(t, f, service, f.data.Viewer, nil, map[string]any{"title": "Active team"}, true, false)
			var issue domain.Issue
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.Team.ID != f.data.Teams[0].ID {
				t.Fatalf("development create = %d, team %q, want %q", w.Code, issue.Team.ID, f.data.Teams[0].ID)
			}
		})
	}
}
