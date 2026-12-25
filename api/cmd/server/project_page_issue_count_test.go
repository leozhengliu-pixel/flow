package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestProjectPageIssueCounts(t *testing.T) {
	scaleOptions(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, repo)
	workspace := f.data.Workspace.URLKey
	type reader struct {
		name   string
		client *http.Client
		token  string
		actor  mcpActor
		want   int
	}
	session := func(name, role string, want int) reader {
		client, user := resourceAccessScaleJoin(t, f, name, idgen.New("counts-")+"@example.test", role, "scope-public")
		return reader{name, client, "", mcpActor{User: user, WorkspaceKey: workspace}, want}
	}
	ctx, finish := beginMetadataOutputReads(t.Context())
	defer finish()
	credential := func(name, actor, restriction string, teams []string, want int) reader {
		token, key := apiKeyScopeCredential(t, f, actor, restriction, teams, []string{"read"})
		user, err := repo.UserByID(ctx, key.SubjectID())
		if err != nil {
			t.Fatal(err)
		}
		return reader{name, nil, token, mcpActor{User: user, WorkspaceKey: workspace, APIKey: key}, want}
	}
	guest := session("Guest", "guest", 2)
	readers := []reader{
		{"Owner", f.admin, "", mcpActor{User: f.data.Viewer, WorkspaceKey: workspace}, 3},
		session("Outside admin", "admin", 1), session("Member", "member", 1), guest,
		credential("Public key", "user", "selected", []string{"scope-public"}, 1),
		credential("Empty key", "user", "selected", []string{}, 0),
		credential("App", "app", "all", nil, 3),
		credential("Public app", "app", "selected", []string{"scope-public"}, 1),
	}
	// Each page has a project with issues. Only the first project has
	// private issues, one of which is shared with the guest.
	const mixed = "scope-project"
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_counts", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.Projects = nil
		for i, id := range []string{mixed, "second", "third"} {
			at := now.Add(-time.Duration(i) * time.Hour)
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{"scope-public", "scope-private"}, CreatedAt: at, UpdatedAt: at})
		}
		data.Issues = nil
		for _, team := range data.Teams {
			if team.ID != "scope-public" && team.ID != "scope-private" {
				continue
			}
			add := func(project, kind string) {
				n := len(data.Issues) + 901
				id := team.ID + "-" + kind
				issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, n), Number: n, Title: id, Team: team, State: data.States[0], Creator: data.Viewer, Project: &domain.ProjectSummary{ID: project, Name: project}, CreatedAt: now, UpdatedAt: now}
				switch kind {
				case "archived":
					issue.ArchivedAt = &now
				case "shared":
					issue.Permissions = []domain.IssuePermission{{ID: "guest-share", IssueID: id, SubjectType: "user", SubjectID: guest.actor.User.ID, Role: "viewer", CreatedAt: now, UpdatedAt: now}}
				}
				data.Issues = append(data.Issues, issue)
			}
			add(mixed, "active")
			add(mixed, "archived")
			add(mixed, "deleted")
			if team.Private {
				add(mixed, "shared")
			} else {
				add("second", "second")
				add("third", "third")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{"scope-public", "scope-private"} {
		authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issue-records/"+team+"-deleted", nil, workspace, http.StatusNoContent)
	}
	cold, scope := store.WithColdScope(t.Context(), "GET /api/projects")
	defer scope.Close()
	legacy, err := repo.ColdRequestView(cold, workspace)
	if err != nil || legacy.BoundedMetadataEnabled() || !repo.BoundedMetadataEnabled() {
		t.Fatalf("expected legacy and bounded views: %v", err)
	}
	for _, source := range []*store.SQLiteStore{repo, legacy} {
		service := &server{store: source, uploadPath: t.TempDir()}
		handler := newTestHandler(t, service)
		for _, who := range readers {
			t.Run(fmt.Sprintf("%s/bounded=%t/%s", config.Driver, source.BoundedMetadataEnabled(), who.name), func(t *testing.T) {
				read := func(ctx context.Context, path string, target any) {
					t.Helper()
					r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
					r.Header.Set("X-Workspace-Key", workspace)
					if who.client != nil {
						origin, _ := url.Parse(f.host.URL)
						for _, cookie := range who.client.Jar.Cookies(origin) {
							r.AddCookie(cookie)
						}
					} else {
						r.Header.Set("Authorization", "Bearer "+who.token)
					}
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), target) != nil {
						t.Fatalf("GET %s: status=%d", path, w.Code)
					}
				}
				for _, kind := range []string{"limit", "first", "resource-window", "list_projects"} {
					t.Run(kind, func(t *testing.T) {
						want := map[string]int{mixed: who.want, "second": 1, "third": 1}
						if who.want == 0 {
							clear(want)
						}
						cursor := ""
						for page := 1; page <= 2; page++ {
							var statements atomic.Int32
							ctx := store.WithSQLStatementObserver(t.Context(), func(sql string) {
								if strings.Contains(sql, "COUNT(*) FROM issue_records i") && strings.Contains(sql, "i.project_id") {
									statements.Add(1)
								}
							})
							var projects []domain.Project
							switch kind {
							case "limit":
								var result store.ProjectRecordPage
								read(ctx, "/api/projects?limit=2&cursor="+url.QueryEscape(cursor), &result)
								projects, cursor = result.Items, result.NextCursor
							case "first":
								path := "/api/projects?first=2"
								if cursor != "" {
									path += "&after=" + url.QueryEscape(cursor)
								}
								var result connection[domain.Project]
								read(ctx, path, &result)
								projects, cursor = result.Nodes, ""
								if result.PageInfo.HasNextPage {
									cursor = *result.PageInfo.EndCursor
								}
							case "resource-window":
								var result store.RecordPage
								read(ctx, "/api/sync/records?surface=resource-window&kind=projects&limit=2&cursor="+url.QueryEscape(cursor), &result)
								cursor = result.Next
								for _, item := range result.Items {
									var p domain.Project
									if err := json.Unmarshal(item.Data, &p); err != nil {
										t.Fatal(err)
									}
									projects = append(projects, p)
								}
							case "list_projects":
								result, err := service.runFlowTool(ctx, who.actor, kind, map[string]any{"limit": float64(2), "cursor": cursor})
								if err != nil {
									t.Fatal(err)
								}
								values := result.(map[string]any)
								projects, cursor = values["items"].([]domain.Project), values["nextCursor"].(string)
							}
							if len(projects) != min(2, len(want)) {
								t.Fatalf("page %d: %d projects, want %d", page, len(projects), min(2, len(want)))
							}
							for _, p := range projects {
								count, ok := want[p.ID]
								if !ok || p.IssueCount != count {
									t.Errorf("page %d: %s issueCount=%d, want %d (%d counting statements)", page, p.ID, p.IssueCount, count, statements.Load())
								}
								delete(want, p.ID)
							}
							if int(statements.Load()) != min(1, len(projects)) {
								t.Errorf("page %d: %d counting statements for %d projects", page, statements.Load(), len(projects))
							}
							if (cursor == "") != (len(want) == 0) {
								t.Fatalf("page %d: unexpected cursor presence", page)
							}
							if cursor == "" {
								break
							}
						}
					})
				}
			})
		}
	}
}

