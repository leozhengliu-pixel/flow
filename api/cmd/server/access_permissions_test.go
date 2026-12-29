package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func waitForInstalledKeyUse(t *testing.T, repo *store.SQLiteStore, workspace, token string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := repo.DrainCredentialActivity(ctx); err != nil {
		t.Fatalf("drain credential activity: %v", err)
	}
	metadata, ok, err := repo.WorkspaceMetadataFieldsContext(ctx, workspace, "apiKeys")
	if err != nil {
		t.Fatalf("read installed keys: %v", err)
	}
	hash := secretHash(token)
	if !ok || !slices.ContainsFunc(metadata.APIKeys, func(key domain.APIKey) bool {
		return key.SecretHash == hash && key.LastUsedAt != nil
	}) {
		t.Fatal("key use missing from installed metadata after drain")
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("checking installed key use: %v", err)
	}
}

func TestScaleDocumentAccessPermissionsGolden(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p17.seed", "", nil, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: "p17-public", Key: "P17O"}, domain.Team{ID: "p17-private", Key: "P17P", Private: true}, domain.Team{ID: "p17-child", Key: "P17C"})
				data.TeamSettings["p17-public"] = domain.TeamSettings{TeamID: "p17-public", Access: "public"}
				data.TeamSettings["p17-private"] = domain.TeamSettings{TeamID: "p17-private", Access: "private"}
				data.TeamSettings["p17-child"] = domain.TeamSettings{TeamID: "p17-child", ParentTeamID: "p17-private", Access: "public"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, "p17-private", f.data.Viewer.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			member, _ := resourceAccessScaleJoin(t, f, "P17 member", idgen.New("p17-member-")+"@example.test", "member", "p17-public")
			admin, _ := resourceAccessScaleJoin(t, f, "P17 outside admin", idgen.New("p17-admin-")+"@example.test", "admin", "p17-public")
			guest, guestUser := resourceAccessScaleJoin(t, f, "P17 guest", idgen.New("p17-guest-")+"@example.test", "guest", "p17-public")
			inherited, _ := resourceAccessScaleJoin(t, f, "P17 inherited", idgen.New("p17-inherited-")+"@example.test", "member", "p17-private")
			unrestricted := scaleKey(t, f, []string{"read", "write"}, nil)
			selected := scaleKey(t, f, []string{"read", "write"}, []string{"p17-public"})
			empty := idgen.New("p17-empty-")
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p17.seed", "", nil, func(data *domain.Bootstrap) error {
				data.APIKeys = append(data.APIKeys, domain.APIKey{ID: "p17-empty", SecretHash: secretHash(empty), CreatorID: data.Viewer.ID, Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{}})
				data.Projects = append(data.Projects, domain.Project{ID: "p17-child-project", Name: "P17 inherited project", TeamIDs: []string{"p17-child"}})
				for i, teams := range [][]string{{"p17-public"}, {"p17-private"}, {}, {"p17-private"}} {
					id := []string{"p17-open", "p17-secret", "p17-inherited", "p17-closed"}[i]
					inheritedTeams := []string{}
					if i == 2 {
						inheritedTeams = []string{"p17-child"}
					}
					permissions := []domain.DocumentPermission{{ID: id + "-owner", SubjectType: "user", SubjectID: data.Viewer.ID, Role: "owner"}, {ID: id + "-workspace", SubjectType: "workspace", Role: "editor"}, {ID: id + "-guest", SubjectType: "user", SubjectID: guestUser.ID, Role: "commenter"}}
					if i == 3 {
						permissions = []domain.DocumentPermission{{ID: id + "-owner", SubjectType: "user", SubjectID: data.Viewer.ID, Role: "owner"}, {ID: id + "-team", SubjectType: "team", SubjectID: "p17-private", Role: "editor"}}
					}
					projects := []string{}
					if i == 2 {
						projects = []string{"p17-child-project"}
					}
					data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id + "-current", PreviousSlugIDs: []string{id + "-old"}, Title: id, Content: "current body", ContentState: "state", Creator: data.Viewer, TeamIDs: teams, ProjectIDs: projects, InheritedTeamIDs: inheritedTeams, Version: 3, CreatedAt: at, UpdatedAt: at, Permissions: permissions, Revisions: []domain.DocumentRevision{{ID: id + "-revision", DocumentID: id, Content: "history body", Author: data.Viewer, CreatedAt: at}}})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			other, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "P17 foreign", idgen.New("p17-other-"), "us")
			if err != nil {
				t.Fatal(err)
			}
			f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
			principals := []struct {
				name, token string
				client      *http.Client
				listed      []string
				detail      [4]int
				edit        [4]int
			}{
				{"admin", "", f.admin, []string{"open", "secret", "inherited", "closed"}, [4]int{200, 200, 200, 200}, [4]int{200, 200, 200, 200}},
				{"admin-private-outsider", "", admin, []string{"open", "secret"}, [4]int{200, 200, 404, 404}, [4]int{200, 200, 403, 403}},
				{"member-private-outsider", "", member, []string{"open", "secret"}, [4]int{200, 200, 404, 404}, [4]int{200, 200, 403, 403}},
				{"guest-explicit", "", guest, []string{"open", "secret", "inherited"}, [4]int{200, 200, 200, 404}, [4]int{200, 200, 403, 403}},
				{"subteam-inheritance", "", inherited, []string{"open", "secret", "inherited", "closed"}, [4]int{200, 200, 200, 200}, [4]int{200, 200, 200, 200}},
				{"key-unrestricted", unrestricted, nil, []string{"open", "secret", "inherited", "closed"}, [4]int{200, 200, 200, 200}, [4]int{200, 200, 200, 200}},
				{"key-selected-set", selected, nil, []string{"open"}, [4]int{200, 404, 404, 404}, [4]int{200, 403, 403, 403}},
				{"key-selected-empty", empty, nil, nil, [4]int{404, 404, 404, 404}, [4]int{403, 403, 403, 403}},
			}
			const base = "/api/documents"
			ids := []string{"open", "secret", "inherited", "closed"}
			for _, principal := range principals {
				t.Run(principal.name, func(t *testing.T) {
					if principal.token != "" {
						// Let the first request's activity write settle before checking the read matrix.
						resourceAccessScaleRead(t, f, principal.client, principal.token, http.MethodGet, base, workspace)
						waitForInstalledKeyUse(t, repo, workspace, principal.token)
					}
					read := func(t *testing.T, path string, want int) []byte {
						t.Helper()
						got := resourceAccessScaleRead(t, f, principal.client, principal.token, http.MethodGet, path, workspace)
						if got.Code != want {
							t.Fatalf("%s status=%d, want %d: %.300s", path, got.Code, want, got.Body)
						}
						return got.Body.Bytes()
					}
					checkDocument := func(t *testing.T, doc domain.Document, id string) {
						t.Helper()
						if doc.ID != "p17-"+id || doc.Content != "current body" || doc.Creator.ID != f.data.Viewer.ID || doc.Version != 3 || len(doc.Revisions) != 1 || doc.Revisions[0].Content != "history body" || doc.Revisions[0].Author.ID != f.data.Viewer.ID {
							t.Fatalf("%s lost its identity, content, authors or version", id)
						}
						if id == "inherited" && !slices.Equal(doc.ProjectIDs, []string{"p17-child-project"}) {
							t.Fatal("inherited project link changed")
						}
					}
					for _, state := range []string{"warm", "reloaded"} {
						t.Run(state, func(t *testing.T) {
							if state == "reloaded" {
								if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
									t.Fatal(err)
								}
							}
							public := []string{"open"}
							if principal.detail[0] != http.StatusOK {
								public = nil
							}
							for _, query := range []struct {
								suffix string
								ids    []string
							}{{"", principal.listed}, {"?teamId=p17-public", public}, {"?q=current", principal.listed}, {"?q=history", nil}} {
								items := decodeInto[[]domain.Document](t, read(t, base+query.suffix, http.StatusOK))
								if len(items) != len(query.ids) {
									t.Fatalf("%s%s returned %d documents, want %v", base, query.suffix, len(items), query.ids)
								}
								for i, doc := range items {
									checkDocument(t, doc, query.ids[i])
								}
							}
							read(t, base+"?first=2", http.StatusOK)
							for i, id := range ids {
								raw := read(t, base+"/p17-"+id, principal.detail[i])
								if principal.detail[i] == http.StatusOK {
									checkDocument(t, decodeInto[domain.Document](t, raw), id)
								}
							}
							raw := read(t, base+"/p17-open-old", principal.detail[0])
							auxiliary := http.StatusForbidden
							if principal.detail[0] == http.StatusOK {
								checkDocument(t, decodeInto[domain.Document](t, raw), "open")
								auxiliary = http.StatusOK
							}
							raw = read(t, base+"/p17-open/permissions", auxiliary)
							if auxiliary == http.StatusOK {
								grants := decodeInto[[]domain.DocumentPermission](t, raw)
								if len(grants) != 3 || grants[0].SubjectID != f.data.Viewer.ID || grants[0].Role != "owner" || grants[1].SubjectType != "workspace" || grants[1].Role != "editor" || grants[2].SubjectID != guestUser.ID || grants[2].Role != "commenter" {
									t.Fatal("document sharing grants changed")
								}
							}
							read(t, base+"/p17-open/comments", auxiliary)
							read(t, base+"/p17-open/subscribers", auxiliary)
						})
					}
					for i, id := range ids {
						r := httptest.NewRequest(http.MethodPatch, base+"/p17-"+id, strings.NewReader(`{"title":"p17-`+id+`"}`))
						r.Header.Set("X-Workspace-Key", workspace)
						r.Header.Set("Content-Type", "application/json")
						r.Header.Set("X-Request-ID", "scale-p17")
						if principal.token != "" {
							r.Header.Set("Authorization", "Bearer "+principal.token)
						} else {
							origin, _ := url.Parse(f.host.URL)
							for _, cookie := range principal.client.Jar.Cookies(origin) {
								r.AddCookie(cookie)
							}
						}
						w := httptest.NewRecorder()
						f.host.Config.Handler.ServeHTTP(w, r)
						if w.Code != principal.edit[i] {
							t.Errorf("PATCH %s status=%d, want %d", id, w.Code, principal.edit[i])
						}
					}
					got := resourceAccessScaleRead(t, f, principal.client, principal.token, http.MethodGet, base+"/p17-open", other.Workspace.URLKey)
					if got.Code != http.StatusForbidden && got.Code != http.StatusUnauthorized && got.Code != http.StatusNotFound {
						t.Fatalf("cross-workspace document status=%d", got.Code)
					}
				})
			}
		})
	}
}
