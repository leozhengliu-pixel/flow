package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func workflowOrderIDs(states []domain.WorkflowState) []string {
	ids := make([]string, len(states))
	for i, state := range states {
		ids[i] = state.ID
	}
	return ids
}

func sharedWorkflowDatabase(t *testing.T) *scaleDatabase {
	t.Helper()
	db := newScaleDatabase(t)
	// Add a second shared status in one group so the page can move it.
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.shared_status", "", nil, func(data *domain.Bootstrap) error {
		data.States = append(data.States, domain.WorkflowState{ID: "state_review", Name: "Review", Type: "started", Position: 2.5})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestWorkflowStateTwoEditors(t *testing.T) {
	db := sharedWorkflowDatabase(t)
	if err := db.repo.SetTeamMembership(t.Context(), db.workspaceID, "team_test", db.users[1].ID, "owner", true); err != nil {
		t.Fatal(err)
	}
	editor := &scaleDatabase{repo: db.repo, key: db.key, users: db.users[1:]}
	first, second := db.handler(t, true), editor.handler(t, true)
	const path = "/api/teams/team_test/states"
	order := workflowOrderIDs(requestJSON[[]domain.WorkflowState](t, first, "GET", path, nil, 200))
	stale := workflowOrderIDs(requestJSON[[]domain.WorkflowState](t, second, "GET", path, nil, 200))
	i, j := slices.Index(order, "state_progress"), slices.Index(order, "state_review")
	if i < 0 || j != i+1 || !slices.Equal(stale, order) {
		t.Fatalf("initial orders = %v and %v", order, stale)
	}
	order[i], order[j] = order[j], order[i]
	body := map[string]any{"stateIds": order}
	saved := requestJSON[[]domain.WorkflowState](t, first, "POST", path+"/reorder", body, 200)
	waiting := requestJSON[[]domain.WorkflowState](t, second, "POST", path+"/reorder", body, 200)
	if !slices.Equal(waiting, saved) {
		t.Fatalf("waiting for IDs got %v, want %v", waiting, saved)
	}
	refusal := requestJSON[map[string]any](t, second, "POST", path+"/reorder", map[string]any{"stateIds": stale}, 409)
	if refusal["code"] != "VERSION_CONFLICT" || refusal["error"] != "This item changed in another session" {
		t.Fatalf("stale order refusal = %v", refusal)
	}
	if got := requestJSON[[]domain.WorkflowState](t, first, "GET", path, nil, 200); !slices.Equal(got, saved) {
		t.Fatalf("order after refusal = %v, want %v", got, saved)
	}
}

func TestWorkflowStateCopyConcurrentCreate(t *testing.T) {
	for _, change := range []string{"reorder", "default"} {
		t.Run(change, func(t *testing.T) {
			db := newScaleDatabase(t)
			h := db.handler(t, true)
			// The settings write holds its own editor's membership rows.
			other := &scaleDatabase{repo: openScaleServerTestStore(t, db.config), key: db.key, users: db.users[1:]}
			peer := other.handler(t, true)
			const path = "/api/teams/team_test"
			method, target := "PATCH", path+"/settings"
			body := map[string]any{"defaultStateId": "state_todo"}
			if change == "reorder" {
				method, target = "POST", path+"/states/reorder"
				body = map[string]any{"stateIds": workflowOrderIDs(requestJSON[[]domain.WorkflowState](t, h, "GET", path+"/states", nil, 200))}
			}
			var created domain.Issue
			collected := false
			hook := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := store.WithSQLStatementObserver(r.Context(), func(query string) {
					// The statement following the team ID scan runs after its rows close.
					if collected && created.ID == "" {
						created = requestJSON[domain.Issue](t, peer, "POST", "/api/issue-records", map[string]string{"teamId": "team_test", "stateId": "state_progress", "title": "During copy"}, 201)
					}
					collected = strings.HasPrefix(query, "SELECT id FROM issue_records WHERE workspace_key=? AND team_id IN (")
				})
				h.ServeHTTP(w, r.WithContext(ctx))
			})
			requestJSON[any](t, hook, method, target, body, 200)
			if created.ID == "" || created.State.ID != "state_progress" {
				t.Fatalf("expected a shared status during copy, got %q", created.State.ID)
			}
			got, err := db.repo.IssueRecord(t.Context(), db.key, created.ID)
			if err != nil || got.State.ID != "team_test_state_progress" || got.State.TeamID != "team_test" {
				t.Fatalf("status after copy = %+v, err = %v", got.State, err)
			}
		})
	}
}

