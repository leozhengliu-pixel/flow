package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func claimedWorkerChat(t *testing.T, h workerLoopHarness, key, owner string) store.AgentRun {
	t.Helper()
	ctx := t.Context()
	runID, sessionID := newWorkerChatRunID(), idgen.New("session-")
	mid, at := "agent_message_"+runID, time.Now().UTC()
	msg := domain.AgentMessage{ID: mid, Role: "assistant", Status: agentMessageStreaming, CreatedAt: at, UpdatedAt: &at,
		Parts: []domain.AgentMessagePart{{ID: mid + "_text", Type: "text", Text: "Hello", Status: "running"}}}
	if err := h.s.store.MutateWorkspaceScoped(ctx, key, "agent.message_updated", "", nil, store.MetadataRecordScope{Fields: []string{"agentSessions"}}, func(d *domain.Bootstrap) error {
		d.AgentSessions = append(d.AgentSessions, domain.AgentSession{ID: sessionID, UserID: owner, Messages: []domain.AgentMessage{msg}, CreatedAt: at, UpdatedAt: at})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"chat": workerChatRunInfo{MessageID: mid}})
	if err != nil {
		t.Fatal(err)
	}
	run, _ := startWorkerTestRun(t, h.s, h.handler, store.AgentRunInput{ID: runID, WorkspaceKey: key, SessionID: sessionID, Kind: store.AgentRunKindChat, Payload: payload}, agentRunPrincipal{Mode: agentRunModeUser, UserID: owner})
	return run
}

func TestWorkerChatPollRetriesRefusedRead(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		claim := claimedWorkerChat(t, h, key, owner)
		run, err := repo.AgentRun(t.Context(), claim.ID)
		if err != nil {
			t.Fatal(err)
		}
		info, ok := workerChatInfo(run)
		if !ok {
			t.Fatal("missing worker reply")
		}
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		s := &server{store: view}
		poll := func() bool {
			return s.workerChatStoredReplyStreaming(t.Context(), key, run.SessionID, owner, info.MessageID)
		}
		if !poll() {
			t.Fatal("claimed reply was not streaming")
		}
		if _, err := s.workerChatReplyFor(t.Context(), run, info); err != nil {
			t.Fatal(err)
		}
		restore := view.SetMetadataWorkLimitForTesting(1)
		read, _, refusal := view.BeginAgentSessionRead(t.Context(), key)
		read.Close()
		open := poll()
		reply, guardErr := s.workerChatReplyFor(t.Context(), run, info)
		restore()
		if !errors.Is(refusal, store.ErrMetadataWorkBudget) || reply != nil || !errors.Is(guardErr, store.ErrMetadataWorkBudget) {
			t.Fatalf("read=%v writer admitted=%t guard=%v", refusal, reply != nil, guardErr)
		}
		if !open || !poll() {
			t.Fatal("refused poll settled a streaming reply")
		}
		h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "response", "body": "Ready."}, 200)
		h.call(t, run, "/complete", map[string]string{"status": "done"}, 200)
		if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), repo, key); err != nil {
			t.Fatal(err)
		}
		if poll() {
			t.Fatal("poll stayed open after worker completion")
		}
	}
}

func TestWorkerChatRecoveryAfterFinish(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		for _, tc := range []struct{ status, failure, want string }{
			{store.AgentRunDone, "", agentOutcomeCompleted},
			{store.AgentRunFailed, "The request timed out.", agentOutcomeFailed},
		} {
			run := claimedWorkerChat(t, h, key, owner)
			runID, sessionID, mid := run.ID, run.SessionID, "agent_message_"+run.ID
			result := map[string]string{"status": tc.status, "error": tc.failure}
			t.Run(tc.status, func(t *testing.T) {
				// Allow the run commit and refuse the reply's metadata commit.
				var attempted atomic.Bool
				repo.SetWriteCommitForTesting(t, true, func() error {
					attempted.Store(true)
					return errors.New("reply save refused")
				}, nil, false)
				h.call(t, run, "/complete", result, 200)
				if !attempted.Load() {
					t.Fatal("reply save was not attempted")
				}
			})
			stored, err := repo.AgentRun(ctx, runID)
			if open := h.s.workerChatStoredReplyStreaming(ctx, key, sessionID, owner, mid); err != nil || stored.Status != tc.status || !open {
				t.Fatalf("run %s, reply open %t: %v", stored.Status, open, err)
			}
			h.call(t, run, "/complete", result, 409)
			now := time.UnixMilli(stored.FinishedAt).Add(2 * time.Minute)
			if n := h.s.sweepWorkerChatWorkspace(ctx, key, now); n != 1 {
				t.Fatalf("swept %d replies", n)
			}
			owned, closeReply := beginIndependentMetadataOutputReads(ctx)
			final, open, _ := h.s.workerChatStoredReply(owned, key, sessionID, owner, mid)
			if open || final.Outcome == nil || final.Outcome.Status != tc.want {
				t.Errorf("%s: reply open %t, outcome %+v", tc.status, open, final.Outcome)
			}
			loaded, err := repo.LoadAgentSessionBodies(ctx, key, domain.AgentSession{ID: sessionID, UserID: owner, Messages: []domain.AgentMessage{final}})
			if err != nil || len(loaded.Messages) != 1 {
				closeReply()
				t.Fatalf("read reply: %v", err)
			}
			reply := loaded.Messages[0]
			if reply.Content != "Hello" || (tc.failure != "" && (len(reply.Parts) == 0 || reply.Parts[len(reply.Parts)-1].Text != tc.failure)) {
				t.Errorf("%s: reply lost its text or error", tc.status)
			}
			closeReply()
			if n := h.s.sweepWorkerChatWorkspace(ctx, key, now); n != 0 {
				t.Errorf("settled %d replies again", n)
			}
		}
	}
}

func TestWorkerLoopRecoveryAfterFinish(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, run := claimedWorkerLoop(t, repo)
		// Stop after saving the agent result, before finishing the loop.
		if _, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Attempt: run.Attempts, Status: store.AgentRunCanceled}, time.Now()); err != nil {
			t.Fatal(err)
		}
		h.s.reconcileLoopRuns(ctx, true)
		record, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID)
		if err != nil || record.Status != "cancelled" {
			t.Errorf("loop status %s: %v", record.Status, err)
		}
	}
}

