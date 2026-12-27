package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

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