func TestWorkflowStateTypeConcurrentMove(t *testing.T) {
	db := newScaleDatabase(t)
	h := db.handler(t, true)
	const path = "/api/teams/team_test/states"
	state := requestJSON[domain.WorkflowState](t, h, "POST", path, map[string]string{"name": "Ready", "type": "unstarted"}, 201)
	other := &scaleDatabase{repo: openScaleServerTestStore(t, db.config), key: db.key, users: db.users[1:]}
	peer := other.handler(t, true)
	issue := requestJSON[domain.Issue](t, peer, "POST", "/api/issue-records", map[string]string{
		"teamId": "team_test", "title": "Status change", "stateId": "team_test_state_progress",
	}, 201)

	var discovered, moved bool
	hook := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT id FROM issue_records WHERE workspace_key=? AND state_id IN (") {
				discovered = true
			}
			// Move once after discovery, just before the editor takes the status locks.
			if discovered && !moved && strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && len(args) > 1 && args[1] == "states" {
				moved = true
				got := requestJSON[domain.Issue](t, peer, "PATCH", "/api/issue-records/"+issue.ID, map[string]string{"stateId": state.ID}, 200)
				if got.State.ID != state.ID || got.State.Type != "unstarted" {
					t.Fatalf("status during move = %+v", got.State)
				}
			}
		})
		h.ServeHTTP(w, r.WithContext(ctx))
	})
	requestJSON[domain.WorkflowState](t, hook, "PATCH", path+"/"+state.ID, map[string]string{"type": "started"}, 200)
	if !moved {
		t.Fatal("expected the peer move before the status lock")
	}
	var id, kind string
	if err := replayLimitDB(t, db).QueryRow("SELECT state_id,state_type FROM issue_records WHERE workspace_key=? AND id=?", db.key, issue.ID).Scan(&id, &kind); err != nil {
		t.Fatal(err)
	}
	if id != state.ID || kind != "started" {
		t.Fatalf("indexed status = %q %q, want %q started", id, kind, state.ID)
	}
}

func TestWorkflowStateCreateReceipt(t *testing.T) {
	db := sharedWorkflowDatabase(t)
	s := &server{store: db.repo, authDisabled: true}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/teams/{id}/states", s.createWorkflowState)
	h := s.withHTTPCreateReceipts(mux, mux)
	ctx := context.WithValue(workspaceFixtureContext(t.Context()), authUserContextKey{}, db.users[0])
	create := func(ctx context.Context) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, "POST", "/api/teams/team_test/states", strings.NewReader(`{"name":"Testing","type":"started"}`))
		r.Header.Set("X-Workspace-Key", db.key)
		r.Header.Set("Idempotency-Key", "new-status")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	fault := refuseQuery(ctx, ".checkTeamIssueSet")
	if w := create(fault); !fault.fired.Load() || w.Code < 500 {
		t.Fatalf("status check returned %d", w.Code)
	}
	w := create(ctx)
	if w.Code != 201 {
		t.Fatalf("same-key retry returned %d", w.Code)
	}
	if replay := create(ctx); replay.Code != 201 || replay.Body.String() != w.Body.String() {
		t.Fatalf("expected saved status, got %d", replay.Code)
	}
}

