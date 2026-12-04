package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScopedRoutesAvoidFullWorkspaceImages(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data := repo.Bootstrap()
	workspace, team := data.Workspace.URLKey, data.Teams[0].ID
	legacy := newHandler(&server{store: repo, authDisabled: true, uploadPath: t.TempDir()})
	project := requestJSON[domain.Project](t, legacy, http.MethodPost, "/api/projects", map[string]any{"name": "Decode check", "teamIds": []string{team}}, http.StatusCreated)
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	host := httptest.NewServer(newHandler(&server{store: view, uploadPath: t.TempDir(), bootstrapEncodings: newBootstrapEncodingRenderer(store.BoundedBootstrapEncodingBytes())}))
	defer host.Close()
	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, host.URL+"/api/auth/login", map[string]string{"email": "admin@example.test", "password": "test-password"}, "", http.StatusOK)
	var update domain.ProjectUpdate
	updates := "/api/projects/" + project.ID + "/updates"
	for _, step := range []struct {
		route string
		run   func(*testing.T)
	}{
		{"GET /api/issue-records/bootstrap", func(t *testing.T) {
			authRequest[any](t, admin, http.MethodGet, host.URL+"/api/issue-records/bootstrap", nil, workspace, http.StatusOK)
		}},
		{"GET /api/teams/{id}/states", func(t *testing.T) {
			if states := authRequest[[]domain.WorkflowState](t, admin, http.MethodGet, host.URL+"/api/teams/"+team+"/states", nil, workspace, http.StatusOK); len(states) == 0 {
				t.Fatal("empty workflow")
			}
		}},
		{"POST /api/teams/{id}/resources", func(t *testing.T) {
			authRequest[domain.TeamPinnedResource](t, admin, http.MethodPost, host.URL+"/api/teams/"+team+"/resources", map[string]string{"resourceType": "link", "title": "Docs", "url": "https://example.test/docs"}, workspace, http.StatusCreated)
		}},
		{"PATCH /api/workspaces/{workspaceKey}/teams/{teamId}", func(t *testing.T) {
			authRequest[domain.Team](t, admin, http.MethodPatch, host.URL+"/api/workspaces/"+workspace+"/teams/"+team, map[string]string{"name": "Renamed"}, workspace, http.StatusOK)
		}},
		{"POST /api/projects/{id}/updates", func(t *testing.T) {
			update = authRequest[domain.ProjectUpdate](t, admin, http.MethodPost, host.URL+updates, map[string]string{"body": "Before"}, workspace, http.StatusCreated)
		}},
		{"PATCH /api/projects/{id}/updates/{updateId}", func(t *testing.T) {
			authRequest[domain.ProjectUpdate](t, admin, http.MethodPatch, host.URL+updates+"/"+update.ID, map[string]string{"body": "After"}, workspace, http.StatusOK)
		}},
	} {
		t.Run(step.route, func(t *testing.T) {
			view.ForgetResidentImageForTesting(workspace)
			before := store.ResidentImageStatsForTesting()["builds"]
			step.run(t)
			after := store.ResidentImageStatsForTesting()["builds"]
			if step.route == "GET /api/issue-records/bootstrap" {
				image, err := view.ResidentImageForTesting(t.Context(), workspace)
				if err != nil || image != nil || after-before != 1 {
					t.Fatalf("expected only a bootstrap projection build, builds delta=%d, whole image=%t, error=%v", after-before, image != nil, err)
				}
			} else if after != before {
				t.Fatalf("unexpected resident image builds: %d", after-before)
			}
		})
	}
}
