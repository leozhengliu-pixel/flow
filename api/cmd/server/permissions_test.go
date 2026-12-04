package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScalePortfolioPermissionsGolden(t *testing.T) {
	permissionsScalePermissionMatrix(t, false)
}

func permissionsScalePermissionMatrix(t *testing.T, mutations bool) {
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			ctx := t.Context()
			if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "scale_p16.seed", "", nil, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: "p16-open", Key: "P16O"}, domain.Team{ID: "p16-private", Key: "P16P", Private: true}, domain.Team{ID: "p16-child", Key: "P16C"})
				data.TeamSettings["p16-private"] = domain.TeamSettings{TeamID: "p16-private", Access: "private"}
				data.TeamSettings["p16-child"] = domain.TeamSettings{TeamID: "p16-child", ParentTeamID: "p16-private", Access: "public"}
				data.Projects = append(data.Projects,
					domain.Project{ID: "p16-public-project", Name: "Public", PreviousSlugIDs: []string{"p16-old-slug", "collision-012345abcdef"}, TeamIDs: []string{"p16-open"}, DependencyIDs: []string{"p16-secret-project"}},
					domain.Project{ID: "p16-secret-project", SlugID: "collision-012345abcdef", Name: "Secret", TeamIDs: []string{"p16-private"}},
					domain.Project{ID: "p16-child-project", Name: "Inherited", TeamIDs: []string{"p16-child"}})
				data.Initiatives = append(data.Initiatives,
					domain.Initiative{ID: "p16-public-initiative", Name: "Public", Creator: f.data.Viewer, PreviousSlugIDs: []string{"p16-old-initiative", "collision-abcdef012345"}, ProjectIDs: []string{"p16-public-project"}, LeadTeamID: "p16-open"},
					domain.Initiative{ID: "p16-secret-initiative", SlugID: "collision-abcdef012345", Name: "Secret", Creator: f.data.Viewer, ProjectIDs: []string{"p16-secret-project"}, LeadTeamID: "p16-private"},
					domain.Initiative{ID: "p16-child-initiative", Name: "Inherited", Creator: f.data.Viewer, ProjectIDs: []string{"p16-child-project"}, LeadTeamID: "p16-child"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := repo.SetTeamMembership(ctx, f.data.Workspace.ID, "p16-private", f.data.Viewer.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			member, memberUser := resourceAccessScaleJoin(t, f, "P16 member", idgen.New("p16-member-")+"@example.test", "member", "p16-open")
			admin, _ := resourceAccessScaleJoin(t, f, "P16 outside admin", idgen.New("p16-admin-")+"@example.test", "admin", "p16-open")
			guest, guestUser := resourceAccessScaleJoin(t, f, "P16 guest", idgen.New("p16-guest-")+"@example.test", "guest", "p16-open")
			inherited, _ := resourceAccessScaleJoin(t, f, "P16 inherited", idgen.New("p16-inherited-")+"@example.test", "member", "p16-private")
			issue := authRequest[domain.Issue](t, f.admin, "POST", f.host.URL+"/api/issue-records", map[string]string{"title": "Granted", "teamId": "p16-private", "projectId": "p16-secret-project"}, workspace, 201)
			authRequest[[]domain.IssuePermission](t, f.admin, "PUT", f.host.URL+"/api/issues/"+issue.ID+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": guestUser.ID, "role": "viewer"}}}, workspace, 200)
			unrestricted := scaleKey(t, f, []string{"read", "write"}, nil)
			selected := scaleKey(t, f, []string{"read", "write"}, []string{"p16-open"})
			empty := idgen.New("p16-empty-")
			if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "scale_p16.seed", "", nil, func(data *domain.Bootstrap) error {
				data.APIKeys = append(data.APIKeys, domain.APIKey{ID: idgen.New("p16-key-"), Name: "Selected empty", SecretHash: secretHash(empty), CreatorID: data.Viewer.ID, Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{}})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			other, err := repo.CreateWorkspace(store.ContextWithActor(ctx, f.data.Viewer), "P16 foreign", idgen.New("p16-other-"), "us")
			if err != nil {
				t.Fatal(err)
			}
			f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
			probe := newScalePermissionProbe(t, repo, workspace, mutations)
			for _, principal := range []struct {
				name, token string
				client      *http.Client
			}{
				{"admin", "", f.admin}, {"admin-private-outsider", "", admin}, {"member-private-outsider", "", member},
				{"guest-explicit-grant", "", guest}, {"subteam-inheritance", "", inherited},
				{"key-unrestricted", unrestricted, nil}, {"key-selected-set", selected, nil}, {"key-selected-empty", empty, nil},
			} {
				t.Run(principal.name, func(t *testing.T) {
					for workspaceIndex, key := range []string{workspace, other.Workspace.URLKey} {
						for routeIndex, path := range []string{"projects/p16-public-project", "projects/p16-old-slug", "projects/collision-012345abcdef", "projects/p16-secret-project", "projects/p16-child-project", "initiatives/p16-public-initiative", "initiatives/p16-old-initiative", "initiatives/collision-abcdef012345", "initiatives/p16-secret-initiative", "initiatives/p16-child-initiative"} {
							{
								body := `{"summary":""}`
								var before map[string]string
								if mutations {
									probe.reset(t)
									before = probe.result(t)
									encoded, _ := json.Marshal(map[string]string{"summary": "P16 " + principal.name + " " + path})
									body = string(encoded)
								}
								request, _ := http.NewRequest("PATCH", f.host.URL+"/api/"+path, bytes.NewBufferString(body))
								request.Header.Set("X-Workspace-Key", key)
								request.Header.Set("X-Request-ID", "scale-p16-permission")
								request.Header.Set("Content-Type", "application/json")
								client := principal.client
								if principal.token != "" {
									request.Header.Set("Authorization", "Bearer "+principal.token)
									client = http.DefaultClient
								}
								response, err := client.Do(request)
								if err != nil {
									t.Fatal(err)
								}
								raw, err := io.ReadAll(response.Body)
								response.Body.Close()
								if err != nil {
									t.Fatal(err)
								}
								var value any
								if err := json.Unmarshal(raw, &value); err != nil {
									t.Fatal(err)
								}
								if principal.name == "admin" && key == workspace && path == "projects/p16-public-project" && response.StatusCode != http.StatusOK {
									t.Fatalf("owner mutation did not reach the callback: status=%d", response.StatusCode)
								}
								allowed := response.StatusCode == http.StatusOK
								private := routeIndex == 3 || routeIndex == 4 || routeIndex == 8 || routeIndex == 9
								publicOnly := principal.name == "admin-private-outsider" || principal.name == "member-private-outsider" || principal.name == "guest-explicit-grant" || principal.name == "key-selected-set"
								if allowed && (workspaceIndex != 0 || principal.name == "key-selected-empty" || private && publicOnly) {
									t.Fatalf("%s escaped its workspace or team scope on %s", principal.name, path)
								}
								if !allowed && response.StatusCode != http.StatusNotFound && response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusUnauthorized {
									t.Fatalf("unexpected status %d on %s", response.StatusCode, path)
								}
								if mutations {
									after := probe.result(t)
									if allowed {
										item, ok := value.(map[string]any)
										if !ok || item["summary"] != "P16 "+principal.name+" "+path || after["realtime"] == before["realtime"] || after["webhooks"] == before["webhooks"] {
											t.Fatalf("allowed action did not update and publish %s", path)
										}
									} else {
										for name, want := range before {
											if after[name] != want {
												t.Fatalf("refused action on %s changed %s", path, name)
											}
										}
									}
								}
							}
						}
					}
				})
			}
			if err := repo.SetTeamMembership(ctx, f.data.Workspace.ID, "p16-private", memberUser.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			if err := repo.SetTeamMembership(ctx, f.data.Workspace.ID, "p16-private", memberUser.ID, "member", false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestScaleQueuedAndReplayRevocationPermissions(t *testing.T) {
	t.Run("permission-and-replay", TestScalePermissionDifferentialRecordHydrationPermissions)
}
