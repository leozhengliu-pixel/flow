package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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
