package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
			data.TeamSettings[prefix+"closed"] = domain.TeamSettings{TeamID: prefix + "closed", MembershipRestriction: "members"}
			data.TeamSettings[prefix+"parent"] = domain.TeamSettings{TeamID: prefix + "parent", AgentGuidance: "Parent task guidance"}
			data.TeamSettings[prefix+"child"] = domain.TeamSettings{TeamID: prefix + "child", ParentTeamID: prefix + "parent", AgentGuidance: "Child task guidance"}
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
		// An edit includes read access. A missing document has already been
		// filtered out, while a denied document lacks a usable role.
		type answers struct {
			role, public, private, closed, document, grant, environment string
		}
		expected := map[string]answers{
			"admin-private-outsider":  {"owner", "edit", "deny", "edit", "edit", "edit", "edit"},
			"admin":                   {"admin", "edit", "edit", "edit", "edit", "edit", "edit"},
			"member-private-outsider": {"member", "edit", "deny", "deny", "read", "edit", "deny"},
			"guest-explicit":          {"guest", "read", "deny", "deny", "read", "missing", "deny"},
			"sub-team-inheritance":    {"member", "edit", "edit", "deny", "deny", "missing", "deny"},
			"selected-empty":          {"owner", "deny", "deny", "deny", "missing", "missing", "edit"},
			"selected":                {"owner", "edit", "deny", "deny", "edit", "missing", "edit"},
			"app-scope":               {"owner", "edit", "deny", "deny", "edit", "missing", "edit"},
			"development":             {"admin", "edit", "edit", "edit", "edit", "edit", "edit"},
			"development-key":         {"admin", "edit", "edit", "edit", "edit", "edit", "edit"},
		}
		// issue_1 belongs to the private team and is shared with the guest.
		seesPrivateIssue := map[string]bool{"admin": true, "guest-explicit": true, "sub-team-inheritance": true, "development": true, "development-key": true}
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
				want := expected[actor.name]
				service := &server{store: f.probe, authDisabled: actor.development}
				for _, path := range []string{"/api/agent-tasks/task", "/api/realtime/changes", "/api/agent/tools"} {
					realtime := path == "/api/realtime/changes"
					for _, resource := range []struct{ kind, ref, access string }{
						{"project", prefix + "project", want.public},
						{"project", prefix + "project-slug", "deny"},
						{"project", "m2-unrelated", want.private},
						{"project", prefix + "closed-project", want.closed},
						{"document", prefix + "document", want.document},
						{"document", prefix + "document-old", want.document},
						{"document", prefix + "grant", want.grant},
						{codingEnvironmentAnchorResource, "environment", want.environment},
						{"document", "missing", "missing"},
					} {
						// Realtime carries only the viewer policy and team graph.
						access := resource.access
						if realtime && resource.kind == "project" {
							access = "deny"
						}
						if realtime && resource.kind == "document" {
							access = "missing"
						}
						task := domain.AgentTask{ID: prefix + "task", WorkspaceKey: workspace, TeamID: prefix + "child", CreatorID: f.data.Viewer.ID, ResourceType: resource.kind, ResourceID: resource.ref, Prompt: "Inspect TASK-12 and CTX-29"}
						var readAnswer []byte
						for _, editing := range []bool{false, true} {
							label := fmt.Sprintf("%s %s %s %s editing=%t", state, actor.name, path, resource.ref, editing)
							r := f.literalRequest(actor.user, actor.key, nil)
							r.Method, r.URL.Path = http.MethodGet, path
							ctx, closeOutputs := applicationOutputContext(r.Context())
							ctx = store.WithSQLStatementObserver(ctx, func(q string) {
								if strings.Contains(q, "issue_records") && (resource.kind != "project" || !strings.Contains(q, ",COUNT(*) FROM issue_records i WHERE ") || !strings.Contains(q, "GROUP BY")) {
									t.Errorf("%s read issue rows: %.120s", label, q)
								}
							})
							data, err := service.applicationTaskContext(r.WithContext(ctx), task, taskContextOptions{editing: editing, webhook: true})
							var wantErr error
							switch access {
							case "missing":
								wantErr = errNotFound
							case "deny":
								wantErr = store.ErrAuthForbidden
							case "read":
								if editing {
									wantErr = store.ErrAuthForbidden
								}
							case "edit":
							default:
								t.Fatalf("%s missing expectation", label)
							}
							if err != wantErr {
								t.Fatalf("%s got %v want %v", label, err, wantErr)
							}
							if err == nil {
								viewer := actor.user.ID
								if actor.development && !realtime {
									viewer = f.data.Viewer.ID
								}
								if data.Viewer.ID != viewer || data.ViewerRole != want.role || data.Workspace.ID != f.data.Workspace.ID || len(data.Issues) != 0 {
									t.Fatalf("%s wrong viewer, role, workspace or issues: %s %s", label, data.Viewer.ID, data.ViewerRole)
								}
								if !realtime && f.probe.MetadataWorkUsedForTesting() == 0 {
									t.Fatalf("%s output released early", label)
								}
								teams := actor.development || actor.key == nil && want.role != "guest"
								issues := 1
								if seesPrivateIssue[actor.name] {
									issues = 2
								}
								answer := checkTaskContextAnswer(t, service, ctx, data, task, at, prefix, label, path, teams, actor.development, issues)
								if editing && !bytes.Equal(answer, readAnswer) {
									t.Fatalf("%s read and edit rendering differ", label)
								}
								readAnswer = answer
							}
							closeOutputs()
							if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != 0 {
								t.Fatalf("%s retained work or decoded full metadata", label)
							}
							comparisons++
						}
					}
				}
			}
		}
		t.Logf("task context expectations checked=%d", comparisons)
	}
}