func TestWorkflowStateFirstReorder(t *testing.T) {
	db := sharedWorkflowDatabase(t)
	h := db.handler(t, true)
	const path = "/api/teams/team_test/states"
	child := requestJSON[domain.Team](t, h, "POST", "/api/workspaces/test-workspace/teams", map[string]string{"name": "Child", "key": "CHD", "parentTeamId": "team_test"}, 201)
	project := requestJSON[domain.Project](t, h, "POST", "/api/projects", map[string]any{"name": "Inherited workflow", "teamIds": []string{child.ID}}, 201)
	issue := requestJSON[domain.Issue](t, h, "POST", "/api/issue-records", map[string]string{"title": "Inherited", "teamId": child.ID, "stateId": "state_progress", "projectId": project.ID}, 201)
	ids := workflowOrderIDs(requestJSON[[]domain.WorkflowState](t, h, "GET", path, nil, 200))
	i, j := slices.Index(ids, "state_progress"), slices.Index(ids, "state_review")
	if i < 0 || j != i+1 {
		t.Fatalf("shared order = %v", ids)
	}
	for _, wrong := range []string{"other_team_state_review", "team_test_state_progress"} {
		bad := slices.Clone(ids)
		bad[j] = wrong
		requestJSON[any](t, h, "POST", path+"/reorder", map[string]any{"stateIds": bad}, 400)
	}
	requestJSON[any](t, h, "DELETE", path+"/state_review", nil, 400)
	ids[i], ids[j] = ids[j], ids[i]
	saved := requestJSON[[]domain.WorkflowState](t, h, "POST", path+"/reorder", map[string]any{"stateIds": ids}, 200)
	if len(saved) != len(ids) {
		t.Fatalf("saved order = %v", workflowOrderIDs(saved))
	}
	for pos, state := range saved {
		if state.ID != "team_test_"+ids[pos] || state.TeamID != "team_test" || state.Position != float64(pos) {
			t.Fatalf("status %d = %+v", pos, state)
		}
	}
	if got := findIssue(t, db.bootstrap(t).Issues, issue.ID).State.ID; got != "team_test_state_progress" {
		t.Fatalf("inherited issue status = %q", got)
	}
	order := workflowOrderIDs(saved)
	requestJSON[any](t, h, "POST", "/api/teams/"+child.ID+"/states/reorder", map[string]any{"stateIds": order}, 400)
	renamed := requestJSON[domain.WorkflowState](t, h, "PATCH", path+"/"+saved[j].ID, map[string]string{"name": "Reviewed"}, 200)
	if renamed.ID != saved[j].ID || renamed.Name != "Reviewed" {
		t.Fatalf("rename = %+v", renamed)
	}
	if got := findIssue(t, db.bootstrap(t).Issues, issue.ID).State.ID; got != renamed.ID {
		t.Fatalf("inherited issue after rename = %q", got)
	}
	order[i], order[j] = order[j], order[i]
	locked := map[string]bool{}
	sequence := false
	observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && len(args) > 1 {
				if db.config.Driver != "sqlite" && !strings.Contains(q, " FOR UPDATE") {
					return
				}
				if args[1] == "projects" && slices.Contains(args[2:], any(project.ID)) {
					locked[project.ID] = true
				}
				if args[1] != "states" {
					return
				}
				if !locked[project.ID] {
					t.Error("status before project")
				}
				for _, id := range order {
					if slices.Contains(args[2:], any(id)) {
						locked[id] = true
					}
				}
			}
			if strings.HasPrefix(q, "SELECT last_number FROM issue_number_sequences") && calledFrom(".checkTeamIssueSet") {
				sequence = true
				for _, id := range order {
					if !locked[id] {
						t.Errorf("status %q not held before numbering", id)
					}
				}
			}
		})
		h.ServeHTTP(w, r.WithContext(ctx))
	})
	again := requestJSON[[]domain.WorkflowState](t, observe, "POST", path+"/reorder", map[string]any{"stateIds": order}, 200)
	if !sequence {
		t.Fatal("expected the inherited issue set check")
	}
	if !slices.Equal(workflowOrderIDs(again), order) || again[i].Name != renamed.Name {
		t.Fatalf("second order = %+v", again)
	}
	settings := requestJSON[domain.TeamSettings](t, h, "PATCH", "/api/teams/team_test/settings", map[string]string{"defaultStateId": "state_todo"}, 200)
	if settings.DefaultStateID != "team_test_state_todo" {
		t.Fatalf("default = %q", settings.DefaultStateID)
	}
	duplicate := again[len(again)-1]
	marked := requestJSON[domain.Issue](t, h, "PATCH", "/api/issue-records/"+issue.ID, map[string]string{"stateId": duplicate.ID}, 200)
	if !duplicate.Reserved || marked.State.ID != duplicate.ID {
		t.Fatalf("duplicate status = %+v", marked.State)
	}
	requestJSON[any](t, h, "DELETE", path+"/"+duplicate.ID, nil, 400)
	requestJSON[any](t, h, "DELETE", path+"/"+renamed.ID, map[string]string{"replacementStateId": order[j]}, 204)
}

func TestWorkflowStateFirstDefault(t *testing.T) {
	db := newScaleDatabase(t)
	h := db.handler(t, true)
	child := requestJSON[domain.Team](t, h, "POST", "/api/workspaces/test-workspace/teams", map[string]string{"name": "Child", "key": "CHD", "parentTeamId": "team_test"}, 201)
	issue := requestJSON[domain.Issue](t, h, "POST", "/api/issue-records", map[string]string{"title": "Inherited", "teamId": child.ID, "stateId": "state_progress"}, 201)
	change := map[string]string{"defaultStateId": "state_todo"}
	requestJSON[any](t, h, "PATCH", "/api/teams/"+child.ID+"/settings", change, 400)
	settings := requestJSON[domain.TeamSettings](t, h, "PATCH", "/api/teams/team_test/settings", change, 200)
	if settings.DefaultStateID != "team_test_state_todo" || findIssue(t, db.bootstrap(t).Issues, issue.ID).State.ID != "team_test_state_progress" {
		t.Fatal("default and inherited issue must use the copied statuses")
	}
}

