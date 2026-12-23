package main

import (
	"net/http"
	"testing"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
)

func TestCodingToolRequester(t *testing.T) {
	f := newCommentToolFixture(t)
	f.feature(t, "coding-sessions", true)
	f.feature(t, "ai-agent", true)
	f.service.coding = &codingServices{config: appconfig.CodingConfig{Enabled: true}}
	previous := codingTriggerStore
	t.Cleanup(func() { codingTriggerStore = previous })
	var fake *fakeCodingStore
	codingTriggerStore = func(*server) any { return fake }
	call := func(issue string, user domain.User, person string, allow, approval bool) {
		t.Helper()
		fake = newFakeCodingStore(githubEnvironment("web", "acme/web"))
		actor := mcpActor{User: user, WorkspaceKey: f.key, AuthorizationUserID: f.people[person].ID}
		args := map[string]any{"issueId": issue, "prompt": "Fix the bug", "environmentId": "web"}
		ctx := mcpRouteContext(workspaceFixtureContext(t.Context()), actor)
		result, err := f.service.callFlowTool(ctx, actor, startCodingSessionTool, args)
		if (len(fake.sessions) == 1) != allow {
			t.Errorf("role %s for %s: expected session=%v, got %v %v", user.Name, person, allow, result, err)
		}
		for _, session := range fake.sessions {
			if session.CreatorID != firstNonEmpty(actor.AuthorizationUserID, user.ID) || (session.Phase == domain.CodingPhaseAwaitingApproval) != approval {
				t.Errorf("wrong creator or approval for %s: %q %s", person, session.CreatorID, session.Phase)
			}
		}
	}
	for _, person := range []string{"admin", "author", "outsider"} {
		call(f.issue, f.people[person], "", person != "outsider", false)
		call(f.issue, f.app, person, person != "outsider", false)
	}
	call(f.issue, f.app, "", true, false)
	f.share(t, f.issue, map[string]string{"outsider": "commenter"})
	call(f.issue, f.people["outsider"], "", false, false)
	call(f.issue, f.app, "outsider", false, false)
	call(f.issue, f.people["guest"], "", false, false)
	call(f.issue, f.app, "guest", true, true)
	f.change(t, func(data *domain.Bootstrap) {
		data.Asks = append(data.Asks, domain.Ask{ID: "external", Source: "email", TeamID: f.data.Teams[0].ID, IssueID: f.issue})
	})
	call(f.issue, f.people["author"], "", true, true)
	call(f.issue, f.app, "author", true, true)
	f.change(t, func(data *domain.Bootstrap) { data.WorkspaceSettings.PreventGuestAgents = true })
	call(f.issue, f.app, "guest", false, false)
	f.change(t, func(data *domain.Bootstrap) { data.WorkspaceSettings.PreventGuestAgents = false })
	f.feature(t, "ai-agent", false)
	call(f.issue, f.people["admin"], "", false, false)
	call(f.issue, f.app, "author", false, false)
	f.feature(t, "ai-agent", true)
	f.change(t, func(data *domain.Bootstrap) { data.WorkspaceSettings.HIPAACompliance = true })
	call(f.issue, f.people["author"], "", false, false)
	f.change(t, func(data *domain.Bootstrap) { data.WorkspaceSettings.HIPAACompliance = false })
	_, err := f.repository.EnsureBuiltinApplication(workspaceFixtureContext(t.Context()), f.key, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, finish := beginMetadataOutputReads(workspaceFixtureContext(t.Context()))
	defer finish()
	app, err := f.repository.ApplicationByUser(ctx, f.service.builtinAgentUserID(t.Context(), f.key))
	if err != nil {
		t.Fatal(err)
	}
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"teamId": f.data.Teams[0].ID, "title": "Delegated", "delegateId": app.UserID}, f.key, http.StatusCreated)
	if issue.AgentSessionID == "" {
		t.Fatal("missing delegation")
	}
	call(issue.ID, app.User(), "admin", true, false)
	for _, session := range fake.sessions {
		if session.AgentSessionID != issue.AgentSessionID || session.Source != domain.CodingSourceIssue {
			t.Fatal("expected the delegation session")
		}
	}
	// An editor joins the delegation under their own name, even without a
	// repository choice. A guest waits separately for approval.
	ask := func(user domain.User, person, prompt string) {
		t.Helper()
		actor := mcpActor{WorkspaceKey: f.key, User: user, AuthorizationUserID: f.people[person].ID}
		if _, err := f.service.callFlowTool(mcpRouteContext(ctx, actor), actor, startCodingSessionTool, map[string]any{"issueId": issue.ID, "prompt": prompt}); err != nil {
			t.Fatal(err)
		}
	}
	ask(app.User(), "author", "Fix the second bug")
	if len(fake.sessions) != 1 {
		t.Error("editor should join the delegation")
	}
	ask(app.User(), "guest", "Fix the third bug")
	ask(app.User(), "outsider", "Fix the fourth bug")
	ask(f.people["colleague"], "", "Fix the second bug")
	if len(fake.sessions) != 2 {
		t.Errorf("expected delegation and guest approval, got %d sessions", len(fake.sessions))
	}
	for _, session := range fake.sessions {
		turns := fake.turns(session.ID)
		if session.CreatorID == f.people["guest"].ID {
			if session.Phase != domain.CodingPhaseAwaitingApproval || session.AgentSessionID == issue.AgentSessionID {
				t.Error("guest needs separate approval")
			}
			continue
		}
		if session.AgentSessionID != issue.AgentSessionID || session.CreatorID != f.people["admin"].ID || len(turns) != 3 || turns[1].AuthorID != f.people["author"].ID || turns[2].AuthorID != f.people["colleague"].ID {
			t.Errorf("delegation should contain the original request and both editors' own turns, got %d turns", len(turns))
		}
	}
	for id, session := range fake.sessions {
		if session.AgentSessionID != issue.AgentSessionID {
			continue
		}
		session.Phase = domain.CodingPhaseDone
		fake.sessions[id] = session
		actor := mcpActor{WorkspaceKey: f.key, User: app.User(), AuthorizationUserID: f.people["author"].ID}
		result, err := f.service.callFlowTool(mcpRouteContext(ctx, actor), actor, startCodingSessionTool, map[string]any{"issueId": issue.ID, "prompt": "Fix another bug", "environmentId": "web"})
		answer, ok := result.(map[string]any)
		if err != nil || !ok || answer["started"] != false || answer["message"] == nil || len(fake.turns(id)) != 3 {
			t.Errorf("completed delegation: %v %v", result, err)
		}
	}
	call(issue.ID, app.User(), "outsider", false, false)
	call(issue.ID, app.User(), "author", true, false)
	call(issue.ID, app.User(), "guest", true, true)
}
