package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScaleApplicationTaskContextAccess(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		ws := f.data.Workspace.URLKey
		guest, author, outsider := f.principals[3].user, f.principals[2].user, f.principals[4].user
		authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/workspaces/"+ws+"/teams/"+f.public+"/members/"+author.ID, map[string]any{"member": true, "role": "owner"}, "", http.StatusNoContent)
		app := domain.User{ID: idgen.New("app_"), App: true, Active: true, AppTeamIDs: []string{f.public}}
		id := idgen.New("mention_")
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "scale_p21.task_access", "", nil, func(data *domain.Bootstrap) error {
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Visible", TeamIDs: []string{f.public},
				MemberIDs: []string{outsider.ID}, Milestones: []domain.ProjectMilestone{{ID: "release", Name: "Review @teammate"}},
				Comments: []domain.Comment{
					{ID: "public", Body: "Review @teammate", User: domain.User{ID: author.ID, Name: "Stored"}},
					{ID: "other", Body: "Follow up", User: domain.User{ID: outsider.ID, Name: "Original"}},
				},
			})
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: "CTX-91", Team: domain.Team{ID: f.public}, Project: &domain.ProjectSummary{ID: id}, State: data.States[0], Creator: data.Viewer})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateMentionTask(t.Context(), domain.AgentTask{ID: id, WorkspaceKey: ws, ResourceType: "project", ResourceID: id, TeamID: f.public, CreatorID: guest.ID, AppUserID: app.ID}); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, ws); err != nil {
			t.Fatal(err)
		}
		service := &server{store: f.probe}
		request := func(user domain.User) (*http.Request, func()) {
			r := f.literalRequest(user, nil, nil)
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
			r, closeOutputs := request(guest)
			defer closeOutputs()
			_, data, err := service.authorizedAgentTask(r, id, editing)
			if allowed {
				if err != nil || len(data.Projects) != 1 || data.Projects[0].IssueCount != 0 || data.ViewerRole != "guest" {
					t.Fatalf("guest access count or role: %v", err)
				}
				if !slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool {
					return member.TeamID == f.public && member.UserID == author.ID && member.Role == "owner"
				}) {
					t.Fatal("missing comment author's team role")
				}
				project := &data.Projects[0]
				comments := agentProjectComments(&data, store.ChildrenOf(project).Comments())
				if len(comments) != 2 || comments[0].User.Name != author.Name || comments[1].User.Name != "Original" || userByID(&data, outsider.ID) != nil || userByID(&data, app.ID) != nil {
					t.Fatal("guest comment authors or membership changed")
				}
				if !slices.Equal(project.MemberIDs, []string{outsider.ID}) || len(project.Milestones) != 1 || project.Milestones[0].Name != "Review @teammate" {
					t.Fatal("project members or milestones changed")
				}
			} else if err != errNotFound {
				t.Fatalf("expected refusal, got %v", err)
			}
		}
		check(false, true)
		check(true, false)
		r, closeOutputs := request(app)
		_, _, err := service.authorizedAgentTask(r, id, false)
		closeOutputs()
		if err != errNotFound {
			t.Fatalf("application without workspace membership: %v", err)
		}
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