func TestProjectPageIssueCountBudget(t *testing.T) {
	scaleOptions(t)
	for growing, name := range []string{"first", "middle"} {
		t.Run(name, func(t *testing.T) {
			repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_window", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = nil
				for _, id := range []string{"first", "middle", "last"} {
					data.Projects = append(data.Projects, domain.Project{ID: id, Name: id + strings.Repeat("x", 4200), TeamIDs: []string{data.Teams[0].ID}})
				}
				now := time.Now().UTC()
				for i := range 10 {
					id := fmt.Sprintf("CNT-%d", 900+i)
					data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: id, Number: 900 + i, Title: id, Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, Project: &domain.ProjectSummary{ID: name}, CreatedAt: now, UpdatedAt: now})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			read := func(budget int, cursor string, status int) store.RecordPage {
				t.Helper()
				path := fmt.Sprintf("/api/sync/records?surface=resource-window&kind=projects&limit=3&maxBytes=%d&cursor=%s", budget, url.QueryEscape(cursor))
				w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, path, workspace)
				if w.Code != status {
					t.Fatalf("budget %d: status %d, want %d", budget, w.Code, status)
				}
				var page store.RecordPage
				if status == http.StatusOK {
					if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
						t.Fatal(err)
					}
				}
				return page
			}
			full := read(store.MetadataRecordPageMaxBytes, "", http.StatusOK)
			if len(full.Items) != 3 || full.Items[growing].Key.ID != name {
				t.Fatal("expected three projects in directory order")
			}
			var project domain.Project
			if err := json.Unmarshal(full.Items[growing].Data, &project); err != nil || project.IssueCount != 10 {
				t.Fatalf("count = %d, err = %v", project.IssueCount, err)
			}
			budget := 4096
			for i, item := range full.Items {
				raw, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				budget += len(raw) + 1
				if i == 0 && growing == 0 {
					read(budget-1, "", http.StatusNotFound)
					if one := read(budget, "", http.StatusOK); len(one.Items) != 1 {
						t.Fatalf("exact first record budget kept %d items", len(one.Items))
					}
				}
			}
			// Three one-digit counts fit exactly. With one two-digit count,
			// only the last record belongs on the next page.
			page := read(budget-1, "", http.StatusOK)
			if len(page.Items) != 2 || !page.HasMore || page.Next == "" {
				t.Fatalf("kept %d projects, hasMore=%v, want two and a cursor", len(page.Items), page.HasMore)
			}
			tail := read(budget-1, page.Next, http.StatusOK)
			if len(tail.Items) != 1 || tail.HasMore || tail.Next != "" {
				t.Fatalf("next page has %d projects, hasMore=%v", len(tail.Items), tail.HasMore)
			}
			for i, item := range append(page.Items, tail.Items...) {
				if item.Key != full.Items[i].Key || string(item.Data) != string(full.Items[i].Data) {
					t.Fatalf("project %d differs from full window", i)
				}
			}
		})
	}
}

