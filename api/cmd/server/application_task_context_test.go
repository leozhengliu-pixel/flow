package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScaleApplicationTaskContextDifferential(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("p21-task-context-")
		at := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.task_context_seed", "", nil, func(data *domain.Bootstrap) error {
			data.Workspace.Name = "Task\x00workspace"
			data.WorkspaceSettings.AgentInstructions = "Workspace guidance"
			data.WorkspaceSettings.FeatureSettings.ProjectUpdateGuidance = "Project update guidance"
			data.WorkspaceSettings.FeatureSettings.InitiativeUpdateGuidance = "Initiative update guidance"
			data.Teams = append(data.Teams,
				domain.Team{ID: prefix + "parent", Key: "CTX", Name: "Context parent"},
				domain.Team{ID: prefix + "child", Key: "TASK", Name: "Context child"},
			)
			data.Teams = append(data.Teams, domain.Team{ID: prefix + "closed", Key: "CLD"})
			data.TeamSettings[prefix+"closed"] = domain.TeamSettings{MembershipRestriction: "members"}
			data.TeamSettings[prefix+"parent"] = domain.TeamSettings{AgentGuidance: "Parent task guidance"}
			data.TeamSettings[prefix+"child"] = domain.TeamSettings{ParentTeamID: prefix + "parent", AgentGuidance: "Child task guidance"}
			for _, principal := range f.principals {
				value := data.UserSettings[principal.user.ID]
				value.AgentInstructions = "Personal guidance " + principal.name
				data.UserSettings[principal.user.ID] = value
			}
			for index := range data.Users {
				if data.Users[index].ID == data.Viewer.ID {
					data.Users[index].Name = "Installed\x00actor"
				}
			}
			data.Projects = append(data.Projects,
				domain.Project{
					ID: prefix + "project", SlugID: prefix + "project-slug", Name: "Task\x00project", Description: "Project detail",
					TeamIDs: []string{f.public}, DependencyIDs: []string{"m2-unrelated", prefix + "project"}, IssueCount: 91,
					Creator:  &domain.User{ID: data.Viewer.ID, Name: "Stale actor"},
					Comments: []domain.Comment{{ID: prefix + "comment", Body: "Comment", User: domain.User{ID: data.Viewer.ID, Name: "Stale author"}, CreatedAt: at}},
				},
				domain.Project{ID: prefix + "closed-project", Name: "Closed", TeamIDs: []string{prefix + "closed"}},
				domain.Project{ID: prefix + "unrelated", Name: "Unrelated project", Description: "Unrelated body", TeamIDs: []string{f.public}},
			)
			data.Documents = append(data.Documents,
				domain.Document{ID: prefix + "document", SlugID: prefix + "document-slug", PreviousSlugIDs: []string{prefix + "document-old"}, Title: "Task\x00document", Content: "Document detail", Creator: data.Viewer, TeamIDs: []string{f.public}, ProjectIDs: []string{prefix + "project"}, CreatedAt: at, UpdatedAt: at},
				domain.Document{ID: prefix + "grant", Title: "Explicit document", Creator: data.Viewer, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: f.principals[2].user.ID, Role: "commenter"}}},
			)
			for index := range data.Issues {
				if data.Issues[index].ID == "issue_1" {
					data.Issues[index].Project = &domain.ProjectSummary{ID: prefix + "project"}
				}
			}
			trashed, err := json.Marshal(domain.Issue{ID: prefix + "trashed", Project: &domain.ProjectSummary{ID: prefix + "project"}})
			if err != nil {
				return err
			}
			data.Trash = append(data.Trash, domain.TrashEntry{ID: prefix + "trash", ResourceType: "issue", ResourceID: prefix + "trashed", Payload: trashed, DeletedAt: at, ExpiresAt: time.Now().Add(24 * time.Hour)})
			data.Issues = append(data.Issues,
				domain.Issue{ID: prefix + "moved", Identifier: "CTX-31", Team: domain.Team{ID: f.public}, Project: &domain.ProjectSummary{ID: prefix + "unrelated"}, Creator: data.Viewer, State: data.States[0], CreatedAt: at, UpdatedAt: at},
				domain.Issue{ID: prefix + "issue", Identifier: "CTX-29", Team: domain.Team{ID: f.public}, Project: &domain.ProjectSummary{ID: prefix + "project"}, Creator: data.Viewer, State: data.States[0], CreatedAt: at, UpdatedAt: at},
				domain.Issue{ID: prefix + "archived-issue", Identifier: "CTX-30", Team: domain.Team{ID: f.public}, Project: &domain.ProjectSummary{ID: prefix + "project"}, Creator: data.Viewer, State: data.States[0], ArchivedAt: &at, CreatedAt: at, UpdatedAt: at},
			)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		type principal struct {
			name        string
			user        domain.User
			key         *domain.APIKey
			development bool
		}
		principals := []principal{}
		for _, item := range f.principals {
			principals = append(principals, principal{name: item.name, user: item.user})
		}
		principals = append(principals,
			principal{name: "selected-empty", user: f.data.Viewer, key: &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{}, Scopes: []string{"read"}}},
			principal{name: "selected", user: f.data.Viewer, key: &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{f.public}, Scopes: []string{"read"}}},
			principal{name: "app-scope", user: f.data.Viewer, key: &domain.APIKey{Actor: "app", TeamRestriction: "selected", TeamIDs: []string{f.public}, Scopes: []string{"read"}}},
			principal{name: "development", user: f.principals[3].user, development: true},
			principal{name: "development-key", user: f.principals[3].user, development: true, key: &domain.APIKey{Actor: "app", TeamRestriction: "selected", TeamIDs: []string{}}},
		)
		comparisons := 0
		for _, state := range []string{"warm", "reloaded", "unknown-revision"} {
			if state == "reloaded" {
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			if state == "unknown-revision" {
				if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			for _, actor := range principals {
				for _, path := range []string{"/api/agent-tasks/task", "/api/realtime/changes", "/api/agent/tools"} {
					for _, task := range []domain.AgentTask{
						{ResourceType: "project", ResourceID: prefix + "project"},
						{ResourceType: "project", ResourceID: prefix + "project-slug"},
						{ResourceType: "project", ResourceID: "m2-unrelated"},
						{ResourceType: "project", ResourceID: prefix + "closed-project"},
						{ResourceType: "document", ResourceID: prefix + "document"},
						{ResourceType: "document", ResourceID: prefix + "document-old"},
						{ResourceType: "document", ResourceID: prefix + "grant"},
						{ResourceType: codingEnvironmentAnchorResource, ResourceID: "environment"},
						{ResourceType: "document", ResourceID: "missing"},
					} {
						task.WorkspaceKey, task.TeamID, task.CreatorID = workspace, prefix+"child", f.data.Viewer.ID
						task.ID, task.Prompt = prefix+"task", "Inspect TASK-12 and CTX-29"
						for _, editing := range []bool{false, true} {
							var outcomes [][]byte
							for _, selected := range []*store.SQLiteStore{repo, f.probe} {
								service := &server{store: selected, authDisabled: actor.development}
								r := f.literalRequest(actor.user, actor.key, nil)
								r.Method, r.URL.Path = http.MethodGet, path
								ctx, closeOutputs := applicationOutputContext(r.Context())
								if selected == f.probe {
									ctx = store.WithSQLStatementObserver(ctx, func(q string) {
										if strings.Contains(q, "issue_records") && (task.ResourceType != "project" || !strings.Contains(q, ",COUNT(*) FROM issue_records i WHERE ") || !strings.Contains(q, "GROUP BY")) {
											t.Errorf("%s read issue rows: %.120s", task.ResourceType, q)
										}
									})
								}
								r = r.WithContext(ctx)
								data, err := service.applicationTaskContext(r, task, editing)
								var output any
								if err != nil {
									output = err.Error()
								} else {
									documents, projects := data.Documents, data.Projects
									if task.ResourceType != "document" {
										documents = nil
									}
									if task.ResourceType != "project" {
										projects = nil
									}
									body, _, _ := service.agentSessionEventBody(r.Context(), domain.ApplicationInstallation{}, task, data, agentSessionTarget{}, at)
									if task.ResourceType == "project" && task.ResourceID == prefix+"project" && actor.name == "app-scope" && path == "/api/agent-tasks/task" {
										var event struct {
											Project      domain.Project
											AgentSession struct{ Project domain.Project }
										}
										if err := json.Unmarshal(body, &event); err != nil || event.Project.IssueCount != 1 || event.AgentSession.Project.IssueCount != 1 {
											t.Fatalf("selected webhook counts %d/%d, err=%v", event.Project.IssueCount, event.AgentSession.Project.IssueCount, err)
										}
									}
									refs := findAgentMessageReferences(data, task.Prompt)
									output = []any{
										data.Workspace, data.Viewer, data.ViewerRole, documents, projects,
										workspaceAgentSystemPrompt(data, nil, nil, task.TeamID),
										agentGuidanceRules(data, task.TeamID), body, refs.IssueIdentifiers,
										agentWorkspacePolicy(data.WorkspaceSettings, data.ViewerRole), agentWebAccess(data.WorkspaceSettings),
									}
									if selected.BoundedMetadataEnabled() && selected.MetadataWorkUsedForTesting() == 0 && !slices.Contains([]string{"/api/realtime/changes"}, path) {
										t.Fatal("task context output was released before its consumers")
									}
								}
								raw, marshalErr := json.Marshal(output)
								if marshalErr != nil {
									t.Fatal(marshalErr)
								}
								outcomes = append(outcomes, raw)
								closeOutputs()
								if selected.BoundedMetadataEnabled() && (selected.MetadataWorkUsedForTesting() != 0 || selected.WorkspaceMetadataDecodes() != 0) {
									t.Fatal("task context retained work or decoded full metadata")
								}
							}
							if !reflect.DeepEqual(outcomes[0], outcomes[1]) {
								t.Fatalf("state=%s actor=%s path=%s kind=%s ref=%s editing=%v\n%s\n%s", state, actor.name, path, task.ResourceType, task.ResourceID, editing, outcomes[0], outcomes[1])
							}
							comparisons++
						}
					}
				}
			}
		}
		t.Logf("exact task context downstream comparisons=%d", comparisons)
	}
}