func checkTaskContextAnswer(t *testing.T, service *server, ctx context.Context, data domain.Bootstrap, task domain.AgentTask, at time.Time, prefix, label, path string, teams, development bool, issues int) []byte {
	t.Helper()
	body, _, _ := service.agentSessionEventBody(ctx, domain.ApplicationInstallation{}, task, data, agentSessionTarget{}, at)
	type resources struct {
		Project  domain.Project
		Document domain.Document
	}
	var event struct {
		resources
		AgentSession                          resources
		Action, OrganizationID, PromptContext string
		Guidance                              []map[string]any
	}
	if err := json.Unmarshal(body, &event); err != nil || event.Action != "created" || event.OrganizationID != data.Workspace.ID || !reflect.DeepEqual(event.resources, event.AgentSession) {
		t.Fatalf("%s incorrect event or nested resource: %v", label, err)
	}
	switch task.ResourceType {
	case "project":
		// The store drops null characters from saved text.
		names := map[string]string{prefix + "project": "Taskproject", "m2-unrelated": "Hidden", prefix + "closed-project": "Closed"}
		project := event.Project
		if len(data.Projects) != 1 || project.ID != task.ResourceID || project.Name != names[task.ResourceID] || !strings.Contains(event.PromptContext, project.Name) {
			t.Fatalf("%s incorrect project in event: %d projects, ID %q, name %q, prompt %.200q", label, len(data.Projects), project.ID, project.Name, event.PromptContext)
		}
		if project.ID == prefix+"project" {
			if project.Description != "Project detail" || project.Creator == nil || project.Creator.ID != task.CreatorID || !strings.Contains(event.PromptContext, "Project detail") {
				t.Fatalf("%s project details", label)
			}
			if path == "/api/agent-tasks/task" && (project.IssueCount != issues || data.Projects[0].IssueCount != issues) {
				t.Fatalf("%s project count=%d want %d", label, project.IssueCount, issues)
			}
		}
		if path == "/api/agent/tools" && !development && project.IssueCount != 0 {
			t.Fatalf("%s metadata count=%d", label, project.IssueCount)
		}
	case "document":
		id, title, content := prefix+"document", "Taskdocument", "Document detail"
		if task.ResourceID == prefix+"grant" {
			id, title, content = task.ResourceID, "Explicit document", ""
		}
		if len(data.Documents) != 1 || event.Document.ID != id || event.Document.Title != title || event.Document.Content != content || !strings.Contains(event.PromptContext, title) {
			t.Fatalf("%s incorrect document in event", label)
		}
	case codingEnvironmentAnchorResource:
		if event.Document.ID != "" || event.Project.ID != "" {
			t.Fatalf("%s unexpected event resource", label)
		}
	}
	prompt := workspaceAgentSystemPrompt(data, nil, nil, task.TeamID)
	guidance := agentGuidanceRules(data, task.TeamID)
	refs := findAgentMessageReferences(data, task.Prompt)
	if path != "/api/realtime/changes" {
		rules := []map[string]any{{"origin": "workspace", "body": "Workspace guidance"}}
		var ids []string
		if teams {
			rules = append(rules,
				map[string]any{"origin": "team", "body": "Parent task guidance", "teamId": prefix + "parent", "teamKey": "CTX", "teamName": "Context parent"},
				map[string]any{"origin": "team", "body": "Child task guidance", "teamId": prefix + "child", "teamKey": "TASK", "teamName": "Context child"},
			)
			ids = []string{"TASK-12", "CTX-29"}
		}
		if !reflect.DeepEqual(guidance, rules) || !reflect.DeepEqual(event.Guidance, rules) || !slices.Equal(refs.IssueIdentifiers, ids) {
			t.Fatalf("%s incorrect guidance or references: %v %v", label, guidance, refs.IssueIdentifiers)
		}
		if !strings.Contains(prompt, "Project update guidance") || !strings.Contains(prompt, "Personal guidance ") {
			t.Fatalf("%s missing update or personal guidance", label)
		}
		if agentWorkspacePolicy(data.WorkspaceSettings, data.ViewerRole) != nil || !agentWebAccess(data.WorkspaceSettings) {
			t.Fatalf("%s incorrect agent policy", label)
		}
	}
	raw, err := json.Marshal([]any{data.Workspace, data.Viewer, data.ViewerRole, data.Documents, data.Projects, prompt, guidance, body, refs.IssueIdentifiers, agentWorkspacePolicy(data.WorkspaceSettings, data.ViewerRole), agentWebAccess(data.WorkspaceSettings)})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestScaleApplicationTaskContextOutputOwner(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		r := f.literalRequest(f.data.Viewer, nil, nil)
		r.Method, r.URL.Path = http.MethodGet, "/api/agent-tasks/task"
		_, err := (&server{store: f.probe}).applicationTaskContext(r, domain.AgentTask{ResourceType: codingEnvironmentAnchorResource}, taskContextOptions{})
		if err == nil || f.probe.MetadataWorkUsedForTesting() != 0 {
			t.Fatal(fmt.Sprintf("unowned task context escaped: %v", err))
		}
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		ctx, closeOutputs := applicationOutputContext(cancelled)
		defer closeOutputs()
		_, err = (&server{store: f.probe}).applicationTaskContext(r.WithContext(ctx), domain.AgentTask{ResourceType: codingEnvironmentAnchorResource}, taskContextOptions{})
		if err == nil || f.probe.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("cancelled task context retained work")
		}
	}
}

func TestScaleApplicationTaskContextWebhookRows(t *testing.T) {
	checkTaskContextRows(t, []string{"project"}, 1,
		func(service *server, r *http.Request, task domain.AgentTask) (domain.Bootstrap, error) {
			data, err := service.applicationTaskContext(r, task, taskContextOptions{webhook: true})
			if err == nil && (len(data.Projects) != 1 || data.Projects[0].IssueCount != 1) {
				t.Error("expected one related issue in the project event")
			}
			return data, err
		})
}
