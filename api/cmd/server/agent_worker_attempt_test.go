package main

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func claimedWorkerLoop(t *testing.T, repo *store.SQLiteStore) (workerLoopHarness, store.AgentRun) {
	t.Helper()
	h, data := workerRunFixture(t, repo)
	loop := domain.Loop{ID: idgen.New("loop-"), OwnerID: data.Viewer.ID}
	record := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC()}
	if _, err := h.s.queueLoopRunOnWorker(t.Context(), data.Workspace.URLKey, loop, loopTrigger{}, record, h.s.loopLimits()); err != nil {
		t.Fatal(err)
	}
	return h, h.claim(t)
}

func reclaimWorkerLoop(t *testing.T, repo *store.SQLiteStore, run store.AgentRun) store.AgentRun {
	t.Helper()
	now := time.UnixMilli(run.LeaseUntil + 1)
	if _, _, err := repo.ReleaseExpiredAgentRuns(t.Context(), now, 2); err != nil {
		t.Fatal(err)
	}
	claims, err := repo.ClaimAgentRuns(t.Context(), store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}, Now: now})
	if err != nil || len(claims) != 1 || claims[0].ID != run.ID || claims[0].Attempts != run.Attempts+1 {
		t.Fatalf("reclaim: %v, got %d runs", err, len(claims))
	}
	return claims[0]
}

func TestWorkerRunChecksClaimAttempt(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, first := claimedWorkerLoop(t, repo)
		grant, err := repo.AgentRun(t.Context(), first.ID)
		if err != nil {
			t.Fatal(err)
		}
		current := reclaimWorkerLoop(t, repo, first)
		if _, _, err := h.s.mintAgentRunToken(t.Context(), grant); !errors.Is(err, store.ErrAgentRunLeaseLost) {
			t.Errorf("mint for previous attempt: %v", err)
		}
		path := "/internal/agent-runtime/runs/" + first.ID
		call := func(method, route string, attempt int, body any, want int) {
			t.Helper()
			headers := map[string]string{"Flow-Run-Attempt": strconv.Itoa(attempt)}
			status, _, _ := runtimeDo(t, h.handler, runtimeCall{method: method, path: path + route, worker: first.LeaseOwner, bearer: testWorkerSecret, body: body, headers: headers})
			if status != want {
				t.Errorf("%s %s attempt %d: got %d want %d", method, route, attempt, status, want)
			}
		}
		activity := map[string]any{"seq": 1, "type": "text.delta", "body": "current"}
		call("PUT", "/state", current.Attempts, []byte("current"), http.StatusNoContent)
		call("POST", "/activities", first.Attempts, activity, 409)
		call("PUT", "/state", first.Attempts, []byte("old"), 409)
		call("DELETE", "/state", first.Attempts, nil, 409)
		call("POST", "/token", first.Attempts, nil, 409)
		call("POST", "/heartbeat", first.Attempts, nil, 409)
		call("POST", "/complete", first.Attempts, map[string]string{"status": "canceled"}, 409)
		state, err := repo.AgentSessionStateFor(t.Context(), first.WorkspaceKey, first.SessionID)
		if err != nil || string(state.Data) != "current" || h.s.workerLoopStateOf(t.Context(), first.ID).Sequence != 0 {
			t.Fatalf("state or activity changed: %v", err)
		}
		held, err := repo.AgentRun(t.Context(), first.ID)
		if err != nil || held.Status != store.AgentRunLeased || held.LeaseUntil != current.LeaseUntil {
			t.Fatalf("claim changed: %s %v", held.Status, err)
		}
		call("POST", "/activities", current.Attempts, activity, 200)
		if h.s.workerLoopStateOf(t.Context(), first.ID).Draft != "current" {
			t.Fatal("current activity missing")
		}
		h.call(t, current, "/heartbeat", nil, 200) // Older workers omit the attempt.
		call("POST", "/complete", current.Attempts, map[string]string{"status": "done"}, 200)
	}
}