func TestWorkerChatRetriesPromptRead(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		prompt := agentRunPromptContext{Messages: []agentRunPromptMessage{{Role: "user", Content: "Hello"}}}
		if err := h.s.saveWorkerChatPrompt(t.Context(), run, prompt); err != nil {
			t.Fatal(err)
		}
		call := runtimeCall{method: http.MethodGet, path: "/internal/agent-runtime/runs/" + run.ID + "/payload", worker: run.LeaseOwner}
		stored, err := repo.AgentRun(t.Context(), run.ID)
		if err != nil {
			t.Fatal(err)
		}
		failed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			outage := &outageContext{Context: r.Context(), done: make(chan struct{})}
			ctx := store.WithSQLStatementArgsObserverForTesting(outage, func(query string, args []any) {
				if strings.Contains(query, "FROM agent_run_keys") && len(args) == 2 && args[1] == workerChatContextKey && outage.Err() == nil {
					close(outage.done)
				}
			})
			h.s.agentRunPayload(w, r.WithContext(ctx), agentRuntimeCaller{}, stored)
			if outage.Err() == nil {
				t.Fatal("prompt lookup was not reached")
			}
		})
		status, _, headers := runtimeDo(t, failed, call)
		if status != http.StatusServiceUnavailable || headers.Get("Retry-After") != "2" {
			t.Errorf("prompt read status %d, Retry-After %q", status, headers.Get("Retry-After"))
		}
		payload := runtimeJSON[workerChatPayload](t, h.handler, call, http.StatusOK)
		if len(payload.Context.Messages) != 1 || payload.Context.Messages[0].Content != "Hello" {
			t.Fatal("retry did not return the saved prompt")
		}
	}
}

func TestWorkerPayloadAfterTeamAccessEnds(t *testing.T) {
	ctx := t.Context()
	repo := selectedFixtureStore(t)
	s := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WriteTools = true, true, true
	s.agent.WorkerSecret = testWorkerSecret
	data := repo.Bootstrap()
	key, team := data.Workspace.URLKey, data.Teams[0].ID
	s.ensureBuiltinApplication(ctx, key)
	handler := newTestHandler(t, s)
	other := requestJSON[domain.Team](t, handler, "POST", "/api/workspaces/"+key+"/teams", map[string]string{"name": "Second team", "key": "SEC"}, 201)
	appID := s.builtinAgentUserID(ctx, key)
	issue := requestJSON[domain.Issue](t, handler, "POST", "/api/issues", map[string]string{"title": "Review this issue", "teamId": team, "delegateId": appID}, 201)
	principal := agentRunPrincipal{Mode: agentRunModeApp, UserID: data.Viewer.ID, AppUserID: appID, TeamID: team}
	run, _ := startWorkerTestRun(t, s, handler, store.AgentRunInput{WorkspaceKey: key, SessionID: issue.AgentSessionID, Kind: store.AgentRunKindDelegation}, principal)
	base := "/internal/agent-runtime/runs/" + run.ID
	payload := runtimeCall{method: "GET", path: base + "/payload", worker: run.LeaseOwner}
	if before := runtimeJSON[workerThreadPayload](t, handler, payload, 200); len(before.Context.Messages) == 0 {
		t.Fatal("missing initial prompt")
	}
	owned, closeRead := beginIndependentMetadataOutputReads(ctx)
	defer closeRead()
	app, err := repo.ApplicationByUser(owned, appID)
	if err != nil {
		t.Fatal(err)
	}
	app.AllTeams, app.AllPublicTeams, app.TeamIDs = false, false, []string{other.ID}
	if _, err := repo.InstallApplication(ctx, key, app, ""); err != nil {
		t.Fatal(err)
	}
	refused := runtimeJSON[map[string]any](t, handler, payload, 403)
	if refused["context"] != nil || refused["session"] != nil {
		t.Fatal("expected only a refusal")
	}
	finished := runtimeJSON[store.AgentRun](t, handler, runtimeCall{method: "POST", path: base + "/complete", worker: run.LeaseOwner, body: map[string]string{"status": "failed", "error": "The agent no longer has access to this session."}}, 200)
	if finished.Status != store.AgentRunFailed || finished.Error != "The agent no longer has access to this session." || finished.LeaseOwner != "" {
		t.Fatalf("status %s, error %q", finished.Status, finished.Error)
	}
}

func saveWorkerChatDecision(t *testing.T, h workerLoopHarness, run store.AgentRun, owner, decision string) (store.AgentRun, workerChatRunInfo) {
	t.Helper()
	return saveWorkerChatDecisionAt(t, h, run, owner, decision, 1)
}

func saveWorkerChatDecisionAt(t *testing.T, h workerLoopHarness, run store.AgentRun, owner, decision string, seq int) (store.AgentRun, workerChatRunInfo) {
	t.Helper()
	ctx, repo := t.Context(), h.s.store
	h.call(t, run, "/activities", map[string]any{"seq": seq, "type": "elicitation", "elicitation": map[string]any{
		"kind": "approval", "calls": []map[string]string{{"callId": "c1", "name": "external_deploy", "arguments": "{}"}},
	}}, 200)
	// Pause completion between the run commit and the reply update.
	waiting, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Status: store.AgentRunAwaiting, Attempt: run.Attempts}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	info, ok := workerChatInfo(waiting)
	read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, owner, run.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	part := toolPart(lastAgentMessage(read.Session).Parts, "c1")
	if !ok || part == nil || part.ToolCall.ApprovalID == "" {
		read.Close()
		t.Fatal("missing held call")
	}
	approval := strings.Clone(part.ToolCall.ApprovalID)
	read.Close()
	reply, err := h.s.workerChatReplyFor(ctx, waiting, info)
	if err != nil || !reply.decide(ctx, approval, decision) {
		t.Fatalf("decide: %v", err)
	}
	return waiting, info
}

