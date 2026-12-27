package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The outcome ledger of chat replies (agent_action_outcomes.go) runs in application-agent threads and worker runs
// too: a text-only failure claim is sent back once, then replaced by Flow's statement; partial outcomes are counted
// from the real tool results, and a sentence claiming "all failed" against them is rewritten.

const outcomeInventedZH = "两个 issue 都迁移失败：你没有权限将 issue 移入私有团队 VLT。"

func lastUserMessage(request scriptedRequest) string {
	for index := len(request.Messages) - 1; index >= 0; index-- {
		if request.Messages[index].Role == "user" {
			text, _ := request.Messages[index].Content.(string)
			return text
		}
	}
	return ""
}

// A delegated thread run answers that every move failed for lack of permission without calling a tool: the model
// is told once that nothing ran, and its second such answer becomes Flow's statement.
func TestBuiltinThreadDoesNotPassOnFailuresNoToolReported(t *testing.T) {
	h := newDelegationHarness(t)
	run := h.delegate(t, "把 ENG-1 和 ENG-2 迁移到 VLT 团队", "", func(index int, _ domain.Issue) string {
		return chatTextSSE(outcomeInventedZH)
	})
	if len(run.requests) != 2 {
		t.Fatalf("the invented answer and one nudged retry: %d model calls", len(run.requests))
	}
	if nudge := lastUserMessage(run.requests[1]); nudge != agentUngroundedOutcomeNudge {
		t.Fatalf("the retry is told that nothing ran: %q", nudge)
	}
	if reply := run.response(); reply != agentNothingExecutedText(true) {
		t.Fatalf("the thread reply says nothing was executed: %q", reply)
	}
	if errors := run.errors(); len(errors) != 0 {
		t.Fatalf("the run ends without an error: %v", errors)
	}
}

// After the nudge the thread run makes the real call; the reply is the model's.
func TestBuiltinThreadNudgedOutcomeLeadsToTheRealCall(t *testing.T) {
	h := newDelegationHarness(t)
	target := requestJSON[domain.Issue](t, h.handler, http.MethodPost, "/api/issues", map[string]any{"title": "Old title", "teamId": h.teamID}, http.StatusCreated)
	run := h.delegate(t, "Rename "+target.Identifier+" to Renamed", "", func(index int, _ domain.Issue) string {
		switch index {
		case 0:
			return chatTextSSE("I couldn't update " + target.Identifier + ": you don't have permission.")
		case 1:
			return chatToolCallSSE("c_rename", "save_issue", map[string]any{"id": target.Identifier, "title": "Renamed"})
		}
		return chatTextSSE("Renamed " + target.Identifier + ".")
	})
	if len(run.requests) != 3 || lastUserMessage(run.requests[1]) != agentUngroundedOutcomeNudge {
		t.Fatalf("nudged once, then the call and the answer: %d model calls", len(run.requests))
	}
	if reply := run.response(); reply != "Renamed "+target.Identifier+"." {
		t.Fatalf("an all-success reply is the model's answer: %q", reply)
	}
	stored, err := h.s.store.IssueRecord(t.Context(), h.workspace, target.ID)
	if err != nil || stored.Title != "Renamed" {
		t.Fatalf("the rename landed: %q %v", stored.Title, err)
	}
}

// One update succeeds and one fails: the thread reply's counts are the tool results', and the model's "all failed"
// sentence is rewritten into them.
func TestBuiltinThreadReportsExactCountsForAPartialChange(t *testing.T) {
	h := newDelegationHarness(t)
	target := requestJSON[domain.Issue](t, h.handler, http.MethodPost, "/api/issues", map[string]any{"title": "Old title", "teamId": h.teamID}, http.StatusCreated)
	run := h.delegate(t, "Rename "+target.Identifier+" and NOPE-404 to Renamed", "", func(index int, _ domain.Issue) string {
		switch index {
		case 0:
			return chatToolCallSSE("c_one", "save_issue", map[string]any{"id": target.Identifier, "title": "Renamed"})
		case 1:
			return chatToolCallSSE("c_two", "save_issue", map[string]any{"id": "NOPE-404", "title": "Renamed"})
		}
		return chatTextSSE("All the updates failed because you do not have permission to edit these issues. Let me know if you need anything else.")
	})
	reply := run.response()
	for _, want := range []string{
		"Correction from Flow: of 2 change(s), 1 succeeded, 1 failed and 0 were not executed.",
		"**Result from Flow:** 2 change(s) requested: 2 executed (1 succeeded, 1 failed), 0 not executed.",
		"Failed: NOPE-404 (save_issue)",
		"Let me know if you need anything else.",
	} {
		if !strings.Contains(reply, want) {
			t.Fatalf("the reply reports %q: %q", want, reply)
		}
	}
	if strings.Contains(reply, "do not have permission") {
		t.Fatalf("the contrary sentence is rewritten: %q", reply)
	}
}

