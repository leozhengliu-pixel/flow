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
								data, err := service.applicationTaskContext(r, task, taskContextOptions{editing: editing, webhook: true})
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
		if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, guest.ID); err != nil {
			t.Fatal(err)
		}
		check(false, false)
	}
}

func TestScaleApplicationTaskContextBudget(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		ws, viewer, id := f.data.Workspace.URLKey, f.data.Viewer, idgen.New("mention_")
		task := domain.AgentTask{ID: id, WorkspaceKey: ws, ResourceType: codingEnvironmentAnchorResource, ResourceID: "environment", TeamID: f.public, CreatorID: viewer.ID}
		if err := repo.CreateMentionTask(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		service := &server{store: f.probe}
		request := func(method, suffix string) (*http.Request, func()) {
			r := f.literalRequest(viewer, nil, nil)
			r.Method, r.URL.Path = method, "/api/agent-tasks/"+id+suffix
			r.SetPathValue("id", id)
			ctx, closeOutputs := applicationOutputContext(r.Context())
			return r.WithContext(ctx), closeOutputs
		}
		r, closeOutputs := request(http.MethodGet, "")
		_, _, err := service.authorizedAgentTask(r, id, true)
		closeOutputs()
		if err != nil {
			t.Fatal("accessible task", err)
		}
		defer f.probe.SetMetadataWorkLimitForTesting(1)()
		for _, route := range []struct {
			method, suffix string
			handle         http.HandlerFunc
		}{
			{http.MethodPost, "/activities", service.appendApplicationAgentActivity},
			{http.MethodPatch, "", service.updateApplicationAgentTask},
			{http.MethodPost, "/archive", service.archiveApplicationAgentTask},
		} {
			r, closeOutputs := request(route.method, route.suffix)
			w := httptest.NewRecorder()
			route.handle(w, r)
			closeOutputs()
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Errorf("%s %s budget returned %d, Retry-After=%q", r.Method, r.URL.Path, w.Code, w.Header().Get("Retry-After"))
			}
		}
		session := domain.CodingSession{AgentSessionID: id, CreatorID: viewer.ID, WorkspaceKey: ws}
		r, closeOutputs = request(http.MethodGet, "")
		err = service.codingSessionAnchorAccess(r, session, false)
		closeOutputs()
		if err != store.ErrMetadataWorkBudget {
			t.Errorf("coding anchor budget: %v", err)
		}
	}
}

func TestScaleApplicationTaskContextDelivery(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	hook := f.grant(t, false, f.team.ID)
	project := requestJSON[domain.Project](t, f.handler, http.MethodPost, "/api/projects?workspace="+f.workspace, map[string]any{"name": "Session counts", "teamIds": []string{f.team.ID, f.other.ID}}, http.StatusCreated)
	create := func(team domain.Team, title string) domain.Issue {
		t.Helper()
		return requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace="+f.workspace, map[string]any{"title": title, "teamId": team.ID, "projectId": project.ID}, http.StatusCreated)
	}
	create(f.team, "Visible")
	create(f.other, "Other team")
	moved := create(f.team, "Moved")
	trashed := create(f.team, "Trashed")
	requestJSON[domain.Issue](t, f.handler, http.MethodPatch, "/api/issues/"+moved.ID+"?workspace="+f.workspace, map[string]any{"projectId": ""}, http.StatusOK)
	requestJSON[any](t, f.handler, http.MethodDelete, "/api/issues/"+trashed.ID+"?workspace="+f.workspace, nil, http.StatusNoContent)
	task := domain.AgentTask{ID: idgen.New("mention_"), WorkspaceKey: f.workspace, AppUserID: f.installed.UserID, CreatorID: f.s.store.Bootstrap().Viewer.ID, TeamID: f.team.ID, ResourceType: "project", ResourceID: project.ID, Version: 1}
	if err := f.s.store.CreateMentionTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	claim := func() {
		t.Helper()
		if ok, err := f.s.store.ClaimApplicationTask(t.Context(), &task); err != nil || !ok {
			t.Fatalf("claim=%v err=%v", ok, err)
		}
	}
	f.s.authDisabled = false
	claim()
	var retry time.Time
	var restore func()
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		// This directory reservation follows installation and task access.
		if restore == nil && strings.HasSuffix(q, ") projection_work") {
			restore = f.s.store.SetMetadataWorkLimitForTesting(1)
		}
		if strings.HasPrefix(q, "UPDATE application_agent_tasks SET lease_until='',next_attempt=") {
			stamp, _ := args[0].(string)
			retry, _ = time.Parse(time.RFC3339Nano, stamp)
		}
	})
	start := time.Now()
	f.s.deliverApplicationTask(ctx, task)
	end := time.Now()
	if restore == nil {
		t.Fatal("task context directory reservation was not reached")
	}
	restore()
	pending, err := f.s.store.AgentTask(t.Context(), f.workspace, task.ID)
	if err != nil || pending.Status != "pending" || pending.Version != task.Version {
		t.Fatalf("after refusal: status=%s version=%d err=%v", pending.Status, pending.Version, err)
	}
	if _, sent := f.delivery(t, hook, task.ID); sent {
		t.Fatal("delivery recorded before retry")
	}
	if retry.Before(start.Add(time.Minute)) || retry.After(end.Add(time.Minute)) {
		t.Fatalf("busy delivery rescheduled for %v", retry)
	}
	claim()
	f.s.deliverApplicationTask(t.Context(), task)
	delivery, ok := f.delivery(t, hook, task.ID)
	var event struct {
		Project      domain.Project
		AgentSession struct{ Project domain.Project }
	}
	if err := json.Unmarshal(delivery.Payload, &event); !ok || err != nil || event.Project.ID != project.ID || event.Project.IssueCount != 1 || !reflect.DeepEqual(event.AgentSession.Project, event.Project) {
		t.Fatalf("delivered=%t project counts=%d/%d err=%v", ok, event.Project.IssueCount, event.AgentSession.Project.IssueCount, err)
	}
}
