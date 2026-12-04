package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func (f *mcpContractFixture) objectWith(t *testing.T, secret, name string, args map[string]any) map[string]any {
	t.Helper()
	return mcpSuccess(t, f.callWith(t, secret, name, args)).(map[string]any)
}

func (f *mcpContractFixture) statusesWith(t *testing.T, secret, team string) map[string]string {
	t.Helper()
	response := f.callWith(t, secret, "list_issue_statuses", map[string]any{"team": team})
	var items []struct{ ID, Name string }
	if err := json.Unmarshal([]byte(mcpResultText(t, response)), &items); err != nil {
		t.Fatal(err)
	}
	result := map[string]string{}
	for _, item := range items {
		result[item.Name] = item.ID
	}
	return result
}

func mcpDeniedMessage(t *testing.T, f *mcpContractFixture, secret, name string, args map[string]any) string {
	t.Helper()
	response := f.callWith(t, secret, name, args)
	if response["error"] != nil {
		raw, _ := json.Marshal(response["error"])
		return string(raw)
	}
	result := response["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("%s unexpectedly succeeded: %v", name, result["structuredContent"])
	}
	return result["content"].([]any)[0].(map[string]any)["text"].(string)
}

func TestMCPSaveIssueInheritedWorkflowCredentialScopes(t *testing.T) {
	f := newMCPContractFixture(t)
	const localized = "进行中"
	parent := f.objectWith(t, f.secret, "save_team", map[string]any{
		"name": "Parent workflow", "key": "PWF", "private": true,
		"states": []map[string]any{{"name": localized, "type": "started"}, {"name": "In Review", "type": "started"}},
	})
	child := f.objectWith(t, f.secret, "save_team", map[string]any{"name": "Child workflow", "key": "CWF", "parentTeam": "PWF"})
	parentID, childID := parent["id"].(string), child["id"].(string)
	both := f.addMCPKey(t, "both-workflow-teams", f.data.Viewer.ID, []string{"read", "write"}, []string{parentID, childID})
	childOnly := f.addMCPKey(t, "child-workflow-team", f.data.Viewer.ID, []string{"read", "write"}, []string{childID})
	parentStates := f.statusesWith(t, both, "PWF")
	for _, name := range []string{"Todo", "In Progress", localized, "In Review"} {
		if parentStates[name] == "" {
			t.Fatalf("parent workflow is missing %q: %v", name, parentStates)
		}
	}

	const title = "Child issue"
	const description = "Description-only control"
	issue := f.objectWith(t, both, "save_issue", map[string]any{"title": title, "team": "CWF", "state": parentStates["Todo"]})
	id := issue["id"].(string)
	checkIssue := func(t *testing.T, secret, state, body string) {
		t.Helper()
		got := f.objectWith(t, secret, "get_issue", map[string]any{"id": id})
		if got["status"] != state || got["title"] != title || got["description"] != body || got["team"].(map[string]any)["id"] != childID {
			t.Fatalf("get_issue returned status %q, title %q, description %q and team %v; want %q, %q, %q and CWF",
				got["status"], got["title"], got["description"], got["team"], state, title, body)
		}
	}
	checkIssue(t, both, "Todo", "")
	f.objectWith(t, childOnly, "save_issue", map[string]any{"id": id, "description": description})
	checkIssue(t, childOnly, "Todo", description)

	for _, scope := range []struct{ name, secret string }{{"parent_and_child", both}, {"child_only", childOnly}} {
		t.Run(scope.name, func(t *testing.T) {
			for _, input := range []struct{ name, value string }{{"name", localized}, {"id", parentStates[localized]}} {
				t.Run(input.name, func(t *testing.T) {
					f.objectWith(t, both, "save_issue", map[string]any{"id": id, "state": parentStates["Todo"]})
					checkIssue(t, scope.secret, "Todo", description)
					f.objectWith(t, scope.secret, "save_issue", map[string]any{"id": id, "state": input.value})
					checkIssue(t, scope.secret, localized, description)
				})
			}
		})
	}

	t.Run("status_reads", func(t *testing.T) {
		if childStates := f.statusesWith(t, childOnly, "CWF"); !maps.Equal(childStates, parentStates) {
			t.Errorf("child statuses = %v; want inherited workflow %v", childStates, parentStates)
		}
		for key, input := range map[string]string{"id": parentStates[localized], "name": localized} {
			got := f.objectWith(t, childOnly, "get_issue_status", map[string]any{"team": "CWF", key: input})
			if got["id"] != parentStates[localized] || got["name"] != localized {
				t.Errorf("get_issue_status by %s = %v", key, got)
			}
		}
	})

	t.Run("status_filter", func(t *testing.T) {
		f.objectWith(t, childOnly, "save_issue", map[string]any{"id": id, "state": parentStates[localized]})
		checkIssue(t, childOnly, localized, description)
		other := f.objectWith(t, childOnly, "save_issue", map[string]any{"title": "Other started issue", "team": "CWF", "state": "In Progress"})
		if got := f.objectWith(t, childOnly, "get_issue", map[string]any{"id": other["id"]}); got["status"] != "In Progress" {
			t.Fatalf("get_issue returned status %q for the other started issue", got["status"])
		}
		for _, query := range []string{localized, parentStates[localized]} {
			args := map[string]any{"team": "CWF", "state": query}
			items := f.objectWith(t, childOnly, "list_issues", args)["items"].([]any)
			if len(items) != 1 || items[0].(map[string]any)["id"] != id {
				t.Errorf("list_issues with state %q returned %v", query, items)
			}
			if count := f.objectWith(t, childOnly, "count_issues", args)["count"]; count != float64(1) {
				t.Errorf("count_issues with state %q returned %v", query, count)
			}
		}
	})

	t.Run("scope_and_rejected_update", func(t *testing.T) {
		workspaceStates := f.statusesWith(t, f.secret, "TST")
		if workspaceStates["Todo"] == "" || workspaceStates["Todo"] == parentStates["Todo"] {
			t.Fatalf("fixture needs a different state outside the child workflow: %v", workspaceStates)
		}
		f.objectWith(t, both, "save_issue", map[string]any{"id": id, "state": parentStates["Todo"]})
		checkIssue(t, childOnly, "Todo", description)
		mcpDeniedWith(t, f, childOnly, "save_issue", map[string]any{"id": id, "state": workspaceStates["Todo"], "title": "Rejected", "description": "Rejected"}, "state")
		checkIssue(t, childOnly, "Todo", description)

		parentIssue := f.objectWith(t, both, "save_issue", map[string]any{"title": "Parent issue", "team": "PWF"})
		parentArgs := map[string]any{"id": parentIssue["id"]}
		mcpDeniedWith(t, f, childOnly, "get_issue", parentArgs, "not found")
		mcpDeniedWith(t, f, childOnly, "save_issue", map[string]any{"id": parentIssue["id"], "state": parentStates[localized], "title": "Rejected"}, "not found")
		if got := f.objectWith(t, both, "get_issue", parentArgs); got["title"] != "Parent issue" || got["status"] != parentIssue["state"].(map[string]any)["name"] {
			t.Fatalf("parent issue changed: %v", got)
		}
		mcpDeniedWith(t, f, childOnly, "list_issue_statuses", map[string]any{"team": "PWF"}, "not found")
	})

	t.Run("rest_workflow", func(t *testing.T) {
		request := func(method, path string, body any, status int) []byte {
			t.Helper()
			_, raw := bearer(t, method, f.host.URL+path, childOnly, body, status)
			return raw
		}
		checkStates := func(states []domain.WorkflowState) {
			t.Helper()
			got := make(map[string]string, len(states))
			for _, state := range states {
				got[state.Name] = state.ID
			}
			if len(states) != len(parentStates) || !maps.Equal(got, parentStates) {
				t.Fatalf("REST workflow = %v; want %v", got, parentStates)
			}
		}
		checkStates(decodeInto[[]domain.WorkflowState](t, request(http.MethodGet, "/api/teams/"+childID+"/states", nil, http.StatusOK)))
		directory := "/api/workflow-states?teamId="
		checkStates(decodeInto[connection[domain.WorkflowState]](t, request(http.MethodGet, directory+childID, nil, http.StatusOK)).Nodes)
		if got := decodeInto[connection[domain.WorkflowState]](t, request(http.MethodGet, directory+parentID, nil, http.StatusOK)); len(got.Nodes) != 0 {
			t.Fatalf("parent directory = %v", got.Nodes)
		}
		if state := decodeInto[domain.WorkflowState](t, request(http.MethodGet, "/api/workflow-states/"+parentStates[localized], nil, http.StatusOK)); state.Name != localized {
			t.Fatalf("GET inherited workflow state = %v", state)
		}
		path := "/api/issue-records/" + id
		request(http.MethodPatch, path, map[string]any{"stateId": parentStates[localized]}, http.StatusOK)
		checkIssue(t, childOnly, localized, description)
		outside := f.statusesWith(t, f.secret, "TST")["Todo"]
		request(http.MethodPatch, path, map[string]any{"stateId": outside, "title": "Rejected", "description": "Rejected"}, http.StatusBadRequest)
		checkIssue(t, childOnly, localized, description)
	})
}

