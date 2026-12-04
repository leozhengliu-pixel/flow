package main

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScaleMCPRecordGolden(t *testing.T) {
	repo, actor, ctx := costScaleFixture(t)
	service := &server{store: repo}
	var project domain.Project
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), actor.WorkspaceKey, "scale_p18.seeded", "", nil, func(data *domain.Bootstrap) error {
		project = domain.Project{ID: "p18-project", Name: "P18 target", SlugID: "new-p18", PreviousSlugIDs: []string{"old-p18"}, TeamIDs: []string{data.Teams[0].ID}, Description: "Body search target", Milestones: []domain.ProjectMilestone{{ID: "p18-milestone", Name: "Complete milestone", Description: "Full milestone history"}}}
		data.Projects = []domain.Project{project, {ID: "p18-name-first", Name: "p18-ambiguous", TeamIDs: project.TeamIDs}, {ID: "p18-ambiguous", Name: "Other project", TeamIDs: project.TeamIDs}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	call := func(name string, args map[string]any) any {
		t.Helper()
		result, err := service.callFlowTool(ctx, actor, name, args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return result
	}
	for _, spec := range []struct {
		args       map[string]any
		ids        []string
		nextCursor string
	}{
		{map[string]any{"limit": float64(1)}, []string{project.ID}, "1"},
		{map[string]any{"query": "body search"}, []string{project.ID}, ""},
		{map[string]any{"cursor": "bad"}, nil, ""},
		{map[string]any{"cursor": "9999"}, nil, ""},
	} {
		page := call("list_projects", spec.args).(map[string]any)
		var ids []string
		for _, row := range page["items"].([]domain.Project) {
			ids = append(ids, row.ID)
		}
		if !slices.Equal(ids, spec.ids) || page["nextCursor"] != spec.nextCursor {
			t.Fatalf("list_projects %v: ids=%v cursor=%v", spec.args, ids, page["nextCursor"])
		}
	}
	for _, ref := range []string{project.ID, project.Name, "old-p18"} {
		row := call("get_project", map[string]any{"query": ref}).(domain.Project)
		if row.ID != project.ID || row.Name != project.Name || row.SlugID != project.SlugID || row.Description != project.Description || !slices.Equal(row.TeamIDs, project.TeamIDs) || !slices.Equal(row.PreviousSlugIDs, project.PreviousSlugIDs) {
			t.Fatalf("project %q resolved to %+v", ref, row)
		}
	}
	if row := call("get_project", map[string]any{"query": "p18-ambiguous"}).(domain.Project); row.ID != "p18-name-first" {
		t.Fatalf("ambiguous project resolved to %q", row.ID)
	}
	milestones := call("list_milestones", map[string]any{"project": project.ID}).([]domain.ProjectMilestone)
	if len(milestones) != 1 || milestones[0].ID != "p18-milestone" || milestones[0].Name != "Complete milestone" || milestones[0].Description != "Full milestone history" {
		t.Fatalf("milestones=%+v", milestones)
	}
	page, err := json.Marshal(call("list_issues", map[string]any{"limit": float64(1)}))
	var issues struct {
		Items      []domain.Issue `json:"items"`
		NextCursor string         `json:"nextCursor"`
	}
	if err != nil || json.Unmarshal(page, &issues) != nil || len(issues.Items) != 0 || issues.NextCursor != "" {
		t.Fatalf("empty issue page: %s (%v)", page, err)
	}
	count, err := json.Marshal(call("count_issues", nil))
	if err != nil || string(count) != `{"count":0}` {
		t.Fatalf("empty issue count: %s (%v)", count, err)
	}
}

func TestScaleChatAuthorizationOnlyPreservesPolicy(t *testing.T) {
	repo, actor, ctx := costScaleFixture(t)
	s := &server{store: repo}
	identity := domain.ChatIdentity{UserID: actor.User.ID, AuthProvider: "password", AuthenticatedAt: time.Now().UTC()}
	if err := s.chatAuthorizedMutation(withChatIdentityAuthentication(ctx, identity), actor.WorkspaceKey, actor.User.ID, http.MethodGet, "/api/issue-records/bootstrap", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.chatAuthorizedMutation(ctx, actor.WorkspaceKey, actor.User.ID, http.MethodGet, "/api/issue-records/bootstrap", nil, nil); err == nil {
		t.Fatal("consent check accepted an unverified caller")
	}
	if err := s.chatAuthorizedMutation(withChatIdentityAuthentication(ctx, identity), actor.WorkspaceKey, actor.User.ID, http.MethodPost, "/api/api-keys", nil, nil); err == nil {
		t.Fatal("internal call escaped the route allowlist")
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), actor.WorkspaceKey, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.RequireTwoFactor, data.WorkspaceSettings.DisableAdminBypass = true, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.chatAuthorizedMutation(withChatIdentityAuthentication(ctx, identity), actor.WorkspaceKey, actor.User.ID, http.MethodGet, "/api/issue-records/bootstrap", nil, nil); err == nil {
		t.Fatal("new workspace MFA policy was bypassed")
	}
}

func TestScaleDelegationAndCrossWorkspace(t *testing.T) {
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		_, requester := resourceAccessScaleJoin(t, f, "P18 requester", idgen.New("p18-requester-")+"@example.test", "member", f.data.Teams[0].ID)
		private := "p18-private"
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p18.seeded", "", nil, func(data *domain.Bootstrap) error {
			data.Teams = append(data.Teams, domain.Team{ID: private, Key: "P18P", Private: true})
			data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
			data.Projects = append(data.Projects, domain.Project{ID: "p18-private-project", TeamIDs: []string{private}}, domain.Project{ID: "p18-public-project", Name: "Keep this title", TeamIDs: []string{data.Teams[0].ID}})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, private, requester.ID, "member", true); err != nil {
			t.Fatal(err)
		}
		actor := mcpActor{WorkspaceKey: f.data.Workspace.URLKey, User: f.data.Viewer, AuthorizationUserID: requester.ID, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
		ctx := context.WithValue(t.Context(), authUserContextKey{}, actor.User)
		// Requester sees this private team; the acting principal has not joined.
		if _, err := f.service.callFlowTool(ctx, actor, "get_project", map[string]any{"query": "p18-private-project"}); err == nil {
			t.Fatal("delegation widened the acting principal's access")
		}
		_, guest := resourceAccessScaleJoin(t, f, "P18 guest requester", idgen.New("p18-guest-")+"@example.test", "guest", f.data.Teams[0].ID)
		actor.AuthorizationUserID = guest.ID
		if _, err := f.service.callFlowTool(ctx, actor, "save_project", map[string]any{"id": "p18-public-project", "name": "Allowed guest edit"}); err != nil {
			t.Fatalf("guest project edit differs from HTTP: %v", err)
		}
		if _, err := f.service.callFlowTool(ctx, actor, "create_issue_label", map[string]any{"name": "Forbidden delegated label"}); err == nil {
			t.Fatal("delegated write bypassed the requester's HTTP permissions")
		}
		workspace, teamID := f.data.Workspace.URLKey, f.data.Teams[0].ID
		app, err := repo.InstallApplication(workspaceFixtureContext(t.Context()), workspace, domain.ApplicationInstallation{
			ClientID: idgen.New("p18-app-"), Name: "Portfolio helper", Active: true,
			InstalledBy: f.data.Viewer.ID, TeamIDs: []string{teamID}, Scopes: []string{"read", "write"},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		actor.User, actor.AuthorizationUserID = app.User(), requester.ID
		actor.APIKey = domain.APIKey{Actor: "app", OAuthClientID: app.ClientID, Scopes: app.Scopes, TeamRestriction: "selected", TeamIDs: app.TeamIDs}
		ctx = context.WithValue(store.ContextWithActor(t.Context(), actor.User), authUserContextKey{}, actor.User)
		ctx = context.WithValue(ctx, workspaceKeyContextKey{}, workspace)
		if _, err := f.service.callFlowTool(ctx, actor, "get_project", map[string]any{"query": "p18-private-project"}); err == nil {
			t.Fatal("requester's private team escaped the app's scope")
		}
		var webhooks []domain.DomainEvent
		repo.SetWebhookSink(func(key string, event domain.DomainEvent) {
			if key == workspace {
				webhooks = append(webhooks, event)
			}
		})
		const projectID = "p18-public-project"
		result, err := f.service.callFlowTool(ctx, actor, "save_project", map[string]any{"id": projectID, "name": "Delegated app edit"})
		repo.SetWebhookSink(nil)
		var project domain.Project
		if err != nil || jsonClone(result, &project) != nil || project.Name != "Delegated app edit" || project.ID != projectID {
			t.Fatal("delegated app edit did not reach the public project", err)
		}
		if !slices.ContainsFunc(webhooks, func(event domain.DomainEvent) bool {
			return event.Type == "project.updated" && event.AggregateID == projectID && event.ActorID == app.UserID
		}) {
			t.Fatal("project webhook lost the delegated app attribution")
		}
		key := store.RecordKey{Kind: "projects", ID: projectID}
		version, deleted, err := repo.RecordVersion(t.Context(), workspace, key)
		if err != nil || version == "" || deleted {
			t.Fatal("delegated project has no live record version", err)
		}
		if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		row, err := f.service.callFlowTool(ctx, actor, "get_project", map[string]any{"query": projectID})
		if err != nil || jsonClone(row, &project) != nil || project.Name != "Delegated app edit" || !slices.Equal(project.TeamIDs, []string{teamID}) {
			t.Fatal("SQL reload changed the delegated project", err)
		}
		if got, deleted, err := repo.RecordVersion(t.Context(), workspace, key); err != nil || got != version || deleted {
			t.Fatal("SQL reload changed the delegated project version", err)
		}
		actor.WorkspaceKey = idgen.New("p18-absent-workspace-")
		if _, err := f.service.callFlowTool(ctx, actor, "list_projects", nil); err == nil {
			t.Fatal("cross-workspace call succeeded")
		}
	}
}