func TestWorkerChatDeniedCallEndsEmptyWait(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		run := claimedWorkerChat(t, h, key, owner)
		waiting, info := saveWorkerChatDecision(t, h, run, owner, "rejected")
		h.s.resumeWorkerChat(ctx, waiting, info)
		claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}})
		if err != nil || len(claims) != 1 {
			t.Fatalf("resume: %d runs, %v", len(claims), err)
		}
		resumed := claims[0]
		h.call(t, resumed, "/activities", map[string]any{"seq": 1, "type": "action.result", "callId": "c1", "content": map[string]string{"action": "external_deploy", "result": "declined"}}, 200)
		// This run did not ask for another decision.
		h.call(t, resumed, "/complete", map[string]string{"status": "awaiting"}, 200)
		runs, err := repo.SessionAgentRuns(ctx, key, run.SessionID, 10)
		if err != nil || len(runs) != 2 {
			t.Errorf("got %d runs, want original and one resume: %v", len(runs), err)
		}
		read, err := repo.ReadAgentConversation(ctx, key, owner, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		msg := lastAgentMessage(read.Session)
		if msg.Status == agentMessageStreaming || msg.Outcome == nil || msg.Outcome.Status != agentOutcomeFailed || msg.Parts[len(msg.Parts)-1].Text != "The reply stopped waiting for an answer it never asked for." {
			t.Fatalf("status %q, outcome %+v", msg.Status, msg.Outcome)
		}
	}
}

func TestWorkerChatApprovalDuringCompletion(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		for _, stage := range []string{"approved", "result posted"} {
			t.Run(stage, func(t *testing.T) {
				run := claimedWorkerChat(t, h, key, owner)
				waiting, info := saveWorkerChatDecision(t, h, run, owner, "approved")
				h.s.resumeWorkerChat(ctx, waiting, info)
				claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}})
				if err != nil || len(claims) != 1 || claims[0].ID == run.ID {
					t.Fatalf("resume: %d runs, %v", len(claims), err)
				}
				resumed := claims[0]
				result := map[string]any{"seq": 1, "type": "action.result", "callId": "c1", "content": map[string]string{"action": "external_deploy", "result": "done"}}
				if stage == "result posted" {
					h.call(t, resumed, "/activities", result, 200)
				}
				h.s.settleWorkerChatRun(ctx, waiting, info, waiting.Status, "")
				if !h.s.workerChatStoredReplyStreaming(ctx, key, run.SessionID, owner, info.MessageID) {
					t.Fatal("expected the resumed reply to remain open")
				}
				if stage == "approved" {
					h.call(t, resumed, "/activities", result, 200)
				}
				h.call(t, resumed, "/activities", map[string]any{"seq": 2, "type": "response", "body": "Ready."}, 200)
				h.call(t, resumed, "/complete", map[string]string{"status": "done"}, 200)
				checkWorkerChatAnswer(t, repo, run, owner, "Ready.")
			})
		}
	}
}

func checkWorkerChatAnswer(t *testing.T, repo *store.SQLiteStore, run store.AgentRun, owner, want string) {
	t.Helper()
	read, err := repo.ReadAgentConversation(t.Context(), run.WorkspaceKey, owner, run.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	reply := lastAgentMessage(read.Session)
	if reply.ID != "agent_message_"+run.ID || reply.Content != want || reply.Outcome == nil || reply.Outcome.Status != agentOutcomeCompleted {
		t.Fatalf("reply %q, outcome %+v", reply.Content, reply.Outcome)
	}
}

func TestWorkerChatRetryKeepsClaimedAccounting(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		expiry := time.UnixMilli(run.LeaseUntil + 1)
		queued, _, err := repo.ReleaseExpiredAgentRuns(ctx, expiry, 2)
		if err != nil || len(queued) != 1 || queued[0].Status != store.AgentRunQueued || queued[0].Attempts != 1 {
			t.Fatalf("release: %d runs, %v", len(queued), err)
		}
		claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}, Now: expiry})
		if err != nil || len(claims) != 1 || claims[0].ID != run.ID || claims[0].Attempts != 2 {
			t.Fatalf("retry: %d claims, %v", len(claims), err)
		}
		retry := claims[0]
		if err := h.s.markAgentRunWrite(ctx, retry); err != nil {
			t.Fatal(err)
		}
		h.s.recordAgentRunWrite(ctx, retry, agentWriteOutcome{Tool: "create_issue", Status: agentWriteSucceeded})
		for _, key := range []string{workerChatBudgetKey, workerRunGuardKey} {
			if err := repo.ReplaceAgentRunState(ctx, retry, key, []byte(`{"calls":2}`)); err != nil {
				t.Fatal(err)
			}
		}
		check := func() {
			t.Helper()
			ledger, err := h.s.readAgentRunLedger(ctx, retry)
			if err != nil || len(ledger.outcomes) != 1 || ledger.outcomes[0].Tool != "create_issue" {
				t.Errorf("retry ledger = %+v, %v", ledger, err)
			}
			for _, key := range []string{workerChatBudgetKey, workerRunGuardKey} {
				raw, _, _, err := repo.AgentRunState(ctx, retry.ID, key)
				if err != nil || string(raw) != `{"calls":2}` {
					t.Errorf("retry %s = %s, %v", key, raw, err)
				}
			}
		}
		check()
		if !h.s.recoverWorkerChatRun(ctx, queued[0], true) {
			t.Fatal("expected chat recovery")
		}
		check()
	}
}