func TestWorkflowStateCopyLimit(t *testing.T) {
	cfg := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	cfg.MaxTransactionBytes = 1 << 20
	db := newScaleDatabaseForStore(t, openScaleServerTestStore(t, cfg), cfg, false)
	host := httptest.NewServer(db.handler(t, false))
	defer host.Close()
	owner, editor := db.login(t, host.URL, db.users[0]), db.login(t, host.URL, db.users[1])
	issues := host.URL + "/api/issue-records"
	small := authRequest[domain.Issue](t, editor, "POST", issues, map[string]string{"teamId": "team_test", "title": "Small edit"}, db.key, 201)
	for range 17 {
		authRequest[domain.Issue](t, owner, "POST", issues, map[string]string{"teamId": "team_test", "title": "Copy status", "description": strings.Repeat("x", 64<<10)}, db.key, 201)
	}
	team := host.URL + "/api/teams/team_test"
	states := authRequest[[]domain.WorkflowState](t, owner, "GET", team+"/states", nil, db.key, 200)
	before := hotMutationRows(t, db)
	for _, test := range []struct {
		method, path string
		body         map[string]any
	}{
		{"PATCH", "/states/state_todo", map[string]any{"name": "Ready"}},
		{"POST", "/states/reorder", map[string]any{"stateIds": workflowOrderIDs(states)}},
		{"POST", "/states", map[string]any{"name": "Review", "type": "started"}},
		{"PATCH", "/settings", map[string]any{"defaultStateId": "state_todo"}},
	} {
		refusal := authRequest[map[string]string](t, owner, test.method, team+test.path, test.body, db.key, http.StatusRequestEntityTooLarge)
		if refusal["code"] != "INVALID_INPUT" || refusal["error"] != "This change exceeds the configured transaction limit. Nothing was changed. An administrator can temporarily raise server.database.maxTransactionBytes for this change." {
			t.Fatalf("%s refusal = %v", test.path, refusal)
		}
		after := hotMutationRows(t, db)
		for _, group := range []string{"root", "metadata", "issues", "content", "events"} {
			if !reflect.DeepEqual(before[group], after[group]) {
				t.Fatalf("%s changed %s", test.path, group)
			}
		}
		if got := authRequest[[]domain.WorkflowState](t, owner, "GET", team+"/states", nil, db.key, 200); !slices.Equal(got, states) {
			t.Fatalf("%s changed visible states", test.path)
		}
	}
	edited := authRequest[domain.Issue](t, editor, "PATCH", issues+"/"+small.ID, map[string]string{"title": "After refusal"}, db.key, 200)
	if edited.Title != "After refusal" {
		t.Fatal("second editor's change was not saved")
	}
}

func TestWorkflowStateCascadeOrder(t *testing.T) {
	db := sharedWorkflowDatabase(t)
	h := db.handler(t, true)
	const path = "/api/teams/team_test"
	states := requestJSON[[]domain.WorkflowState](t, h, "GET", path+"/states", nil, 200)
	requestJSON[any](t, h, "POST", path+"/states/reorder", map[string]any{"stateIds": workflowOrderIDs(states)}, 200)
	parent := requestJSON[domain.Team](t, h, "POST", "/api/workspaces/test-workspace/teams", map[string]string{"name": "Parent", "key": "PAR"}, 201)
	var status, settings, sequence bool
	observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && strings.HasSuffix(q, " FOR UPDATE") && len(args) > 1 {
				switch args[1] {
				case "states":
					status = true
				case "teamSettings":
					settings = status && slices.Contains(args[2:], any("team_test")) && slices.Contains(args[2:], any(parent.ID))
				default:
					if strings.Contains(q, "field='teamSettings'") && !status {
						t.Error("settings locked before statuses")
					}
				}
			}
			if strings.HasPrefix(q, "SELECT last_number FROM issue_number_sequences") && calledFrom(".checkTeamIssueSet") {
				sequence = true
				if db.config.Driver != "sqlite" && !settings {
					t.Error("team and parent settings not held before numbering")
				}
			}
		})
		h.ServeHTTP(w, r.WithContext(ctx))
	})
	requestJSON[any](t, observe, "PATCH", path+"/settings", map[string]string{"parentTeamId": parent.ID}, 200)
	if !sequence {
		t.Fatal("missing cascade check")
	}
}