func TestProjectPageIssueCountPolicy(t *testing.T) {
	scaleOptions(t)
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	workspace := f.data.Workspace
	client, user := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", "scope-public", "scope-private")
	for _, tc := range []struct {
		name          string
		change        func() error
		status, count int
	}{
		{"other membership", func() error {
			return repo.SetTeamMembership(t.Context(), workspace.ID, "scope-public", f.data.Viewer.ID, "member", false)
		}, http.StatusOK, 2},
		{"private team removed", func() error {
			return repo.SetTeamMembership(t.Context(), workspace.ID, "scope-private", user.ID, "member", false)
		}, http.StatusOK, 1},
		{"workspace suspended", func() error {
			return repo.SuspendMember(t.Context(), workspace.ID, user.ID)
		}, http.StatusForbidden, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/projects?first=100", nil)
			r.Header.Set("X-Workspace-Key", workspace.URLKey)
			origin, _ := url.Parse(f.host.URL)
			for _, cookie := range client.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			moved := false
			handler := f.service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !moved {
					cached, ok := r.Context().Value(projectDirectoryAccessKey{}).(projectDirectoryRequestAccess)
					if !ok || cached.access.PrincipalID != user.ID {
						t.Fatal("expected project access from middleware")
					}
					if err := tc.change(); err != nil {
						t.Fatal(err)
					}
					epoch, err := repo.AuthzEpoch(t.Context(), workspace.ID)
					if err != nil || epoch == cached.access.AuthzEpoch {
						t.Fatalf("expected changed authorization epoch, err=%v", err)
					}
					moved = true
				}
				f.service.listProjectsConnection(w, r)
			}))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if !moved || w.Code != tc.status {
				t.Fatalf("policy moved=%v, status %d, want %d", moved, w.Code, tc.status)
			}
			if tc.status == http.StatusForbidden {
				if strings.Contains(w.Body.String(), "scope-project") {
					t.Fatal("unexpected project in refused response")
				}
				return
			}
			var page connection[domain.Project]
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, p := range page.Nodes {
				if p.ID == "scope-hidden-project" && tc.count == 1 {
					t.Error("expected only projects visible after team removal")
				}
				if p.ID == "scope-project" {
					found = true
					if p.IssueCount != tc.count {
						t.Errorf("status %d: count %d, want %d", w.Code, p.IssueCount, tc.count)
					}
				}
			}
			if !found {
				t.Error("missing shared project")
			}
		})
	}
}