func TestWorkerChatRetryKeepsClaimedCursor(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		for _, stage := range []string{"before reread", "after reread"} {
			t.Run(stage, func(t *testing.T) {
				run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
				args := map[string]any{}
				if reason, ok := h.s.workerChatToolBefore(ctx, run, "list_teams", args); !ok {
					t.Fatal(reason)
				}
				h.s.workerChatToolAfter(ctx, run, "list_teams", args, "temporarily unavailable", true)
				if _, state := h.s.workerChatBudgetState(ctx, run); state.Calls != 1 || len(state.Failed) != 1 {
					t.Fatalf("first attempt budget = %+v", state)
				}
				expiry := time.UnixMilli(run.LeaseUntil + 1)
				base := "/internal/agent-runtime/runs/" + run.ID
				post := func(path string, body any) {
					t.Helper()
					runtimeJSON[map[string]any](t, h.handler, runtimeCall{method: "POST", path: base + path, worker: "w2", body: body}, 200)
				}
				claimed := false
				reclaim := func() {
					t.Helper()
					claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: "w2", Free: map[int]int{run.Priority: 1}, Now: expiry})
					if err != nil || len(claims) != 1 || claims[0].ID != run.ID || claims[0].Attempts != 2 {
						t.Fatalf("retry: %d claims, %v", len(claims), err)
					}
					claimed = true
					if reason, ok := h.s.workerChatToolBefore(ctx, claims[0], "list_teams", args); !ok {
						t.Fatalf("retry refused the read: %s", reason)
					}
					post("/activities", map[string]any{"seq": 1, "type": "action", "callId": "lookup", "content": map[string]string{"action": "list_teams"}})
				}
				observed := store.WithSQLStatementObserver(ctx, func(q string) {
					if stage == "before reread" && !claimed && strings.HasSuffix(q, " FROM agent_runs WHERE id=?") {
						reclaim()
					}
				})
				requeued, _, err := repo.ReleaseExpiredAgentRuns(observed, expiry, 2)
				if err != nil || len(requeued) != 1 {
					t.Fatalf("release: %d runs, %v", len(requeued), err)
				}
				if stage == "after reread" {
					reclaim()
				}
				if !claimed || !h.s.recoverWorkerChatRun(ctx, requeued[0], true) {
					t.Fatal("expected recovery across a new claim")
				}
				if _, state := h.s.workerChatBudgetState(ctx, requeued[0]); state.Calls != 1 || len(state.Failed) != 0 || state.TurnFailed != 0 {
					t.Errorf("retry budget = %+v", state)
				}
				read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
				if err != nil {
					t.Fatal(err)
				}
				cursor := lastAgentMessage(read.Session).WorkerCursor
				if cursor == nil || cursor.Run != run.ID || cursor.Attempt != 2 || cursor.Seq != 1 {
					t.Errorf("retry cursor %+v", cursor)
				}
				read.Close()
				post("/activities", map[string]any{"seq": 2, "type": "response", "body": "Here are the teams."})
				post("/complete", map[string]string{"status": "done"})
				checkWorkerChatAnswer(t, repo, run, data.Viewer.ID, "Here are the teams.")
			})
		}
	}
}

func TestWorkerChatSweepPendingApprovals(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key := data.Workspace.URLKey
		const waits = 3
		for range waits {
			run := claimedWorkerChat(t, h, key, data.Viewer.ID)
			h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "elicitation", "elicitation": map[string]any{
				"kind": "approval", "calls": []map[string]string{{"callId": "c1", "name": "external_deploy", "arguments": "{}"}},
			}}, 200)
			if _, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Status: store.AgentRunAwaiting, Attempt: run.Attempts}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		for _, source := range []*store.SQLiteStore{repo, view} {
			reads := 0
			observed := store.WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, " FROM agent_runs WHERE ") {
					reads++
				}
			})
			s := &server{store: source}
			if n := s.sweepWorkerChatWorkspace(observed, key, time.Now()); n != 0 || reads != waits {
				t.Fatalf("bounded=%t swept=%d run reads=%d, want one lookup per pending reply", source.BoundedMetadataEnabled(), n, reads)
			}
		}
	}
}

func TestWorkerChatSweepResumesSavedDecisionOnce(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		run := claimedWorkerChat(t, h, key, owner)
		waiting, info := saveWorkerChatDecision(t, h, run, owner, "approved")
		// Stop after persisting the last decision, before queueing its resume.
		now := time.Now()
		if n := h.s.sweepWorkerChatWorkspace(ctx, key, now); n != 1 {
			t.Fatalf("first sweep recovered %d replies", n)
		}
		if n := h.s.sweepWorkerChatWorkspace(ctx, key, now); n != 0 {
			t.Fatalf("second sweep recovered %d replies", n)
		}
		// The original request may also finish after the sweep.
		h.s.resumeWorkerChat(ctx, waiting, info)
		runs, err := repo.SessionAgentRuns(ctx, key, run.SessionID, 10)
		if err != nil || len(runs) != 2 || runs[0].Status != store.AgentRunQueued || runs[0].IdempotencyKey != "chat-resume:"+waiting.ID {
			t.Fatalf("expected one queued resume, got %d runs: %v", len(runs), err)
		}
		next, ok := workerChatInfo(runs[0])
		if !ok || next.MessageID != info.MessageID || next.Resume == nil || len(next.Resume.Decisions) != 1 || next.Resume.Decisions["c1"] != "approved" {
			t.Fatal("resume did not carry the saved decision")
		}
	}
}

func TestWorkerChatRetriesChangeRead(t *testing.T) {
	ctx := t.Context()
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	h, data := workerRunFixture(t, repo)
	claim := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
	run, err := repo.AgentRun(ctx, claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	change := domain.AgentChange{Action: "deleted", EntityType: "issue", EntityID: "one", Undoable: true}
	seq, err := repo.AppendAgentRunChange(ctx, run, "delete_issue", nil, change)
	if err != nil {
		t.Fatal(err)
	}
	result := func(n int, callID, runID string, receipt int64) map[string]any {
		return map[string]any{"seq": n, "type": "action.result", "callId": callID, "change": newAgentRunChangeRef(runID, receipt, change),
			"content": map[string]string{"action": "delete_issue", "result": "done"}}
	}
	checkFailure := func(body map[string]any, query string) {
		t.Helper()
		call := runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/runs/" + run.ID + "/activities", body: body}
		failed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			outage := &outageContext{Context: r.Context(), done: make(chan struct{})}
			read := store.WithSQLStatementObserver(outage, func(q string) {
				if strings.Contains(q, query) && outage.Err() == nil {
					close(outage.done)
				}
				if strings.HasPrefix(q, "INSERT INTO agent_run_activities") {
					t.Error("attempted to save the activity after a failed lookup")
				}
			})
			h.s.postAgentRunActivity(w, r.WithContext(read), agentRuntimeCaller{}, run)
			if outage.Err() == nil {
				t.Fatalf("lookup not reached: %s", query)
			}
		})
		status, _, headers := runtimeDo(t, failed, call)
		if status != http.StatusServiceUnavailable || headers.Get("Retry-After") != "2" {
			t.Errorf("change read status %d, Retry-After %q", status, headers.Get("Retry-After"))
		}
	}
	body := result(1, "single", run.ID, seq)
	checkFailure(result(1, "single", "previous", seq), " FROM agent_runs ")
	checkFailure(body, " FROM agent_run_changes ")
	if rows, err := repo.AgentRunActivities(ctx, run.ID, run.Attempts, 0); err != nil || len(rows) != 0 {
		t.Fatalf("before retry: %d activities, %v", len(rows), err)
	}
	h.call(t, run, "/activities", body, http.StatusOK)
	h.call(t, run, "/activities", result(2, "missing", run.ID, seq+1), http.StatusOK)
	rows, err := repo.AgentRunActivities(ctx, run.ID, run.Attempts, 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("after retry: %d activities, %v", len(rows), err)
	}
	for _, row := range rows {
		var stored workerChatStoredActivity
		if err := json.Unmarshal(row.Data, &stored); err != nil {
			t.Fatal(err)
		}
		if row.Seq == 1 && (stored.ChangeData == nil || !stored.ChangeData.Undoable || stored.ChangeData.EntityID != change.EntityID) {
			t.Error("retry did not save the change for Undo")
		}
		if row.Seq == 2 && stored.ChangeData != nil {
			t.Error("expected no change for a missing receipt")
		}
	}
}