// Reconcile after the runtime route accepts the request, before the handler finishes it.
func TestWorkerCompletionChecksAttemptAtWrite(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, first := claimedWorkerLoop(t, repo)
		route := h.s.agentRuntimeRun(false, func(w http.ResponseWriter, r *http.Request, caller agentRuntimeCaller, accepted store.AgentRun) {
			reclaimWorkerLoop(t, repo, accepted)
			h.s.completeAgentRun(w, r, caller, accepted)
		})
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("id", first.ID)
			route(w, r)
		})
		status, _, _ := runtimeDo(t, handler, runtimeCall{method: "POST", path: "/internal/agent-runtime/runs/" + first.ID + "/complete", worker: first.LeaseOwner, bearer: testWorkerSecret, headers: map[string]string{"Flow-Run-Attempt": strconv.Itoa(first.Attempts)}, body: map[string]string{"status": "canceled"}})
		current, err := repo.AgentRun(t.Context(), first.ID)
		if err != nil || status != http.StatusConflict || current.Attempts != first.Attempts+1 || current.Status != store.AgentRunLeased {
			t.Errorf("completion %d, attempt %d status %s: %v", status, current.Attempts, current.Status, err)
		}
		record, err := repo.LoopRun(t.Context(), first.WorkspaceKey, first.SessionID)
		if err != nil || record.Status != "running" {
			t.Errorf("loop status %s: %v", record.Status, err)
		}
		if current.Status == store.AgentRunLeased {
			h.call(t, current, "/complete", map[string]string{"status": "done"}, 200)
		}
	}
}

// Keep the run passed to each handler at admission while the database lease changes.
func TestWorkerWritesCheckLiveLease(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		for _, change := range []string{"late", "renewed", "new attempt", "new worker"} {
			t.Run(change, func(t *testing.T) {
				ctx := t.Context()
				h, accepted := claimedWorkerLoop(t, repo)
				current := accepted
				stillHeld := change == "late" || change == "renewed"
				if !stillHeld {
					next := accepted
					if change == "new worker" {
						next.LeaseOwner = "w2"
					}
					current = reclaimWorkerLoop(t, repo, next)
					if current.LeaseOwner != next.LeaseOwner {
						t.Fatalf("owner = %q, want %q", current.LeaseOwner, next.LeaseOwner)
					}
				} else {
					// Place the last heartbeat in the past without waiting for a lease.
					var err error
					current, err = repo.HeartbeatAgentRunAttempt(ctx, accepted, time.Minute, time.Now().Add(-2*time.Minute))
					if err != nil {
						t.Fatal(err)
					}
					if change == "renewed" {
						accepted = current
						// The reconciler still leaves the run to the worker at equality.
						current, err = repo.HeartbeatAgentRunAttempt(ctx, accepted, 2*time.Minute, time.UnixMilli(accepted.LeaseUntil))
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				if err := repo.SaveAgentSessionState(ctx, store.AgentSessionState{WorkspaceKey: current.WorkspaceKey, SessionID: current.SessionID, RunID: current.ID, Data: []byte("current")}); err != nil {
					t.Fatal(err)
				}
				call := func(method, path string, body any, handler func(http.ResponseWriter, *http.Request, agentRuntimeCaller, store.AgentRun), success int) {
					t.Helper()
					delayed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						handler(w, r, agentRuntimeCaller{worker: accepted.LeaseOwner}, accepted)
					})
					status, _, _ := runtimeDo(t, delayed, runtimeCall{method: method, path: "/internal/agent-runtime/runs/" + accepted.ID + path, body: body})
					want := http.StatusConflict
					if stillHeld {
						want = success
					}
					if status != want {
						t.Errorf("%s %s = %d, want %d", method, path, status, want)
					}
					if !stillHeld {
						got, err := repo.AgentRun(ctx, current.ID)
						if err != nil || got.Status != current.Status || got.LeaseOwner != current.LeaseOwner || got.Attempts != current.Attempts || got.LeaseUntil != current.LeaseUntil {
							t.Errorf("%s %s changed claim: status %s attempt %d lease %d, err %v", method, path, got.Status, got.Attempts, got.LeaseUntil, err)
						}
					}
				}
				call("PUT", "/state", []byte("saved"), h.s.putAgentSessionState, 204)
				state, err := repo.AgentSessionStateFor(ctx, current.WorkspaceKey, current.SessionID)
				want := "current"
				if stillHeld {
					want = "saved"
				}
				if err != nil || string(state.Data) != want {
					t.Errorf("state after save = %q, %v", state.Data, err)
				}
				call("DELETE", "/state", nil, h.s.deleteAgentSessionState, 204)
				state, err = repo.AgentSessionStateFor(ctx, current.WorkspaceKey, current.SessionID)
				if stillHeld {
					if !errors.Is(err, store.ErrAgentRunNotFound) {
						t.Errorf("state after delete: %v", err)
					}
				} else if err != nil || string(state.Data) != "current" {
					t.Errorf("state after refused delete = %q, %v", state.Data, err)
				}
				call("POST", "/heartbeat", nil, h.s.heartbeatAgentRun, 200)
				if change == "late" {
					// Move the renewed deadline back so completion is also late.
					_, err = repo.HeartbeatAgentRunAttempt(ctx, accepted, 30*time.Second, time.UnixMilli(current.LeaseUntil))
					if err != nil {
						t.Fatal(err)
					}
				}
				call("POST", "/complete", map[string]string{"status": "done"}, h.s.completeAgentRun, 200)
			})
		}
	}
}