func TestScaleApplicationTaskContextOutputOwner(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		r := f.literalRequest(f.data.Viewer, nil, nil)
		r.Method, r.URL.Path = http.MethodGet, "/api/agent-tasks/task"
		_, err := (&server{store: f.probe}).applicationTaskContext(r, domain.AgentTask{ResourceType: codingEnvironmentAnchorResource}, false)
		if err == nil || f.probe.MetadataWorkUsedForTesting() != 0 {
			t.Fatal(fmt.Sprintf("unowned task context escaped: %v", err))
		}
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		ctx, closeOutputs := applicationOutputContext(cancelled)
		defer closeOutputs()
		_, err = (&server{store: f.probe}).applicationTaskContext(r.WithContext(ctx), domain.AgentTask{ResourceType: codingEnvironmentAnchorResource}, false)
		if err == nil || f.probe.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("cancelled task context retained work")
		}
	}
}

func TestScaleApplicationTaskContextAccess(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		ws := f.data.Workspace.URLKey
		guest := f.principals[3].user
		id := idgen.New("mention_")
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "scale_p21.task_access", "", nil, func(data *domain.Bootstrap) error {
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Visible", TeamIDs: []string{f.public}})
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: "CTX-91", Team: domain.Team{ID: f.public}, Project: &domain.ProjectSummary{ID: id}, State: data.States[0], Creator: data.Viewer})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateMentionTask(t.Context(), domain.AgentTask{ID: id, WorkspaceKey: ws, ResourceType: "project", ResourceID: id, TeamID: f.public, CreatorID: guest.ID}); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, ws); err != nil {
			t.Fatal(err)
		}
		service := &server{store: f.probe}
		request := func() (*http.Request, func()) {
			r := f.literalRequest(guest, nil, nil)
			r.URL.Path = "/api/agent-tasks/" + id
			r.SetPathValue("id", id)
			ctx, closeOutputs := applicationOutputContext(r.Context())
			return r.WithContext(store.WithSQLStatementObserver(ctx, func(q string) {
				if strings.Contains(q, "issue_records") {
					t.Errorf("access read issues: %.120s", q)
				}
			})), closeOutputs
		}
		check := func(editing, allowed bool) {
			t.Helper()
			r, closeOutputs := request()
			defer closeOutputs()
			_, data, err := service.authorizedAgentTask(r, id, editing)
			if allowed {
				if err != nil || len(data.Projects) != 1 || data.Projects[0].IssueCount != 0 || data.ViewerRole != "guest" {
					t.Fatalf("guest access count or role: %v", err)
				}
			} else if err != errNotFound {
				t.Fatalf("expected refusal, got %v", err)
			}
		}
		check(false, true)
		check(true, false)
		restore := f.probe.SetMetadataWorkLimitForTesting(1)
		for _, handle := range []http.HandlerFunc{service.appendApplicationAgentActivity, service.updateApplicationAgentTask, service.archiveApplicationAgentTask} {
			r, closeOutputs := request()
			w := httptest.NewRecorder()
			handle(w, r)
			closeOutputs()
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Errorf("budget returned %d, Retry-After=%q", w.Code, w.Header().Get("Retry-After"))
			}
		}
		restore()
		if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, guest.ID); err != nil {
			t.Fatal(err)
		}
		check(false, false)
	}
}