func TestWorkerChatUndoCardsAcrossChangeLimit(t *testing.T) {
	ctx := t.Context()
	database := &scaleDatabase{config: platformDatabaseFixtureScaleDatabaseConfig(t)}
	repo := openScaleServerTestStore(t, database.config)
	h, data := workerRunFixture(t, repo)
	run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
	// Put the next batch across the change list boundary.
	db := database.sqlDB(t)
	defer db.Close()
	insert := "INSERT INTO agent_run_changes(run_id,seq,workspace_key,tool,arguments,change_data,created_at,updated_at) VALUES " +
		strings.TrimSuffix(strings.Repeat("(?,?,?,'delete_issue',?,?,0,0),", 111), ",")
	for start := 1; start < 1000; start += 111 {
		var args []any
		for seq := start; seq < start+111; seq++ {
			args = append(args, run.ID, seq, run.WorkspaceKey, []byte(`{}`), []byte(`{}`))
		}
		if _, err := db.ExecContext(ctx, pinnedRequestRebind(database.config.Driver, insert), args...); err != nil {
			t.Fatal(err)
		}
	}
	var refs []agentRunChangeRef
	ids := []string{"first", "second", "single"}
	for _, id := range ids {
		change := domain.AgentChange{Action: "deleted", EntityType: "issue", EntityID: id, Undoable: true}
		seq, err := repo.AppendAgentRunChange(ctx, run, "delete_issue", nil, change)
		if err != nil || seq != int64(1000+len(refs)) {
			t.Fatalf("append %s at %d: %v", id, seq, err)
		}
		refs = append(refs, newAgentRunChangeRef(run.ID, seq, change))
	}
	if page, err := repo.AgentRunChanges(ctx, run.ID); err != nil || len(page) != 1000 {
		t.Fatalf("change list length = %d, err=%v", len(page), err)
	}
	content := map[string]string{"action": "delete_issue", "result": "done"}
	h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "action.result", "callId": "batch", "content": content,
		"changes": []agentRunChangeRef{refs[1], refs[0], refs[1]}}, 200)
	h.call(t, run, "/activities", map[string]any{"seq": 2, "type": "action.result", "callId": "single", "content": content, "change": refs[2]}, 200)
	h.call(t, run, "/activities", map[string]any{"seq": 3, "type": "response", "body": "Done."}, 200)
	h.call(t, run, "/complete", map[string]string{"status": "done"}, 200)
	read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	parts := agentChangeParts(lastAgentMessage(read.Session))
	if len(parts) != len(ids) {
		t.Fatalf("got %d Undo cards, want %d", len(parts), len(ids))
	}
	for i, part := range parts {
		if change := part.ToolCall.Change; !change.Undoable || change.EntityID != ids[i] {
			t.Errorf("card %d = %+v, want %s", i, change, ids[i])
		}
	}
}