func TestApplicationTaskLargeDirectory(t *testing.T) {
	for _, kind := range []string{"project", "document"} {
		t.Run(kind, func(t *testing.T) {
			f := newApplicationDeliveryFixture(t)
			ctx, repo := t.Context(), f.s.store
			hook := f.grant(t, false, f.team.ID)
			seed := repo.Bootstrap()
			app, err := repo.InstallApplication(ctx, f.workspace, domain.ApplicationInstallation{
				ClientID: store.BuiltinApplicationClientID, Name: "Flow", Builtin: true, Active: true, InstalledBy: seed.Viewer.ID,
				TeamIDs: []string{f.team.ID}, Scopes: []string{"read", "write", "app:mentionable", "app:assignable"},
			}, "")
			if err != nil {
				t.Fatal(err)
			}
			task := domain.AgentTask{WorkspaceKey: f.workspace, CreatorID: seed.Viewer.ID, TeamID: f.team.ID, ResourceType: kind, Prompt: "Summarize", Version: 1, Status: "pending"}
			input := map[string]any{"teamIds": []string{f.team.ID}}
			if kind == "project" {
				input["name"], input["description"] = "Timeline", "Check dates with @teammate"
				task.ResourceID = requestJSON[domain.Project](t, f.handler, http.MethodPost, "/api/projects?workspace="+f.workspace, input, http.StatusCreated).ID
			} else {
				input["title"], input["content"] = "Timeline", "Check dates with @teammate"
				task.ResourceID = requestJSON[domain.Document](t, f.handler, http.MethodPost, "/api/documents?workspace="+f.workspace, input, http.StatusCreated).ID
			}
			comment := requestJSON[domain.Comment](t, f.handler, http.MethodPost, "/api/"+kind+"s/"+task.ResourceID+"/comments?workspace="+f.workspace, map[string]any{"body": "Ask @teammate about dates"}, http.StatusCreated)
			task.CommentID = comment.ID
			f.s.authDisabled = false
			f.s.agent.Enabled, f.s.agent.ToolsEnabled, f.s.agent.WriteTools = true, true, true
			f.s.agent.WorkerSecret, f.s.agent.Runtime = testWorkerSecret, appconfig.AgentRuntimeWorker
			// Render from the full workspace independently of task read admission.
			full, ok, err := repo.BootstrapForUser(workspaceFixtureContext(ctx), f.workspace, seed.Viewer.ID)
			if err != nil || !ok {
				t.Fatal("full workspace", err)
			}
			full.Issues, full.Viewer, full.ViewerRole = nil, app.User(), "app"
			full.Projects = slices.DeleteFunc(full.Projects, func(p domain.Project) bool { return p.ID != task.ResourceID })
			full.Documents = slices.DeleteFunc(full.Documents, func(d domain.Document) bool { return d.ID != task.ResourceID })
			if err := repo.EditInstalledMetadataFixtureForTesting(ctx, f.workspace, []string{"users"}, func(data *domain.Bootstrap) {
				for len(data.Users) < 5000 {
					data.Users = append(data.Users, domain.User{ID: idgen.New("unrelated_")})
				}
			}); err != nil {
				t.Fatal(err)
			}
			restore := repo.SetMetadataWorkLimitForTesting(128 << 20)
			defer restore()
			deliver := func(user string) {
				t.Helper()
				task.ID, task.AppUserID, task.DeliveryLease = idgen.New("mention_"), user, ""
				if err := repo.CreateMentionTask(ctx, task); err != nil {
					t.Fatal(err)
				}
				if ok, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !ok {
					t.Fatal("claim", err)
				}
				f.s.deliverApplicationTask(ctx, task)
			}
			deliver(f.installed.UserID)
			delivery, sent := f.delivery(t, hook, task.ID)
			var event, want struct{ PromptContext string }
			body, _, _ := f.s.agentSessionEventBody(ctx, f.installed, task, full, agentSessionTarget{}, time.Now())
			if !sent || json.Unmarshal(body, &want) != nil || json.Unmarshal(delivery.Payload, &event) != nil || event != want || !strings.Contains(event.PromptContext, "Timeline") || !strings.Contains(event.PromptContext, "Check dates with @teammate") || !strings.Contains(event.PromptContext, "Ask @teammate about dates") {
				t.Fatalf("delivery=%t prompt=%q want %q", sent, event.PromptContext, want.PromptContext)
			}
			deliver(app.UserID)
			claimed := runtimeJSON[struct{ Runs []store.AgentRun }](t, f.handler, runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/claim", worker: "w1", body: map[string]any{"free": map[string]int{"thread": 1}}}, 200)
			if len(claimed.Runs) != 1 || claimed.Runs[0].SessionID != task.ID {
				t.Fatal("missing worker run")
			}
			call := runtimeCall{method: http.MethodGet, path: "/internal/agent-runtime/runs/" + claimed.Runs[0].ID + "/payload", worker: "w1"}
			payload := runtimeJSON[workerThreadPayload](t, f.handler, call, 200)
			messages := f.s.builtinThreadMessages(httptest.NewRequest(http.MethodGet, "/", nil), task, full, nil)
			if payload.Thread == nil || len(payload.Context.Messages) == 0 || payload.Context.Messages[0].Content != messages[1].Content || payload.Context.System != messages[0].Content {
				t.Fatal("worker prompt changed")
			}
			app.TeamIDs = []string{f.other.ID}
			if _, err := repo.InstallApplication(ctx, f.workspace, app, ""); err != nil {
				t.Fatal(err)
			}
			runtimeJSON[map[string]any](t, f.handler, call, http.StatusForbidden)
		})
	}
}