func TestWorkerMCPChecksAttempt(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		first := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		current := reclaimWorkerLoop(t, repo, first)
		// Keep the token valid to exercise the attempt check independently of revocation.
		token := h.call(t, current, "/token", nil, http.StatusCreated)["token"].(string)
		params := map[string]any{"name": "list_teams", "arguments": map[string]any{}}
		for _, attempt := range []int{first.Attempts, current.Attempts, 0} {
			headers := map[string]string{}
			if attempt != 0 {
				headers["Flow-Run-Attempt"] = strconv.Itoa(attempt)
			}
			status, response := mcpWithToken(t, h.handler, token, "tools/call", params, headers)
			if attempt == first.Attempts {
				if status != http.StatusConflict {
					t.Errorf("previous attempt returned %d", status)
				}
			} else if result, ok := response["result"].(map[string]any); status != http.StatusOK || !ok || result["isError"] == true {
				t.Errorf("attempt %d returned %d without a tool result", attempt, status)
			}
		}
	}
}

func TestWorkerToolWritesCheckAttempt(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		first := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		current := reclaimWorkerLoop(t, repo, first)
		key := "mcp:call"
		if claimed, err := repo.ClaimAgentRunKey(ctx, first, key); claimed || !errors.Is(err, store.ErrAgentRunLeaseLost) {
			t.Errorf("previous claim = %t, %v", claimed, err)
		}
		if claimed, err := repo.ClaimAgentRunKey(ctx, current, key); !claimed || err != nil {
			t.Errorf("current claim = %t, %v", claimed, err)
		}
		for _, run := range []store.AgentRun{current, first} {
			value := []byte(strconv.Itoa(run.Attempts))
			for name, err := range map[string]error{
				"receipt": repo.ReplaceAgentRunKey(ctx, run, key, value),
				"ledger":  repo.RecordAgentRunToolCall(ctx, run, key, 1, value),
				"guard":   repo.ReplaceAgentRunState(ctx, run, workerRunGuardKey, value),
			} {
				if run.Attempts == first.Attempts && !errors.Is(err, store.ErrAgentRunLeaseLost) || run.Attempts == current.Attempts && err != nil {
					t.Errorf("%s attempt %d: %v", name, run.Attempts, err)
				}
			}
		}
		if value, found, err := repo.AgentRunKey(ctx, current.ID, key); err != nil || !found || string(value) != "2" {
			t.Errorf("receipt %s: %v", value, err)
		}
		if calls, err := repo.AgentRunToolCalls(ctx, current.ID); err != nil || len(calls) != 1 || string(calls[0]) != "2" {
			t.Errorf("ledger %q: %v", calls, err)
		}
		if value, _, _, err := repo.AgentRunState(ctx, current.ID, workerRunGuardKey); err != nil || string(value) != "2" {
			t.Errorf("guard %s: %v", value, err)
		}
	}
}

func checkWorkerActivityAttempt(t *testing.T, s *server, first store.AgentRun, body any) store.AgentRun {
	t.Helper()
	accepted, err := s.store.AgentRun(t.Context(), first.ID)
	if err != nil {
		t.Fatal(err)
	}
	current := reclaimWorkerLoop(t, s.store, accepted)
	post := func(run store.AgentRun, want int) {
		t.Helper()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.postAgentRunActivity(w, r, agentRuntimeCaller{worker: run.LeaseOwner}, run)
		})
		status, _, _ := runtimeDo(t, handler, runtimeCall{method: "POST", path: "/internal/agent-runtime/runs/" + first.ID + "/activities", body: body})
		if status != want {
			t.Errorf("activity attempt %d: got %d want %d", run.Attempts, status, want)
		}
	}
	post(accepted, http.StatusConflict)
	post(current, http.StatusOK)
	return current
}