func TestWorkerChatRetryKeepsBatchBeforeApproval(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		owner := data.Viewer.ID
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, owner)
		state := func(run store.AgentRun, method string, body any, want int) map[string]string {
			t.Helper()
			return runtimeJSON[map[string]string](t, h.handler, runtimeCall{
				method: method, path: "/internal/agent-runtime/runs/" + run.ID + "/state", worker: run.LeaseOwner, body: body,
			}, want)
		}
		state(run, http.MethodPut, map[string]string{"state": "original"}, http.StatusNoContent)
		var refs []agentRunChangeRef
		for _, id := range []string{"first", "second"} {
			change := domain.AgentChange{Action: "deleted", EntityType: "issue", EntityID: id, Undoable: true}
			seq, err := repo.AppendAgentRunChange(ctx, run, "delete_issue", mustJSON(t, map[string]string{"id": id}), change)
			if err != nil {
				t.Fatal(err)
			}
			refs = append(refs, newAgentRunChangeRef(run.ID, seq, change))
		}
		h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "action.result", "callId": "batch", "changes": refs,
			"content": map[string]string{"action": "delete_issue", "result": `{"deleted":2}`}}, 200)
		h.s.recordAgentRunWrite(ctx, run, agentWriteOutcome{Tool: "delete_issue", Status: agentWriteSucceeded})
		if err := repo.ReplaceAgentRunState(ctx, run, workerChatBudgetKey, []byte(`{"calls":2,"turns":1}`)); err != nil {
			t.Fatal(err)
		}
		waiting, info := saveWorkerChatDecisionAt(t, h, run, owner, "approved", 2)
		if !h.s.resumeWorkerChat(ctx, waiting, info) {
			t.Fatal("expected a queued resume")
		}
		claim := func(now time.Time) store.AgentRun {
			t.Helper()
			// SKIP LOCKED can leave a due run for the next poll. Keep the claim time fixed.
			var claims []store.AgentRun
			waitForCondition(t, func() bool {
				var err error
				claims, err = repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}, Now: now})
				if err != nil || len(claims) > 1 {
					t.Fatalf("claim: %d runs, %v", len(claims), err)
				}
				return len(claims) == 1
			})
			return claims[0]
		}
		cards := func() []string {
			t.Helper()
			read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, owner, run.SessionID, true)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			reply := lastAgentMessage(read.Session)
			parts := agentChangeParts(reply)
			if len(parts) != len(refs) || toolPart(reply.Parts, "c1") == nil || toolPart(reply.Parts, "lookup") != nil {
				t.Fatalf("expected just the earlier batch and approval, got %+v", reply.Parts)
			}
			var ids []string
			for i, part := range parts {
				if !part.ToolCall.Change.Undoable || part.ToolCall.Change.EntityID != refs[i].EntityID {
					t.Fatalf("card %d = %+v", i, part.ToolCall.Change)
				}
				ids = append(ids, strings.Clone(part.ID))
			}
			return ids
		}
		before := cards()
		resume := claim(time.Now())
		checkAccounting := func(run store.AgentRun) {
			t.Helper()
			ledger, err := h.s.readAgentRunLedger(ctx, run)
			_, budget := h.s.workerChatBudgetState(ctx, run)
			if err != nil || len(ledger.outcomes) != 1 || ledger.outcomes[0].Tool != "delete_issue" || budget.Calls != 2 || budget.Turns != 1 {
				t.Errorf("inherited ledger = %+v, budget = %+v, %v", ledger, budget, err)
			}
		}
		checkAccounting(resume)
		if err := repo.ReplaceAgentRunState(ctx, resume, workerChatBudgetKey, []byte(`{"calls":3,"turns":2}`)); err != nil {
			t.Fatal(err)
		}
		h.call(t, resume, "/activities", map[string]any{"seq": 1, "type": "action", "callId": "lookup", "content": map[string]string{"action": "list_teams"}}, 200)
		// The worker asks to clear the state before the server accepts completion.
		state(resume, http.MethodDelete, nil, http.StatusNoContent)
		expiry := time.UnixMilli(resume.LeaseUntil + 1)
		if n, _ := h.s.reconcileAgentRuns(ctx, expiry); n != 1 {
			t.Fatalf("requeued %d runs", n)
		}
		if after := cards(); !slices.Equal(after, before) {
			t.Fatalf("requeued cards %v, want %v", after, before)
		}
		retry := claim(expiry)
		checkAccounting(retry)
		if retry.ID != resume.ID || retry.Attempts != 2 || state(retry, http.MethodGet, nil, http.StatusOK)["state"] != "original" {
			t.Fatal("retry did not recover the suspended approval")
		}
		h.call(t, retry, "/activities", map[string]any{"seq": 1, "type": "action.result", "callId": "c1", "content": map[string]string{"action": "external_deploy", "result": "done"}}, 200)
		h.call(t, retry, "/activities", map[string]any{"seq": 2, "type": "response", "body": "Ready."}, 200)
		h.call(t, retry, "/complete", map[string]string{"status": "done"}, 200)
		checkWorkerChatAnswer(t, repo, run, owner, "Ready.")
		if _, err := repo.AgentSessionStateFor(ctx, run.WorkspaceKey, run.SessionID); !errors.Is(err, store.ErrAgentRunNotFound) {
			t.Fatalf("completed resume kept its state: %v", err)
		}
		if after := cards(); !slices.Equal(after, before) {
			t.Fatalf("finished cards %v, want %v", after, before)
		}
	}
}

func TestWorkerChatResumeCopiesHistoryOnce(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		waiting, next := saveWorkerChatDecision(t, h, run, data.Viewer.ID, "approved")
		next.Resume = &workerChatResume{Decisions: map[string]string{"c1": "approved"}}
		if err := repo.RecordAgentRunToolCall(ctx, waiting, "call", 1, []byte(`{"tool":"save_issue"}`)); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReplaceAgentRunKey(ctx, waiting, agentRunLedgerKey, []byte(`[{"tool":"save_document"}]`)); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReplaceAgentRunState(ctx, waiting, workerChatBudgetKey, []byte(`{"calls":2}`)); err != nil {
			t.Fatal(err)
		}
		child := store.AgentRun{ID: newWorkerChatRunID(), WorkspaceKey: waiting.WorkspaceKey, SessionID: waiting.SessionID, Principal: waiting.Principal}
		t.Run("rollback", func(t *testing.T) {
			var copying atomic.Bool
			observed := store.WithSQLStatementObserver(ctx, func(query string) {
				if strings.HasPrefix(query, "INSERT INTO agent_run_tool_calls") {
					copying.Store(true)
				}
			})
			refused := errors.New("resume commit refused")
			repo.SetWriteCommitForTesting(t, false, func() error {
				if copying.Swap(false) {
					return refused
				}
				return nil
			}, nil, false)
			if _, err := h.s.enqueueWorkerChatRun(observed, child, next, waiting.ID); !errors.Is(err, refused) {
				t.Fatalf("resume commit = %v", err)
			}
			if _, err := repo.AgentRun(ctx, child.ID); !errors.Is(err, store.ErrAgentRunNotFound) {
				t.Fatalf("run after rollback = %v", err)
			}
		})
		winner, err := h.s.enqueueWorkerChatRun(ctx, child, next, waiting.ID)
		if err != nil || winner.ID != child.ID {
			t.Fatalf("first resume = %q, %v", winner.ID, err)
		}
		child.ID = newWorkerChatRunID()
		if replay, err := h.s.enqueueWorkerChatRun(ctx, child, next, waiting.ID); err != nil || replay.ID != winner.ID {
			t.Fatalf("repeat resume = %q, %v", replay.ID, err)
		}
		for id, want := range map[string]int{winner.ID: 2, child.ID: 0} {
			ledger, err := h.s.readAgentRunLedger(ctx, store.AgentRun{ID: id})
			if err != nil || len(ledger.outcomes) != want {
				t.Errorf("run %s: got %d outcomes, want %d, err=%v", id, len(ledger.outcomes), want, err)
			}
			raw, _, found, err := h.s.agentRunStateOf(ctx, id, workerChatBudgetKey)
			if err != nil || found != (want > 0) || found && string(raw) != `{"calls":2}` {
				t.Errorf("run %s: budget = %q, found=%t, err=%v", id, raw, found, err)
			}
		}
	}
}