// workerOutcomeRun starts a worker run on a new issue delegated to the built-in agent.
func workerOutcomeRun(t *testing.T, h *delegationHarness, title string) (store.AgentRun, string, domain.AgentTask) {
	t.Helper()
	issue := requestJSON[domain.Issue](t, h.handler, http.MethodPost, "/api/issues", map[string]any{"title": title, "teamId": h.teamID, "delegateId": h.agentUser}, http.StatusCreated)
	task, err := h.s.store.AgentTask(t.Context(), h.workspace, issue.AgentSessionID)
	if err != nil {
		t.Fatal(err)
	}
	principal := agentRunPrincipal{Mode: agentRunModeApp, UserID: task.CreatorID, AppUserID: h.agentUser, TeamID: h.teamID}
	run, token := startWorkerTestRun(t, h.s, h.handler, store.AgentRunInput{WorkspaceKey: h.workspace, SessionID: task.ID, Kind: store.AgentRunKindDelegation}, principal)
	return run, token, task
}

func workerGuard(t *testing.T, h *delegationHarness, run store.AgentRun, request map[string]any) workerRunGuardResponse {
	t.Helper()
	return runtimeJSON[workerRunGuardResponse](t, h.handler, runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/runs/" + run.ID + "/guard", worker: "w1", body: request}, http.StatusOK)
}

func workerResponses(t *testing.T, h *delegationHarness, task domain.AgentTask) []string {
	t.Helper()
	activities, err := h.s.store.AgentActivities(t.Context(), h.workspace, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	bodies := []string{}
	for _, activity := range activities {
		if activity.Type == "response" {
			bodies = append(bodies, activity.Body)
		}
	}
	return bodies
}

// A worker run's last word that reports outcomes no write produced is answered with the nudge once, then with
// Flow's statement; the statement it posts is kept.
func TestWorkerRunDoesNotPassOnFailuresNoToolReported(t *testing.T) {
	h := newDelegationHarness(t)
	h.s.agent.WorkerSecret = testWorkerSecret
	run, _, task := workerOutcomeRun(t, h, "把 ENG-1 和 ENG-2 迁移到 VLT 团队")
	workerGuard(t, h, run, map[string]any{"op": "start"})
	first := workerGuard(t, h, run, map[string]any{"op": "finish", "phase": "reply", "text": outcomeInventedZH})
	if first.Nudge != agentUngroundedOutcomeNudge || first.Reply != "" || first.Error != "" {
		t.Fatalf("the first such answer is sent back: %+v", first)
	}
	if h.s.workerRunGuardFinished(t.Context(), run) {
		t.Fatal("a nudged run has not had its last word")
	}
	second := workerGuard(t, h, run, map[string]any{"op": "finish", "phase": "reply", "text": outcomeInventedZH})
	if second.Nudge != "" || second.Reply != agentNothingExecutedText(true) {
		t.Fatalf("the second such answer becomes Flow's statement: %+v", second)
	}
	runtimeJSON[map[string]any](t, h.handler, runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/runs/" + run.ID + "/activities", worker: "w1", body: map[string]any{"type": "response", "body": second.Reply}}, http.StatusOK)
	if bodies := workerResponses(t, h, task); len(bodies) != 1 || bodies[0] != agentNothingExecutedText(true) {
		t.Fatalf("the posted statement is kept: %q", bodies)
	}
}

// A worker run's writes go through /mcp: Flow counts them, rewrites an "all failed" claim, and the reply it gives is
// posted unchanged.
func TestWorkerRunReportsExactCountsForAPartialChange(t *testing.T) {
	h := newDelegationHarness(t)
	h.s.agent.WorkerSecret = testWorkerSecret
	target := requestJSON[domain.Issue](t, h.handler, http.MethodPost, "/api/issues", map[string]any{"title": "Old title", "teamId": h.teamID}, http.StatusCreated)
	run, token, task := workerOutcomeRun(t, h, "Rename "+target.Identifier+" and NOPE-404 to Renamed")
	workerGuard(t, h, run, map[string]any{"op": "start"})
	if result := callRunTool(t, h.handler, token, "save_issue", map[string]any{"id": target.Identifier, "title": "Renamed"}, nil); result["isError"] == true {
		t.Fatalf("the rename runs: %v", result)
	}
	if result := callRunTool(t, h.handler, token, "save_issue", map[string]any{"id": "NOPE-404", "title": "Renamed"}, nil); result["isError"] != true {
		t.Fatalf("the second rename fails: %v", result)
	}
	// A read is not a change.
	callRunTool(t, h.handler, token, "get_issue", map[string]any{"id": target.Identifier}, nil)
	answer := workerGuard(t, h, run, map[string]any{"op": "finish", "phase": "reply", "text": "Both updates failed: you do not have permission."})
	for _, want := range []string{
		"Correction from Flow: of 2 change(s), 1 succeeded, 1 failed and 0 were not executed.",
		"**Result from Flow:** 2 change(s) requested: 2 executed (1 succeeded, 1 failed), 0 not executed.",
		"Failed: NOPE-404 (save_issue)",
	} {
		if !strings.Contains(answer.Reply, want) {
			t.Fatalf("the reply reports %q: %q", want, answer.Reply)
		}
	}
	if answer.Nudge != "" || strings.Contains(answer.Reply, "do not have permission") {
		t.Fatalf("a run that wrote is not nudged, and the contrary sentence is rewritten: %+v", answer)
	}
	runtimeJSON[map[string]any](t, h.handler, runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/runs/" + run.ID + "/activities", worker: "w1", body: map[string]any{"type": "response", "body": answer.Reply}}, http.StatusOK)
	if bodies := workerResponses(t, h, task); len(bodies) != 1 || bodies[0] != answer.Reply {
		t.Fatalf("Flow's reply is posted as it is: %q", bodies)
	}
}

func workerRunReadFixture(t *testing.T) (*server, http.Handler, store.AgentRun, domain.AgentTask) {
	t.Helper()
	repo := selectedFixtureStore(t)
	s := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WriteTools = true, true, true
	s.agent.WorkerSecret = testWorkerSecret
	data := repo.Bootstrap()
	workspace := data.Workspace.URLKey
	s.ensureBuiltinApplication(t.Context(), workspace)
	handler := newTestHandler(t, s)
	issue := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Team assignment", "description": "把 ENG-1 和 ENG-2 迁移到 VLT 团队",
		"teamId": data.Teams[0].ID, "delegateId": s.builtinAgentUserID(t.Context(), workspace),
	}, http.StatusCreated)
	task, err := repo.AgentTask(t.Context(), workspace, issue.AgentSessionID)
	if err != nil {
		t.Fatal(err)
	}
	principal := agentRunPrincipal{Mode: agentRunModeApp, UserID: task.CreatorID, AppUserID: task.AppUserID, TeamID: task.TeamID}
	run, _ := startWorkerTestRun(t, s, handler, store.AgentRunInput{WorkspaceKey: workspace, SessionID: task.ID, Kind: store.AgentRunKindDelegation}, principal)
	return s, handler, run, task
}

func TestWorkerGuardStartReads(t *testing.T) {
	s, _, run, _ := workerRunReadFixture(t)
	start := func(ctx context.Context) (workerRunGuardResponse, error) {
		r, closeReads := beginRequestResourceReads(httptestRequest(t).WithContext(ctx))
		defer closeReads()
		return s.workerRunGuardOp(r, run, workerRunGuardRequest{Op: "start"})
	}
	for _, query := range []string{"FROM application_agent_tasks", "FROM application_installations WHERE user_id="} {
		if _, err := start(refuseWorkerRead(t, query, "")); err == nil {
			t.Errorf("expected start to report a failed read of %s", query)
		}
	}
	for _, method := range []string{".AgentTask", ".ApplicationByUser"} {
		fault := failSettingsRead(t.Context(), method, store.ErrDatabaseUnavailable)
		if method == ".ApplicationByUser" && s.store.BoundedMetadataEnabled() {
			fault.operation = ".BeginTx"
		}
		view, err := start(fault)
		if !fault.fired.Load() || err != nil || !view.Enabled {
			t.Errorf("%s: injected=%t enabled=%t err=%v", method, fault.fired.Load(), view.Enabled, err)
		}
	}
}

func TestWorkerRunResponseWaitsForAccessRead(t *testing.T) {
	s, handler, run, task := workerRunReadFixture(t)
	repo, workspace := s.store, task.WorkspaceKey
	const id = "1:1:response"
	call := runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/runs/" + run.ID + "/activities", worker: "w1", bearer: testWorkerSecret,
		body: map[string]any{"activityId": id, "type": "response", "body": outcomeInventedZH}}

	t.Run("busy payload", func(t *testing.T) {
		var restore func()
		busy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := store.WithSQLStatementObserver(r.Context(), func(query string) {
				if restore == nil && strings.Contains(query, "FROM application_agent_tasks") {
					restore = repo.SetMetadataWorkLimitForTesting(1)
				}
			})
			handler.ServeHTTP(w, r.WithContext(ctx))
		})
		payload := runtimeCall{method: http.MethodGet, path: "/internal/agent-runtime/runs/" + run.ID + "/payload", worker: "w1", bearer: testWorkerSecret}
		status, _, headers := runtimeDo(t, busy, payload)
		if restore == nil {
			t.Fatal("session read missing")
		}
		restore()
		if status != http.StatusServiceUnavailable || headers.Get("Retry-After") == "" {
			t.Errorf("payload status %d, want 503 with Retry-After", status)
		}
	})

	// Fail the installation reads at admission and during the outcome check,
	// then the membership query for the person who delegated the issue.
	for _, after := range []string{"FROM application_agent_tasks", "FROM agent_run_states", "SELECT role,status FROM workspace_memberships WHERE workspace_id=?"} {
		var restore func()
		failedRead := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
				if restore != nil || !strings.Contains(query, after) {
					return
				}
				if strings.Contains(after, "workspace_memberships") {
					if len(args) == 2 && args[1] == task.CreatorID {
						restore = cancel
						cancel()
					}
				} else {
					restore = repo.SetMetadataWorkLimitForTesting(1)
				}
			})
			handler.ServeHTTP(w, r.WithContext(ctx))
		})
		status, _, headers := runtimeDo(t, failedRead, call)
		if restore == nil {
			t.Fatalf("did not reach %s", after)
		}
		restore()
		if !strings.Contains(after, "workspace_memberships") && (status != http.StatusServiceUnavailable || headers.Get("Retry-After") == "") {
			t.Errorf("after %s: status %d, want 503 with Retry-After", after, status)
		}
		if status < 500 || status >= 600 {
			t.Errorf("after %s: status %d, want a server error", after, status)
		}
		if got, err := repo.AgentTask(t.Context(), workspace, task.ID); err != nil || got.Version != task.Version {
			t.Fatalf("after %s: version %d, want %d (%v)", after, got.Version, task.Version, err)
		}
		if _, found, err := repo.AgentRunKey(t.Context(), run.ID, "activity:"+id); err != nil || found {
			t.Fatalf("after %s: cached response %t (%v)", after, found, err)
		}
	}
	for range 2 {
		runtimeJSON[map[string]any](t, handler, call, http.StatusOK)
	}
	activities, err := repo.AgentActivities(t.Context(), workspace, task.ID, "")
	if err != nil || len(activities) != 1 || activities[0].Type != "response" || activities[0].Body != agentNothingExecutedText(true) {
		t.Fatalf("expected one reply checked against the issue description, got %+v (%v)", activities, err)
	}
}

