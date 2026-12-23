package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A public issue link answers while the issue's current team allows sharing.
// The team's own setting decides, also for a private team.
func TestSharedIssueFollowsTeamSetting(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		probe, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		team := func(name, key string, private, sharing bool) domain.Team {
			t.Helper()
			created := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": name, "key": key, "private": private}, "", http.StatusCreated)
			authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+created.ID+"/settings", map[string]any{"issueSharingEnabled": sharing}, workspace, http.StatusOK)
			return created
		}
		sharing, silent := team("Sharing", "SHA", false, true), team("Silent", "SIL", false, false)
		privateSharing, privateSilent := team("Private sharing", "PSH", true, true), team("Private silent", "PSI", true, false)
		for _, spec := range []struct {
			name   string
			change func(*testing.T, domain.Issue)
			status int
		}{
			{"unchanged", func(*testing.T, domain.Issue) {}, http.StatusOK},
			{"moved to a team without sharing", func(t *testing.T, issue domain.Issue) { moveSharedIssue(t, f, issue, silent.ID) }, http.StatusNotFound},
			{"moved to a private team without sharing", func(t *testing.T, issue domain.Issue) { moveSharedIssue(t, f, issue, privateSilent.ID) }, http.StatusNotFound},
			{"moved to a private team with sharing", func(t *testing.T, issue domain.Issue) { moveSharedIssue(t, f, issue, privateSharing.ID) }, http.StatusOK},
			// The last two change the team itself.
			{"team made private", func(t *testing.T, _ domain.Issue) {
				authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+sharing.ID+"/settings", map[string]any{"access": "private"}, workspace, http.StatusOK)
			}, http.StatusOK},
			{"sharing turned off", func(t *testing.T, _ domain.Issue) {
				authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+sharing.ID+"/settings", map[string]any{"issueSharingEnabled": false}, workspace, http.StatusOK)
			}, http.StatusNotFound},
		} {
			t.Run(spec.name, func(t *testing.T) {
				issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues", map[string]any{"title": "Shared by link", "teamId": sharing.ID}, workspace, http.StatusCreated)
				shared := authRequest[struct{ Token string }](t, f.admin, http.MethodPost, f.host.URL+"/api/issues/"+issue.ID+"/share", nil, workspace, http.StatusOK)
				if shared.Token == "" {
					t.Fatal("no share token")
				}
				read := func(source *store.SQLiteStore) *httptest.ResponseRecorder {
					r := httptest.NewRequest(http.MethodGet, "/api/shared/issues/"+shared.Token+"?workspace="+workspace, nil)
					r.SetPathValue("token", shared.Token)
					w := httptest.NewRecorder()
					(&server{store: source}).getSharedIssue(w, r)
					return w
				}
				check := func(when string, status int) {
					t.Helper()
					if err := probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
						t.Fatal(err)
					}
					for mode, source := range map[string]*store.SQLiteStore{"complete": repo, "bounded": probe} {
						response := read(source)
						if response.Code != status || strings.Contains(response.Body.String(), "Shared by link") != (status == http.StatusOK) {
							t.Errorf("%s, %s read: status=%d body=%.200s, want %d", when, mode, response.Code, response.Body.String(), status)
						}
					}
				}
				check("after sharing", http.StatusOK)
				spec.change(t, issue)
				check("after the change", spec.status)
				if spec.name == "sharing turned off" {
					authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+sharing.ID+"/settings", map[string]any{"issueSharingEnabled": true}, workspace, http.StatusOK)
					check("after turning sharing on again", http.StatusOK)
				}
			})
		}
	}
}

func moveSharedIssue(t *testing.T, f scalePlatformFixture, issue domain.Issue, teamID string) {
	t.Helper()
	moved := authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issues/"+issue.ID, map[string]any{"teamId": teamID}, f.data.Workspace.URLKey, http.StatusOK)
	if moved.Team.ID != teamID {
		t.Fatalf("issue team = %s, want %s", moved.Team.ID, teamID)
	}
}