func TestWorkerChatResumeRequiresAwaitingParent(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		waiting, next := saveWorkerChatDecision(t, h, run, data.Viewer.ID, "approved")
		next.Resume = &workerChatResume{Decisions: map[string]string{"c1": "approved"}}
		if canceled, err := repo.CancelAgentRun(ctx, waiting.ID); err != nil || canceled.Status != store.AgentRunCanceled {
			t.Fatalf("cancel parent: %s, %v", canceled.Status, err)
		}
		child := store.AgentRun{WorkspaceKey: waiting.WorkspaceKey, SessionID: waiting.SessionID, Principal: waiting.Principal}
		if _, err := h.s.enqueueWorkerChatRun(ctx, child, next, waiting.ID); err == nil {
			t.Error("expected queueing to require an awaiting parent")
		}
		if runs, err := repo.SessionAgentRuns(ctx, run.WorkspaceKey, run.SessionID, 10); err != nil || len(runs) != 1 {
			t.Fatalf("expected only the parent, got %d runs: %v", len(runs), err)
		}
	}
}

func TestWorkerChatRetryKeepsApprovalState(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		state := func(run store.AgentRun, method string, body any, want int) map[string]string {
			t.Helper()
			return runtimeJSON[map[string]string](t, h.handler, runtimeCall{
				method: method, path: "/internal/agent-runtime/runs/" + run.ID + "/state", worker: run.LeaseOwner, body: body,
			}, want)
		}
		for _, wrote := range []bool{false, true} {
			run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
			state(run, http.MethodPut, map[string]string{"call": "c1"}, http.StatusNoContent)
			waiting, info := saveWorkerChatDecision(t, h, run, data.Viewer.ID, "approved")
			if !h.s.resumeWorkerChat(ctx, waiting, info) {
				t.Fatal("expected a queued resume")
			}
			claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}})
			if err != nil || len(claims) != 1 {
				t.Fatalf("resume: %d runs, %v", len(claims), err)
			}
			resume := claims[0]
			if got := state(resume, http.MethodGet, nil, http.StatusOK)["call"]; got != "c1" {
				t.Fatalf("initial approval = %q", got)
			}
			if wrote {
				if err := h.s.markAgentRunWrite(ctx, resume); err != nil {
					t.Fatal(err)
				}
			}
			state(resume, http.MethodPut, map[string]string{"call": "c2"}, http.StatusNoContent)
			if wrote {
				requeued, stopped, err := repo.ReleaseExpiredAgentRuns(ctx, time.UnixMilli(resume.LeaseUntil+1), 2)
				if err != nil || len(requeued) != 0 || len(stopped) != 1 || stopped[0].ID != resume.ID {
					t.Fatalf("marked resume: %d requeued, %d interrupted, %v", len(requeued), len(stopped), err)
				}
				continue
			}
			retry := reclaimWorkerLoop(t, repo, resume)
			if got := state(retry, http.MethodGet, nil, http.StatusOK)["call"]; got != "c1" {
				t.Fatalf("retry approval = %q, want c1", got)
			}
			h.call(t, retry, "/activities", map[string]any{"seq": 1, "type": "elicitation", "elicitation": map[string]any{
				"kind": "approval", "calls": []map[string]string{{"callId": "c3", "name": "external_tag", "arguments": "{}"}},
			}}, http.StatusOK)
			state(retry, http.MethodPut, map[string]string{"call": "c3"}, http.StatusNoContent)
			h.call(t, retry, "/complete", map[string]string{"status": "awaiting"}, http.StatusOK)
			next, err := repo.AgentSessionStateFor(ctx, run.WorkspaceKey, run.SessionID)
			if err != nil || next.RunID != retry.ID || string(next.Data) != `{"call":"c3"}` {
				t.Fatalf("next approval = %s, %v", next.Data, err)
			}
		}
	}
}

func TestWorkerChatStopBeforeAwaiting(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "elicitation", "elicitation": map[string]any{
			"kind": "approval", "calls": []map[string]string{{"callId": "c1", "name": "external_deploy", "arguments": "{}"}},
		}}, http.StatusOK)
		if err := repo.UpdateAgentSessionStateForRun(ctx, run, &store.AgentSessionState{Data: []byte("held")}); err != nil {
			t.Fatal(err)
		}
		// The claim answer omits the principal, which the completion route reads from the store.
		run, err := repo.AgentRun(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		// The completion request already read the held run when Stop arrived.
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if current, err := repo.CancelAgentRun(ctx, run.ID); err != nil || !current.CancelRequested {
				t.Fatalf("cancel requested = %v, %v", current.CancelRequested, err)
			}
			h.s.completeAgentRun(w, r, agentRuntimeCaller{worker: run.LeaseOwner}, run)
		})
		finished := runtimeJSON[store.AgentRun](t, handler, runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/runs/" + run.ID + "/complete", body: map[string]string{"status": "awaiting"}}, http.StatusOK)
		current, err := repo.AgentRun(ctx, run.ID)
		if err != nil || current.Status != store.AgentRunCanceled || finished.Status != current.Status {
			t.Errorf("completion = %s, stored = %s, %v", finished.Status, current.Status, err)
		}
		if _, err := repo.AgentSessionStateFor(ctx, run.WorkspaceKey, run.SessionID); !errors.Is(err, store.ErrAgentRunNotFound) {
			t.Errorf("expected the canceled run's state to be cleared, got %v", err)
		}
		read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		msg := lastAgentMessage(read.Session)
		part := toolPart(msg.Parts, "c1")
		if msg.Status == agentMessageStreaming || msg.Outcome == nil || msg.Outcome.Status != agentOutcomeCanceled || part == nil || part.ToolCall.ApprovalID != "" {
			t.Fatalf("reply status %q, outcome %+v, call %+v", msg.Status, msg.Outcome, part)
		}
	}
}