func TestWorkerChatActivityChecksAttemptAtWrite(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		first := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		current := checkWorkerActivityAttempt(t, h.s, first, map[string]any{"seq": 1, "type": "action", "callId": "lookup", "content": map[string]string{"action": "list_teams"}})
		for attempt, want := range map[int]int{first.Attempts: 0, current.Attempts: 1} {
			rows, err := repo.AgentRunActivities(t.Context(), first.ID, attempt, 0)
			if err != nil || len(rows) != want {
				t.Errorf("attempt %d has %d posts: %v", attempt, len(rows), err)
			}
		}
	}
}

func TestWorkerLoopActivityChecksAttemptAtWrite(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, first := claimedWorkerLoop(t, repo)
		info, _ := workerLoopInfo(first)
		rec, err := h.s.workerLoopRecorder(t.Context(), first, info)
		if err != nil {
			t.Fatal(err)
		}
		current := checkWorkerActivityAttempt(t, h.s, first, map[string]any{"seq": 1, "type": "text.delta", "body": "current"})
		_, version, found, err := repo.AgentRunState(t.Context(), current.ID, workerLoopStateKey)
		if err != nil || !found {
			t.Fatalf("current draft missing: %v", err)
		}
		if ok, err := repo.SwapAgentRunState(t.Context(), first, workerLoopStateKey, version, []byte("null")); ok || !errors.Is(err, store.ErrAgentRunLeaseLost) {
			t.Errorf("previous draft update: %t, %v", ok, err)
		}
		rec.setOutputNow("previous")
		rec.save(true)
		record, err := repo.LoopRun(t.Context(), current.WorkspaceKey, current.SessionID)
		if err != nil || record.Output != "current" || h.s.workerLoopStateOf(t.Context(), current.ID).Draft != "current" {
			t.Errorf("loop output %q: %v", record.Output, err)
		}
		info.ReplyID = idgen.New("reply-")
		if _, err := repo.UpdateLoopRun(t.Context(), first.WorkspaceKey, info.LoopRunID, nil, func(run *domain.LoopRun) error {
			run.Replies = []domain.LoopRunReply{{ID: info.ReplyID, Status: "running", Body: "Continue"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, run := range []store.AgentRun{current, first} {
			reply, err := h.s.workerLoopRecorder(t.Context(), run, info)
			if err != nil {
				t.Fatal(err)
			}
			reply.setOutputNow(strconv.Itoa(run.Attempts))
			reply.save(true)
		}
		record, err = repo.LoopRun(t.Context(), current.WorkspaceKey, current.SessionID)
		if err != nil || len(record.Replies) != 1 || record.Replies[0].Output != "2" {
			t.Errorf("loop reply did not keep the current output: %v", err)
		}
	}
}

func TestWorkerThreadActivityChecksAttemptAtWrite(t *testing.T) {
	repo := selectedFixtureStore(t)
	s := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WriteTools = true, true, true
	s.agent.WorkerSecret = testWorkerSecret
	data := repo.Bootstrap()
	key, team := data.Workspace.URLKey, data.Teams[0].ID
	s.ensureBuiltinApplication(t.Context(), key)
	handler := newTestHandler(t, s)
	appID := s.builtinAgentUserID(t.Context(), key)
	issue := requestJSON[domain.Issue](t, handler, "POST", "/api/issues", map[string]string{"title": "Review this issue", "teamId": team, "delegateId": appID}, 201)
	principal := agentRunPrincipal{Mode: agentRunModeApp, UserID: data.Viewer.ID, AppUserID: appID, TeamID: team}
	first, _ := startWorkerTestRun(t, s, handler, store.AgentRunInput{WorkspaceKey: key, SessionID: issue.AgentSessionID, Kind: store.AgentRunKindDelegation}, principal)
	before, err := repo.AgentTask(t.Context(), key, first.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	checkWorkerActivityAttempt(t, s, first, map[string]string{"type": "thought", "body": "Reading"})
	after, err := repo.AgentTask(t.Context(), key, first.SessionID)
	if err != nil || after.Version != before.Version+1 {
		t.Errorf("task version %d, want %d: %v", after.Version, before.Version+1, err)
	}
}