// A run that posts its response without asking for its last word gets the same checks when it posts it.
func TestWorkerRunResponseActivityIsChecked(t *testing.T) {
	h := newDelegationHarness(t)
	h.s.agent.WorkerSecret = testWorkerSecret
	target := requestJSON[domain.Issue](t, h.handler, http.MethodPost, "/api/issues", map[string]any{"title": "Old title", "teamId": h.teamID}, http.StatusCreated)

	run, token, task := workerOutcomeRun(t, h, "Rename "+target.Identifier+" and NOPE-404 to Renamed")
	callRunTool(t, h.handler, token, "save_issue", map[string]any{"id": target.Identifier, "title": "Renamed"}, nil)
	callRunTool(t, h.handler, token, "save_issue", map[string]any{"id": "NOPE-404", "title": "Renamed"}, nil)
	outcomes := h.s.agentRunLedger(t.Context(), run).outcomes
	if len(outcomes) != 2 || outcomes[0].Status != agentWriteSucceeded || outcomes[1].Status != agentWriteFailed || outcomes[1].Target != "NOPE-404" {
		t.Fatalf("the run's ledger: %+v", outcomes)
	}
	runtimeJSON[map[string]any](t, h.handler, runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/runs/" + run.ID + "/activities", worker: "w1", body: map[string]any{"type": "response", "body": "Both updates failed."}}, http.StatusOK)
	bodies := workerResponses(t, h, task)
	if len(bodies) != 1 || !strings.HasPrefix(bodies[0], "Correction from Flow: of 2 change(s), 1 succeeded, 1 failed") || !strings.Contains(bodies[0], "**Result from Flow:** 2 change(s) requested") {
		t.Fatalf("the posted response is corrected: %q", bodies)
	}

	idle, _, idleTask := workerOutcomeRun(t, h, "Move ENG-1 to the VLT team")
	runtimeJSON[map[string]any](t, h.handler, runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/runs/" + idle.ID + "/activities", worker: "w1", body: map[string]any{"type": "response", "body": "I couldn't move ENG-1: you don't have permission."}}, http.StatusOK)
	if bodies := workerResponses(t, h, idleTask); len(bodies) != 1 || bodies[0] != agentNothingExecutedText(false) {
		t.Fatalf("a response reporting outcomes no write produced is Flow's statement: %q", bodies)
	}
}

func TestWorkerRunStoredJSON(t *testing.T) {
	s := &server{store: selectedFixtureStore(t)}
	ctx := t.Context()
	run := store.AgentRun{ID: "run-json", WorkspaceKey: "test-workspace"}
	bad := []byte("{")
	if err := s.store.ReplaceAgentRunState(ctx, run, workerRunGuardKey, bad); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.readWorkerRunGuardState(ctx, run.ID); err != nil || found {
		t.Errorf("invalid guard: found %t (%v)", found, err)
	}
	if err := s.store.ReplaceAgentRunKey(ctx, run, agentRunLedgerKey, bad); err != nil {
		t.Fatal(err)
	}
	if _, err := s.readAgentRunLedger(ctx, run); err != nil {
		t.Errorf("invalid legacy ledger: %v", err)
	}
	if err := s.store.RecordAgentRunToolCall(ctx, run, "first", 1, bad); err != nil {
		t.Fatal(err)
	}
	if err := s.store.RecordAgentRunToolCall(ctx, run, "second", 2, []byte(`{"target":"issue"}`)); err != nil {
		t.Fatal(err)
	}
	if ledger, err := s.readAgentRunLedger(ctx, run); err != nil || len(ledger.outcomes) != 1 || ledger.outcomes[0].Target != "issue" {
		t.Errorf("expected the readable outcome: %+v (%v)", ledger, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.readWorkerRunGuardState(canceled, run.ID); err == nil {
		t.Error("missing guard read error")
	}
	if _, err := s.readAgentRunLedger(canceled, run); err == nil {
		t.Error("missing ledger read error")
	}
}