func TestWorkerChatReplacementCancelsResume(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		for _, stage := range []string{"queued", "claimed"} {
			t.Run(stage, func(t *testing.T) {
				run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
				waiting, info := saveWorkerChatDecision(t, h, run, data.Viewer.ID, "approved")
				replaced := domain.AgentSession{ID: run.SessionID, Messages: []domain.AgentMessage{{ID: info.MessageID, Status: agentMessageStreaming}}}
				var child store.AgentRun
				observed := store.WithSQLStatementObserver(ctx, func(query string) {
					if child.ID != "" || !strings.HasPrefix(query, "UPDATE agent_runs SET ") {
						return
					}
					// Queue the prepared decision after replacement has selected the parent.
					info.Resume = &workerChatResume{Decisions: map[string]string{"c1": "approved"}}
					var err error
					child, err = h.s.enqueueWorkerChatRun(ctx, store.AgentRun{WorkspaceKey: run.WorkspaceKey, SessionID: run.SessionID, Principal: waiting.Principal}, info, waiting.ID)
					if err != nil {
						t.Fatal(err)
					}
					if stage == "claimed" {
						claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}})
						if err != nil || len(claims) != 1 || claims[0].ID != child.ID {
							t.Fatalf("resume claim: %d runs, %v", len(claims), err)
						}
					}
				})
				if stopped, err := h.s.stopWorkerChat(observed, replaced, run.WorkspaceKey, true); err != nil || !stopped || child.ID == "" {
					t.Fatal("expected replacement to stop the parent after queueing")
				}
				if parent, err := repo.AgentRun(ctx, waiting.ID); err != nil || parent.Status != store.AgentRunCanceled {
					t.Errorf("parent status = %s, %v", parent.Status, err)
				}
				current, err := repo.AgentRun(ctx, child.ID)
				if err != nil || stage == "queued" && current.Status != store.AgentRunCanceled || stage == "claimed" && !current.CancelRequested {
					t.Fatalf("resume status = %s, cancel requested = %v, %v", current.Status, current.CancelRequested, err)
				}
			})
		}
	}
}

func TestWorkerChatExpiryKeepsOtherApproval(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		run := claimedWorkerChat(t, h, key, owner)
		waiting, info := saveWorkerChatDecision(t, h, run, owner, "approved")
		if !h.s.resumeWorkerChat(ctx, waiting, info) {
			t.Fatal("expected a queued resume")
		}
		resume, next, ok := h.s.workerChatRunOf(ctx, key, run.SessionID, info.MessageID)
		if !ok || next.Resume == nil || resume.IdempotencyKey != store.AgentChatResumePrefix+waiting.ID {
			t.Fatal("missing continuation of the first reply")
		}
		other := store.AgentSessionState{WorkspaceKey: key, SessionID: run.SessionID, RunID: newWorkerChatRunID(), Data: []byte("second")}
		if err := repo.SaveAgentSessionState(ctx, other); err != nil {
			t.Fatal(err)
		}
		if !h.s.expireWorkerChatRun(ctx, resume, next, time.Now().Add(h.s.agentWorkerClaimTimeout()+time.Second)) {
			t.Fatal("expected the unclaimed resume to expire")
		}
		if state, err := repo.AgentSessionStateFor(ctx, key, run.SessionID); err != nil || state.RunID != other.RunID || string(state.Data) != "second" {
			t.Fatalf("expected the other reply's approval to remain, got run %q, %v", state.RunID, err)
		}
	}
}

func TestWorkerChatStopKeepsOtherApproval(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		run := claimedWorkerChat(t, h, key, owner)
		if err := repo.UpdateAgentSessionStateForRun(ctx, run, &store.AgentSessionState{Data: []byte("first")}); err != nil {
			t.Fatal(err)
		}
		waiting, info := saveWorkerChatDecision(t, h, run, owner, "approved")
		second := store.AgentRun{ID: newWorkerChatRunID(), WorkspaceKey: key, SessionID: run.SessionID, Principal: waiting.Principal}
		messageID := "agent_message_" + second.ID
		if err := h.s.mutateAgentConversationFor(ctx, key, owner, run.SessionID, "agent.message_updated", nil, false, func(chat *domain.AgentSession) (*domain.AgentActivity, error) {
			chat.Messages = append(chat.Messages, domain.AgentMessage{ID: messageID, Role: "assistant", Status: agentMessageStreaming, CreatedAt: time.Now().UTC()})
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.s.enqueueWorkerChatRun(ctx, second, workerChatRunInfo{MessageID: messageID}, ""); err != nil {
			t.Fatal(err)
		}
		stop := func(id string) {
			t.Helper()
			actor := mcpRouteContext(ctx, mcpActor{WorkspaceKey: key, User: data.Viewer})
			req := httptest.NewRequestWithContext(workspaceFixtureContext(actor), http.MethodPost, "/api/agent/sessions/"+run.SessionID+"/stop?messageId="+id, nil)
			req.SetPathValue("id", run.SessionID)
			w := httptest.NewRecorder()
			h.s.stopAgentSession(w, req)
			if w.Code != http.StatusNoContent {
				t.Fatalf("stop returned %d", w.Code)
			}
		}
		stop(messageID)
		if current, err := repo.AgentRun(ctx, second.ID); err != nil || current.Status != store.AgentRunCanceled {
			t.Fatalf("second status = %s, %v", current.Status, err)
		}
		if !h.s.resumeWorkerChat(ctx, waiting, info) {
			t.Fatal("expected the first reply to resume")
		}
		resume, _, ok := h.s.workerChatRunOf(ctx, key, run.SessionID, info.MessageID)
		if !ok || resume.IdempotencyKey != store.AgentChatResumePrefix+waiting.ID {
			t.Fatal("missing continuation of the first reply")
		}
		if state, err := repo.AgentSessionStateForRun(ctx, resume); err != nil || state.RunID != waiting.ID || string(state.Data) != "first" {
			t.Fatalf("first approval state = %q, %v", state.Data, err)
		}
		stop(info.MessageID)
		if _, err := repo.AgentSessionStateFor(ctx, key, run.SessionID); !errors.Is(err, store.ErrAgentRunNotFound) {
			t.Fatalf("expected the stopped continuation's parent state to be cleared, got %v", err)
		}
	}
}