func TestMCPWorkflowStateMatchOrder(t *testing.T) {
	data := domain.Bootstrap{States: []domain.WorkflowState{
		{ID: "reserved", Name: "Reserved", Type: "started", Reserved: true},
		{ID: "later-position", Name: "A", Type: "started", Position: 3},
		{ID: "later-name", Name: "Review", Type: "started", Position: 1},
		{ID: "b", Name: "REVIEW", Type: "started", Position: 1},
		{ID: "a", Name: "REVIEW", Type: "started", Position: 1},
		{ID: "done", Name: "Custom state", Type: "started", Position: 3},
		{ID: "completed", Name: "done", Type: "completed", Position: 2},
	}}
	states := statesForTeam(&data, "team")
	for _, test := range []struct{ input, want string }{
		{"done", "done"}, // Exact ID wins over a name and an alias.
		{"Review", "later-name"},
		{"review", "a"},
		{"处理中", "a"},
		{"started", "a"},
		{"completed", "completed"},
		{"reserved", "reserved"},
	} {
		state, err := resolveMCPState(states, test.input)
		if err != nil || state.ID != test.want {
			t.Errorf("resolveMCPState(%q) = %v, %v; want %q", test.input, state, err, test.want)
		}
	}
}

// A member saves issues in a private team that has its own workflow, and in a team that inherits its parent's.
// Listing, name/ID/type resolution and the store's validation must agree on one effective state set.
func TestMCPSaveIssueResolvesStatesInTheTargetTeamsEffectiveWorkflow(t *testing.T) {
	f := newMCPContractFixture(t)
	if err := f.repository.UpdateMemberRole(t.Context(), f.data.Workspace.ID, "usr_member", "member"); err != nil {
		t.Fatal(err)
	}
	member := f.addMCPKey(t, "member-key", "usr_member", []string{"read", "write"}, nil)
	admin := f.secret
	custom := []map[string]any{{"name": "Intake", "type": "backlog"}, {"name": "Doing", "type": "started"}, {"name": "Shipped", "type": "completed"}, {"name": "Dropped", "type": "canceled"}, {"name": "Shared name", "type": "started"}}
	f.objectWith(t, member, "save_team", map[string]any{"name": "Secret", "key": "SEC", "private": true, "states": custom})
	f.objectWith(t, admin, "save_team", map[string]any{"name": "Hidden", "key": "HID", "private": true, "states": custom})
	f.objectWith(t, member, "save_team", map[string]any{"name": "Plain", "key": "PLN"})
	f.objectWith(t, admin, "save_team", map[string]any{"name": "Child", "key": "CHD", "parentTeam": "SEC", "members": []string{"Test member"}})
	stored := func(id string) string {
		issue, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, id)
		if err != nil {
			t.Fatal(err)
		}
		return issue.State.ID + "|" + issue.Team.Key
	}

	secret := f.statusesWith(t, member, "SEC")
	for name, stateID := range secret {
		if stateID == "state_todo" || stateID == "state_backlog" {
			t.Fatalf("a team with its own workflow lists workspace state %s %s", name, stateID)
		}
	}
	for _, name := range []string{"Intake", "Doing", "Shipped", "Dropped", "Shared name"} {
		if secret[name] == "" {
			t.Fatalf("custom state %q is not listed: %v", name, secret)
		}
	}
	plain := f.statusesWith(t, member, "PLN")
	if plain["Todo"] == "" || plain["Doing"] != "" {
		t.Fatalf("a team on the default workflow lists %v", plain)
	}

	issue := f.objectWith(t, member, "save_issue", map[string]any{"title": "private work", "team": "SEC"})
	id := issue["id"].(string)
	// Name, exact ID and type resolve to the team's own state, and every read path agrees.
	for _, tc := range []struct{ state, want string }{{"Doing", "Doing"}, {secret["Shipped"], "Shipped"}, {"canceled", "Canceled"}, {"Dropped", "Dropped"}, {"intake", "Intake"}} {
		f.objectWith(t, member, "save_issue", map[string]any{"id": id, "state": tc.state})
		if got := stored(id); got != secret[tc.want]+"|SEC" {
			t.Fatalf("state %q: persisted %s, want %s", tc.state, got, secret[tc.want])
		}
		if raw, _ := json.Marshal(f.objectWith(t, member, "get_issue", map[string]any{"id": id})); !strings.Contains(string(raw), tc.want) {
			t.Fatalf("state %q: get_issue does not show %s: %s", tc.state, tc.want, raw)
		}
	}
	created := f.objectWith(t, member, "save_issue", map[string]any{"title": "born doing", "team": "SEC", "state": "Doing"})
	if got := stored(created["id"].(string)); got != secret["Doing"]+"|SEC" {
		t.Fatalf("created issue: %s", got)
	}

	// The same name in another team never resolves to that team's ID.
	hidden := f.statusesWith(t, admin, "HID")
	if hidden["Shared name"] == secret["Shared name"] {
		t.Fatal("fixture: ids collide")
	}
	if message := mcpDeniedMessage(t, f, member, "save_issue", map[string]any{"id": id, "state": hidden["Shared name"]}); !strings.Contains(message, "state") {
		t.Fatalf("another team's state ID: %q", message)
	}
	f.objectWith(t, member, "save_issue", map[string]any{"id": id, "state": "Shared name"})
	if got := stored(id); got != secret["Shared name"]+"|SEC" {
		t.Fatalf("same-named state persisted %s, want %s", got, secret["Shared name"])
	}

	// Invalid and workspace-default states are rejected, never replaced by a default.
	for _, state := range []string{"Nope", plain["Todo"]} {
		if message := mcpDeniedMessage(t, f, member, "save_issue", map[string]any{"id": id, "state": state}); !strings.Contains(message, "state") {
			t.Fatalf("state %q: %q", state, message)
		}
	}
	if got := stored(id); got != secret["Shared name"]+"|SEC" {
		t.Fatalf("a rejected state changed the issue to %s", got)
	}

	// A team the member cannot see.
	mcpDeniedWith(t, f, member, "list_issue_statuses", map[string]any{"team": "HID"}, "not found")
	mcpDeniedWith(t, f, member, "save_issue", map[string]any{"title": "x", "team": "HID", "state": "Doing"}, "not found")

	// A child team inherits its parent's workflow.
	child := f.statusesWith(t, member, "CHD")
	if child["Doing"] != secret["Doing"] || len(child) != len(secret) {
		t.Fatalf("inherited statuses %v, parent %v", child, secret)
	}
	inherited := f.objectWith(t, member, "save_issue", map[string]any{"title": "child work", "team": "CHD", "state": "Doing"})
	if got := stored(inherited["id"].(string)); got != secret["Doing"]+"|CHD" {
		t.Fatalf("inherited: %s", got)
	}

	// Moving across teams with a state resolves in the destination.
	if message := mcpDeniedMessage(t, f, member, "save_issue", map[string]any{"id": id, "team": "PLN", "state": "Doing"}); !strings.Contains(message, "state") {
		t.Fatalf("source team's state in destination: %q", message)
	}
	f.objectWith(t, member, "save_issue", map[string]any{"id": id, "team": "PLN", "state": "Todo"})
	if got := stored(id); got != plain["Todo"]+"|PLN" {
		t.Fatalf("moved issue: %s, want %s", got, plain["Todo"])
	}
}
