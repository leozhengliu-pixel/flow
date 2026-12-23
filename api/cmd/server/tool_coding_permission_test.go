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
	// A follow-up by another editor also runs as that person.
	actor := mcpActor{WorkspaceKey: f.key, User: app.User(), AuthorizationUserID: f.people["author"].ID}
	if _, err := f.service.callFlowTool(mcpRouteContext(ctx, actor), actor, startCodingSessionTool, map[string]any{"issueId": issue.ID, "prompt": "Fix the bug", "environmentId": "web"}); err != nil {
		t.Fatal(err)
	}
	if len(fake.sessions) != 2 {
		t.Fatal("expected a separate session for the editor")
	}
	for _, session := range fake.sessions {
		if session.CreatorID == f.people["admin"].ID && len(fake.turns(session.ID)) != 1 {
			t.Error("unexpected turn on the delegation")
		}
	}
	call(issue.ID, app.User(), "author", true, false)
	call(issue.ID, app.User(), "guest", true, true)
}
