package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestJiraRemoteInstalledSourceHold(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		service := &server{store: repo}
		tokens := make(map[string]string, len(f.principals))
		for _, principal := range f.principals {
			_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			tokens[principal.user.ID] = token
		}
		completed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		for _, spec := range []struct {
			name, provider, status, lastError string
		}{
			{"first-provider", "jira\x00", "connected", ""},
			{"literal-status", "jira", "connected\x00", ""},
			{"literal-last-error", "jira", "configured", "\x00"},
		} {
			t.Run(spec.name, func(t *testing.T) {
				firstID, secondID := idgen.New("sw20-jira-"), idgen.New("sw20-jira-")
				if err := repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "integrationConnections"), workspace, "scale_p21_sw20.jira_source", "", nil, func(data *domain.Bootstrap) error {
					data.IntegrationConnections = []domain.IntegrationConnection{
						{ID: firstID, Provider: spec.provider, Status: spec.status, LastError: spec.lastError, OAuthAuthorized: true, OAuthCompletedAt: &completed},
						{ID: secondID, Provider: "jira", Status: "disconnected"},
					}
					return nil
				}); err != nil {
					t.Fatal("accepted trusted producer", err)
				}
				warm, found := repo.WorkspaceMetadata(workspace)
				if !found || len(warm.IntegrationConnections) != 2 || warm.IntegrationConnections[0].ID != firstID || warm.IntegrationConnections[1].ID != secondID {
					t.Fatal("installed connection order changed")
				}
				hydrated, err := f.probe.HydrateWorkspaceMetadata(t.Context(), workspace, store.MetadataRecordScope{
					Fields: []string{"integrationConnections"},
				})
				canonical := hydrated.Data
				if err != nil || !jiraConnected(jiraConnection(&canonical)) {
					t.Fatal("canonical connected witness changed", err)
				}
				mux := http.NewServeMux()
				mux.HandleFunc("GET /api/jira/remote/projects", service.listJiraRemoteProjects)
				mux.HandleFunc("GET /api/jira/remote/projects/{projectId}/statuses", service.listJiraRemoteStatuses)
				handler := service.withColdMetadataRouteMux(mux, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					r, close := beginRequestResourceReads(r)
					defer close()
					if service.authorizeWorkspaceRequest(w, r, authUser(r)) {
						mux.ServeHTTP(w, r)
					}
				}))
				check := func(t *testing.T, user domain.User, key *domain.APIKey) {
					for _, endpoint := range []struct {
						path, collection, wantError string
					}{
						{"/api/jira/remote/projects", "projects", "Live Jira project listing is not enabled in this deployment. Save a sync link with a known project id, or configure Atlassian API access."},
						{"/api/jira/remote/projects/ project /statuses", "statuses", "Failed to load Jira statuses. Live status fetch is not enabled in this deployment. The link can still be created; statuses sync when names match."},
					} {
						request := f.literalRequest(user, key, nil)
						request.Method, request.URL.Path = http.MethodGet, endpoint.path
						if key == nil {
							request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tokens[user.ID]})
						}
						response := httptest.NewRecorder()
						handler.ServeHTTP(response, request)
						var body struct {
							Error, Status, ProjectID string
							Projects, Statuses       []json.RawMessage
						}
						if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Error != endpoint.wantError || body.Status != "unavailable" {
							t.Fatal("registered route changed the reloaded connection decision", response.Code, response.Body.String())
						}
						if endpoint.collection == "projects" && (body.Projects == nil || len(body.Projects) != 0) {
							t.Fatal("unavailable project listing must be empty", body)
						}
						if endpoint.collection == "statuses" && (body.ProjectID != "project" || body.Statuses == nil || len(body.Statuses) != 0) {
							t.Fatal("project ID normalization changed", body)
						}
					}
				}
				t.Run("warm", func(t *testing.T) { f.matrix(t, check) })
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				t.Run("reloaded", func(t *testing.T) { f.matrix(t, check) })
				projectID := idgen.New("remote-project-")
				input := map[string]any{"jiraProjectId": projectID, "teamId": f.public}
				link := authRequest[domain.JiraLink](t, f.admin, http.MethodPost, f.host.URL+"/api/jira/links", input, workspace, http.StatusCreated)
				if link.ID == "" || link.JiraProjectID != projectID || link.TeamID != f.public || link.SyncDirection != "bidirectional" || len(link.StatusMap) != 0 {
					t.Fatalf("created Jira link changed: %+v", link)
				}
				authRequest[map[string]string](t, f.admin, http.MethodPost, f.host.URL+"/api/jira/links", input, workspace, http.StatusConflict)
			})
		}
	}
}

func TestJiraLinksInstalledSourceHold(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		link := domain.JiraLink{
			ID: idgen.New("sw20-jira-link-"), JiraProjectID: "project\x00id", JiraProjectName: "warm\x00name",
			TeamID: f.public, SyncDirection: "bidirectional",
			StatusMap: map[string]string{"Open\x00": "state\x00", "Closed": ""},
		}
		if err := repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "jiraLinks"), workspace, "scale_p21_sw20.jira_links_source", "", nil, func(data *domain.Bootstrap) error {
			data.JiraLinks = []domain.JiraLink{link}
			return nil
		}); err != nil {
			t.Fatal("accepted trusted producer", err)
		}
		hydrated, err := f.probe.HydrateWorkspaceMetadata(t.Context(), workspace, store.MetadataRecordScope{
			Read: []store.RecordKey{{Kind: "jiraLinks", ID: link.ID}},
		})
		canonical := hydrated.Data
		if err != nil || len(canonical.JiraLinks) != 1 || canonical.JiraLinks[0].JiraProjectName != "warmname" || reflect.DeepEqual(canonical.JiraLinks[0], link) {
			t.Fatal("canonical source witness changed", err)
		}
		service := &server{store: repo}
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			request := f.request(user, key, nil)
			request.Method, request.URL.Path = http.MethodGet, "/api/jira/links"
			response := httptest.NewRecorder()
			callPointSettingsHandler(service, response, request, (*server).listJiraLinks)
			want := canonical.JiraLinks
			if key != nil && apiKeyTeamRestrictionSelected(*key) && !slices.Contains(key.TeamIDs, f.public) {
				want = []domain.JiraLink{}
			}
			var actual []domain.JiraLink
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &actual) != nil || !reflect.DeepEqual(actual, want) {
				t.Fatal("actual list lost exact installed body or changed credential projection", response.Code, response.Body.String())
			}
		})
	}
}
