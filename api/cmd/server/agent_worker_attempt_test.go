package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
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
	return claimWorkerRetry(t, repo, run, now)
}

func claimWorkerRetry(t *testing.T, repo *store.SQLiteStore, run store.AgentRun, now time.Time) store.AgentRun {
	t.Helper()
	claims, err := repo.ClaimAgentRuns(t.Context(), store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}, Now: now})
	if err != nil || len(claims) != 1 || claims[0].ID != run.ID || claims[0].Attempts != run.Attempts+1 {
		t.Fatalf("reclaim: %v, got %d runs", err, len(claims))
	}
	return claims[0]
}

func TestWorkerLoopRestartChecksQueuedAttempt(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, first := claimedWorkerLoop(t, repo)
		firstInfo, _ := workerLoopInfo(first)
		old, err := h.s.workerLoopRecorder(ctx, first, firstInfo)
		if err != nil {
			t.Fatal(err)
		}
		old.setSummary(&domain.LoopRunSummary{Status: "done", Summary: "Previous report"})
		old.setOutputNow("Previous report")
		old.save(true)
		now := time.UnixMilli(first.LeaseUntil + 1)
		queued, _, err := repo.ReleaseExpiredAgentRuns(ctx, now, 2)
		if err != nil || len(queued) != 1 || queued[0].ID != first.ID {
			t.Fatalf("requeue: %d runs, %v", len(queued), err)
		}
		retry := claimWorkerRetry(t, repo, first, now)
		info, _ := workerLoopInfo(retry)
		rec, err := h.s.workerLoopRecorder(ctx, retry, info)
		if err != nil {
			t.Fatal(err)
		}
		if rec.summary() != nil || rec.run.Output != "" {
			t.Errorf("retry started with summary %+v and output %q", rec.summary(), rec.run.Output)
		}
		events, err := repo.LoopRunEvents(ctx, retry.WorkspaceKey, retry.SessionID, 0)
		if err != nil || len(events) != 2 || events[0].Kind != "summary" || events[1].Kind != "restarted" || string(events[1].Data) != `{"attempt":1}` {
			t.Fatalf("events at claim: %+v, %v", events, err)
		}
		rec.addStep("Review", "Checked the report")
		const answer = "The report is ready."
		if got := h.guard(t, retry, map[string]any{"op": "finish", "phase": "turnLimit", "text": answer}); got.Reply != answer {
			t.Fatalf("retry finish = %+v", got)
		}
		if !h.s.recoverWorkerLoopRun(ctx, queued[0], true) {
			t.Fatal("expected a worker loop")
		}
		record, err := repo.LoopRun(ctx, retry.WorkspaceKey, retry.SessionID)
		if err != nil || record.Output != answer || len(record.Steps) != 1 || record.Steps[0].Title != "Review" {
			t.Fatalf("retry progress: output %q steps %+v, %v", record.Output, record.Steps, err)
		}
		next, _, err := repo.ReleaseExpiredAgentRuns(ctx, time.UnixMilli(retry.LeaseUntil+1), 3)
		if err != nil || len(next) != 1 || next[0].ID != retry.ID {
			t.Fatalf("second requeue: %d runs, %v", len(next), err)
		}
		if record, err := repo.LoopRun(ctx, retry.WorkspaceKey, retry.SessionID); err != nil || record.Output != "" || len(record.Steps) != 0 {
			t.Fatalf("later attempt queued: output %q steps %+v, %v", record.Output, record.Steps, err)
		}
		h.s.recoverWorkerLoopRun(ctx, queued[0], true)
		h.s.recoverWorkerLoopRun(ctx, next[0], true)
		if record, err := repo.LoopRun(ctx, retry.WorkspaceKey, retry.SessionID); err != nil || record.Output != "" || len(record.Steps) != 0 {
			t.Fatalf("restart: output %q steps %+v, %v", record.Output, record.Steps, err)
		}
		events, err = repo.LoopRunEvents(ctx, retry.WorkspaceKey, retry.SessionID, events[1].Seq)
		restarts := 0
		for _, event := range events {
			if event.Kind == "restarted" {
				restarts++
			}
		}
		if err != nil || restarts != 1 {
			t.Fatalf("second restart count %d, %v", restarts, err)
		}
	}
}

func workerToolLoopFixture(t *testing.T, repo *store.SQLiteStore) (workerLoopHarness, string, domain.Loop) {
	t.Helper()
	h, data := workerRunFixture(t, repo)
	ws := data.Workspace.URLKey
	loop := domain.Loop{ID: idgen.New("loop-"), OwnerID: data.Viewer.ID, Name: "Report", Status: "published", Instructions: "List open issues."}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "loop.created", loop.ID, nil, func(data *domain.Bootstrap) error {
		data.Loops = append(data.Loops, loop)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return h, ws, loop
}

func observeWorkerTool(h workerLoopHarness, observe func(string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(r.Context(), observe)))
	})
}

func TestWorkerLoopReplyRestartBeforeClaim(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, ws, loop := workerToolLoopFixture(t, repo)
		reply := domain.LoopRunReply{ID: idgen.New("reply-"), Status: "running", Body: "Continue", Output: "Draft", Steps: []domain.LoopRunStep{{Title: "Review"}}}
		record := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, OutputContract: &domain.LoopOutputContract{}, Status: "completed", Output: "Report", Replies: []domain.LoopRunReply{reply}}
		info := workerLoopRunInfo{LoopRunID: record.ID, LoopID: record.LoopID, ReplyID: reply.ID}
		payload, _ := json.Marshal(map[string]any{"loop": info})
		principal, _ := json.Marshal(agentRunPrincipal{Mode: agentRunModeUser, UserID: loop.OwnerID})
		id := newWorkerChatRunID()
		if err := repo.CreateLoopRun(ctx, ws, record, store.LoopRunLease{Owner: workerLoopLeaseOwner(id)}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := repo.EnqueueAgentRun(ctx, store.AgentRunInput{ID: id, WorkspaceKey: ws, SessionID: record.ID, Kind: store.AgentRunKindLoop, IdempotencyKey: "loop-reply:" + reply.ID, Principal: principal, Payload: payload}); err != nil {
			t.Fatal(err)
		}
		first := h.claim(t)
		token := h.call(t, first, "/token", nil, http.StatusCreated)["token"].(string)
		var retry store.AgentRun
		delayed := observeWorkerTool(h, func(q string) {
			if retry.ID == "" && strings.Contains(q, " FROM loop_run_records ") {
				retry = reclaimWorkerLoop(t, repo, first)
			}
		})
		args := map[string]any{"status": "done", "summary": "Previous report"}
		if result := callRunTool(t, delayed, token, loopFinishToolName, args, nil); retry.ID == "" || result["isError"] != true || !strings.Contains(runToolText(result), "could not save") {
			t.Fatalf("late reply summary: %v", result)
		}
		rec, err := h.s.workerLoopRecorder(ctx, retry, info)
		if err != nil || rec.summary() != nil || rec.run.Output != record.Output || rec.reply.Body != reply.Body || rec.reply.Output != "" || len(rec.reply.Steps) != 0 {
			t.Fatalf("reply restart: %+v, %v", rec, err)
		}
	}
}

func TestWorkerLoopActivityChecksHeldAttempt(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, first := claimedWorkerLoop(t, repo)
		info, _ := workerLoopInfo(first)
		rec, err := h.s.workerLoopRecorder(ctx, first, info)
		if err != nil {
			t.Fatal(err)
		}
		retry := reclaimWorkerLoop(t, repo, first)
		// The handler already has the original claim. The same worker now holds the retry.
		delayed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.s.postAgentRunActivity(w, r, agentRuntimeCaller{worker: first.LeaseOwner}, first)
		})
		status, _, _ := runtimeDo(t, delayed, runtimeCall{method: "POST", path: "/internal/agent-runtime/runs/" + first.ID + "/activities",
			body: map[string]any{"seq": 9, "type": "text.delta", "body": "previous"}})
		state := h.s.workerLoopStateOf(ctx, retry.ID)
		record, err := repo.LoopRun(ctx, retry.WorkspaceKey, retry.SessionID)
		if err != nil || status != http.StatusConflict || state.Sequence != 0 || state.Draft != "" || record.Output != "" {
			t.Errorf("previous activity: status %d seq %d draft %q output %q, %v", status, state.Sequence, state.Draft, record.Output, err)
		}
		h.call(t, retry, "/activities", map[string]any{"seq": 1, "type": "text.delta", "body": "current"}, http.StatusOK)
		// A progress save can also follow the state write across a change of attempt.
		rec.setOutputNow("previous")
		rec.save(true)
		state = h.s.workerLoopStateOf(ctx, retry.ID)
		record, err = repo.LoopRun(ctx, retry.WorkspaceKey, retry.SessionID)
		if err != nil || state.Sequence != 1 || state.Draft != "current" || record.Output != "current" {
			t.Errorf("retry activity: seq %d draft %q output %q, %v", state.Sequence, state.Draft, record.Output, err)
		}
		// Requeue initializes loop state, so exercise the insert path with a fresh key.
		if swapped, err := repo.SwapAgentRunState(ctx, first, "progress", 0, []byte("previous")); swapped || !errors.Is(err, store.ErrAgentRunLeaseLost) {
			t.Errorf("previous insert: swapped %t, %v", swapped, err)
		}
		for _, version := range []int64{0, 1} {
			statements := 0
			observed := store.WithSQLStatementObserver(ctx, func(string) { statements++ })
			if swapped, err := repo.SwapAgentRunState(observed, retry, "progress", version, []byte("current")); !swapped || err != nil || statements != 1 {
				t.Errorf("retry version %d: swapped %t in %d statements, %v", version, swapped, statements, err)
			}
		}
		rounds := 0
		err = h.s.updateAgentRunState(ctx, first, "progress", func(raw []byte, _ bool) ([]byte, error) {
			rounds++
			return raw, nil
		})
		if !errors.Is(err, store.ErrAgentRunLeaseLost) || rounds != 1 {
			t.Errorf("previous update: %d rounds, %v", rounds, err)
		}
		// Reply progress uses a separate save path on a completed loop.
		info.ReplyID = idgen.New("reply-")
		if _, err := repo.UpdateLoopRun(ctx, retry.WorkspaceKey, retry.SessionID, nil, func(run *domain.LoopRun) error {
			run.Status = "completed"
			run.Replies = []domain.LoopRunReply{{ID: info.ReplyID, Status: "running", Body: "Summarize the report"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, attempt := range []store.AgentRun{retry, first} {
			reply, err := h.s.workerLoopRecorder(ctx, attempt, info)
			if err != nil {
				t.Fatal(err)
			}
			reply.setOutputNow(strconv.Itoa(attempt.Attempts))
			reply.save(true)
		}
		record, err = repo.LoopRun(ctx, retry.WorkspaceKey, retry.SessionID)
		if err != nil || len(record.Replies) != 1 || record.Replies[0].Output != strconv.Itoa(retry.Attempts) {
			t.Errorf("retry replies: %+v, %v", record.Replies, err)
		}
	}
}

func TestWorkerLoopActivityRetriesRecordRead(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, run := claimedWorkerLoop(t, repo)
		body := map[string]any{"seq": 1, "type": "text.delta", "body": "Report"}
		call := runtimeCall{method: "POST", path: "/internal/agent-runtime/runs/" + run.ID + "/activities", body: body}
		failed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			outage := &outageContext{Context: r.Context(), done: make(chan struct{})}
			ctx := store.WithSQLStatementObserver(outage, func(q string) {
				if strings.Contains(q, " FROM loop_run_records ") && outage.Err() == nil {
					close(outage.done)
				}
			})
			h.s.postAgentRunActivity(w, r.WithContext(ctx), agentRuntimeCaller{worker: run.LeaseOwner}, run)
			if outage.Err() == nil {
				t.Fatal("loop read was not reached")
			}
		})
		status, _, headers := runtimeDo(t, failed, call)
		if status != http.StatusServiceUnavailable || headers.Get("Retry-After") != "2" || h.s.workerLoopStateOf(t.Context(), run.ID).Sequence != 0 {
			t.Fatalf("loop read status %d, Retry-After %q", status, headers.Get("Retry-After"))
		}
		h.call(t, run, "/activities", body, http.StatusOK)
		h.call(t, run, "/activities", body, http.StatusOK)
		state := h.s.workerLoopStateOf(t.Context(), run.ID)
		record, err := repo.LoopRun(t.Context(), run.WorkspaceKey, run.SessionID)
		if err != nil || state.Sequence != 1 || state.Draft != "Report" || record.Output != "Report" {
			t.Fatalf("retry seq %d draft %q output %q, %v", state.Sequence, state.Draft, record.Output, err)
		}
		for _, info := range []workerLoopRunInfo{{LoopRunID: "missing"}, {LoopRunID: run.SessionID, ReplyID: "missing"}} {
			missing := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.s.postWorkerLoopActivity(w, r, run, info)
			})
			if status, _, _ := runtimeDo(t, missing, call); status != http.StatusConflict {
				t.Errorf("missing loop or reply: status %d", status)
			}
		}
	}
}

func TestWorkerLoopFinishChecksRunningAttempt(t *testing.T) {
	for _, stage := range []string{"cancel requested", "cancelled", "deleted", "cancelled reply", "deleted reply", "lost attempt", "invalid state"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			for _, repo := range scaleServerTestStores(t) {
				h, run := claimedWorkerLoop(t, repo)
				info, _ := workerLoopInfo(run)
				want := http.StatusConflict
				var err error
				var afterRead func() error
				switch stage {
				case "cancel requested":
					_, err = repo.CancelAgentRun(ctx, run.ID)
				case "cancelled", "deleted":
					afterRead = func() error {
						if stage == "deleted" {
							return repo.DeleteLoopRuns(ctx, run.WorkspaceKey, info.LoopID)
						}
						_, err := repo.UpdateLoopRun(ctx, run.WorkspaceKey, run.SessionID, nil, func(record *domain.LoopRun) error {
							record.Status, record.Output = "cancelled", "Partial"
							return nil
						})
						return err
					}
				case "cancelled reply", "deleted reply":
					info.ReplyID = "reply"
					run.Payload, _ = json.Marshal(map[string]any{"loop": info})
					_, err = repo.UpdateLoopRun(ctx, run.WorkspaceKey, run.SessionID, nil, func(record *domain.LoopRun) error {
						record.Status, record.Output = "completed", "Original"
						if stage == "cancelled reply" {
							record.Replies = []domain.LoopRunReply{{ID: info.ReplyID, Status: "cancelled", Output: "Partial"}}
						}
						return nil
					})
				case "lost attempt":
					_, err = repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Attempt: run.Attempts, Status: store.AgentRunCanceled}, time.Now())
				case "invalid state":
					err = repo.ReplaceAgentRunState(ctx, run, workerLoopStateKey, []byte("{"))
					want = http.StatusInternalServerError
				}
				if err != nil {
					t.Fatal(err)
				}
				guard := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					observed := store.WithSQLStatementObserver(r.Context(), func(q string) {
						if afterRead != nil && strings.HasPrefix(q, "SELECT state_data,version FROM agent_run_states") {
							if err := afterRead(); err != nil {
								t.Fatal(err)
							}
							afterRead = nil
						}
					})
					h.s.agentRunGuard(w, r.WithContext(observed), agentRuntimeCaller{worker: run.LeaseOwner}, run)
				})
				code, _, _ := runtimeDo(t, guard, runtimeCall{method: "POST", path: "/guard", body: map[string]any{"op": "finish", "round": 1, "text": "Late answer"}})
				if code != want {
					t.Errorf("guard returned %d, want %d", code, want)
				}
				if raw, _, found, err := repo.AgentRunState(ctx, run.ID, workerLoopStateKey); err != nil || found != (stage == "invalid state") || found && string(raw) != "{" {
					t.Fatalf("guard changed: found=%v err=%v", found, err)
				}
				if stage == "invalid state" {
					h.call(t, run, "/complete", map[string]any{"status": "failed", "unconfirmedRound": 1}, http.StatusOK)
					if agent, err := repo.AgentRun(ctx, run.ID); err != nil || agent.Status != store.AgentRunFailed || agent.LeaseOwner != "" || agent.LeaseUntil != 0 || agent.Attempts != run.Attempts {
						t.Fatalf("completion after invalid state: status %q err=%v", agent.Status, err)
					}
				}
				if stage == "cancel requested" {
					h.call(t, run, "/complete", map[string]string{"status": "failed", "error": "finish refused"}, http.StatusOK)
					agent, err := repo.AgentRun(ctx, run.ID)
					if err != nil || agent.Status != store.AgentRunCanceled || agent.Error != "" {
						t.Fatalf("agent status %q error %q err=%v", agent.Status, agent.Error, err)
					}
				}
				record, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID)
				if stage == "deleted" {
					if !errors.Is(err, store.ErrLoopRunNotFound) {
						t.Fatalf("deleted run: %v", err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				switch stage {
				case "invalid state":
					if record.Status != "failed" || record.FailureReason != "error" || record.Error != "The saved loop run state could not be read." || record.Output != "" || record.FinishedAt == nil {
						t.Errorf("loop status %q reason %q error %q output %q finished %v", record.Status, record.FailureReason, record.Error, record.Output, record.FinishedAt)
					}
				case "cancel requested", "cancelled":
					if record.Status != "cancelled" || stage == "cancelled" && record.Output != "Partial" {
						t.Errorf("status %q output %q", record.Status, record.Output)
					}
				case "cancelled reply", "deleted reply":
					reply := loopRunReplyByID(&record, info.ReplyID)
					if record.Output != "Original" || stage == "deleted reply" && reply != nil || stage == "cancelled reply" && (reply == nil || reply.Status != "cancelled" || reply.Output != "Partial") {
						t.Errorf("parent output %q reply %+v", record.Output, reply)
					}
				}
			}
		})
	}
}

func TestWorkerLoopFinishRequiresSavedState(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, run := claimedWorkerLoop(t, repo)
		info, _ := workerLoopInfo(run)
		const text = "Checked the report."
		request := workerRunGuardRequest{Op: "finish", Phase: "turnLimit", Text: text}
		// Interrupt the state write after staging the output and its events.
		interrupt := errors.New("interrupt finish")
		staged := false
		write := store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "UPDATE loop_run_records SET") {
				staged = true
			}
			if strings.HasPrefix(q, "INSERT INTO agent_run_states") {
				panic(interrupt)
			}
		})
		func() {
			defer func() {
				if caught := recover(); caught != interrupt || !staged {
					t.Fatalf("output staged=%t, interruption=%v", staged, caught)
				}
			}()
			h.s.workerLoopGuardOp(write, run, info, request)
		}()
		record, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID)
		if err != nil || record.Output != "" || record.Summary != nil {
			t.Fatalf("uncommitted output %q summary %+v err=%v", record.Output, record.Summary, err)
		}
		if events, err := repo.LoopRunEvents(ctx, run.WorkspaceKey, run.SessionID, 0); err != nil || len(events) != 0 {
			t.Fatalf("uncommitted events: %+v err=%v", events, err)
		}
		if _, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Attempt: run.Attempts, Status: store.AgentRunCanceled}, time.Now()); err != nil {
			t.Fatal(err)
		}
		got, err := h.s.workerLoopGuardOp(ctx, run, info, request)
		if !errors.Is(err, store.ErrAgentRunLeaseLost) || got.Reply != "" || h.s.workerLoopStateOf(ctx, run.ID).Finished {
			t.Fatalf("finish after loss: response=%+v err=%v", got, err)
		}
	}
}

func TestWorkerLoopCompletionWaitsForFinish(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, run := claimedWorkerLoop(t, repo)
		info, _ := workerLoopInfo(run)
		if got := h.guard(t, run, map[string]any{"op": "finish", "phase": "reply", "round": 1, "text": "Checked the report."}); got.Nudge == "" {
			t.Fatalf("first round: %+v", got)
		}
		const answer = "Checked the report.\n\nReport ready."
		staged, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var response workerRunGuardResponse
		var finishErr error
		hold := store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "INSERT INTO agent_run_states") {
				close(staged)
				<-release
			}
		})
		go func() {
			defer close(finished)
			response, finishErr = h.s.workerLoopGuardOp(hold, run, info, workerRunGuardRequest{Op: "finish", Phase: "reply", Round: 2, Text: "Report ready."})
		}()
		select {
		case <-staged:
		case <-finished:
			t.Fatalf("finish ended before its state write: %+v err=%v", response, finishErr)
		}

		// Let finish commit just before completion acquires the run row.
		// SQLite also needs the writer released before its first UPDATE.
		started := false
		complete := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			observed := store.WithSQLStatementObserver(r.Context(), func(q string) {
				if !started && strings.HasPrefix(q, "UPDATE agent_runs SET") {
					started = true
					close(release)
					<-finished
				}
			})
			h.s.completeAgentRun(w, r.WithContext(observed), agentRuntimeCaller{worker: run.LeaseOwner}, run)
		})
		body := map[string]any{"status": "failed", "unconfirmedRound": 2, "error": "The loop result could not be confirmed."}
		code, _, _ := runtimeDo(t, complete, runtimeCall{method: "POST", path: "/complete", body: body})
		if !started {
			close(release)
			<-finished
			t.Fatalf("completion ended before the run update: %d", code)
		}
		if code != http.StatusOK || finishErr != nil || response.Reply != answer {
			t.Fatalf("completion %d finish %+v err=%v", code, response, finishErr)
		}
		agent, err := repo.AgentRun(ctx, run.ID)
		if err != nil || agent.Status != store.AgentRunDone || agent.Error != "" {
			t.Errorf("agent status %q error %q err=%v", agent.Status, agent.Error, err)
		}
		record, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID)
		if err != nil || record.Status != "completed" || record.FailureReason != "" || record.Output != answer {
			t.Fatalf("loop status %q reason %q output %q err=%v", record.Status, record.FailureReason, record.Output, err)
		}
	}
}

func TestWorkerLoopCompletionChecksUnconfirmedRound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		round  int
		finish bool
	}{
		{"saved", 2, true},
		{"cancelled", 2, true},
		{"refused", 0, true},
		{"different round", 1, true},
		{"nudge", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, repo := range scaleServerTestStores(t) {
				h, run := claimedWorkerLoop(t, repo)
				if got := h.guard(t, run, map[string]any{"op": "finish", "phase": "reply", "round": 1, "text": "Checked the report."}); got.Nudge == "" {
					t.Fatalf("first round: %+v", got)
				}
				const answer = "Checked the report.\n\nReport ready."
				if tc.finish {
					if got := h.guard(t, run, map[string]any{"op": "finish", "phase": "reply", "round": 2, "text": "Report ready."}); got.Reply != answer {
						t.Fatalf("second round: %+v", got)
					}
				}
				body := map[string]any{"status": "failed", "error": "The loop result could not be confirmed."}
				if tc.round != 0 {
					body["unconfirmedRound"] = tc.round
				}
				if tc.name == "cancelled" {
					if _, err := repo.CancelAgentRun(t.Context(), run.ID); err != nil {
						t.Fatal(err)
					}
				}
				h.call(t, run, "/complete", body, http.StatusOK)
				agent, err := repo.AgentRun(t.Context(), run.ID)
				if err != nil {
					t.Fatal(err)
				}
				record, err := repo.LoopRun(t.Context(), run.WorkspaceKey, run.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "cancelled" {
					if agent.Status != store.AgentRunCanceled || agent.Error != "" || record.Status != "cancelled" || record.Output != answer {
						t.Fatalf("cancelled finish: agent %s %q loop %s output %q", agent.Status, agent.Error, record.Status, record.Output)
					}
				} else if tc.round == 2 {
					if agent.Status != store.AgentRunDone || agent.Error != "" || record.Status != "completed" || record.FailureReason != "" || record.Output != answer {
						t.Fatalf("saved finish: agent %s %q loop %s %q output %q", agent.Status, agent.Error, record.Status, record.FailureReason, record.Output)
					}
				} else if agent.Status != store.AgentRunFailed || record.FailureReason != "provider_error" {
					t.Fatalf("failure: agent %s loop %s %q", agent.Status, record.Status, record.FailureReason)
				}
			}
		})
	}
}

func TestWorkerLoopFinishKeepsLatestRound(t *testing.T) {
	for _, delay := range []int{1, 2} {
		t.Run("read "+strconv.Itoa(delay), func(t *testing.T) {
			ctx := t.Context()
			for driver, repo := range scaleServerTestStores(t) {
				h, run := claimedWorkerLoop(t, repo)
				info, _ := workerLoopInfo(run)
				const first, last = "Checked the report.", "Report ready."
				const answer = first + "\n\n" + last
				one := map[string]any{"op": "finish", "phase": "reply", "round": 1, "text": first}
				two := map[string]any{"op": "finish", "phase": "reply", "round": 2, "text": last}
				version := func() int64 {
					_, v, found, err := repo.AgentRunState(ctx, run.ID, workerLoopStateKey)
					if err != nil || !found {
						t.Fatalf("finish version: found=%t err=%v", found, err)
					}
					return v
				}
				var saved int64
				advance := func() {
					if got := h.guard(t, run, one); got.Nudge == "" {
						t.Fatalf("first round: %+v", got)
					}
					if got := h.guard(t, run, two); got.Reply != answer {
						t.Fatalf("second round: %+v", got)
					}
					saved = version()
				}
				// The recorder and guard each look up missing state. Let the retry
				// proceed at the selected read, or after commit if already locked.
				reads, locked, guarded := 0, false, false
				delayed := store.WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, " FROM agent_runs ") {
						locked = true
						if driver != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE") {
							t.Errorf("missing attempt lock: %s", q)
						}
					}
					if locked && strings.Contains(q, " FROM agent_run_states ") {
						guarded = true
					}
					if !locked && strings.Contains(q, " FROM agent_run_keys ") {
						reads++
						if reads == delay {
							advance()
						}
					}
				})
				got, err := h.s.workerLoopGuardOp(delayed, run, info, workerRunGuardRequest{Op: "finish", Phase: "reply", Round: 1, Text: first})
				if err != nil {
					t.Fatal(err)
				}
				if saved == 0 {
					if delay == 1 || !guarded || got.Nudge == "" {
						t.Fatalf("first finish: guarded=%t response=%+v", guarded, got)
					}
					advance()
				} else if got.Reply != answer || got.Nudge != "" {
					t.Errorf("delayed finish: %+v", got)
				}
				for _, request := range []map[string]any{one, two} {
					if replay := h.guard(t, run, request); replay.Reply != answer || replay.Nudge != "" || replay.Error != "" {
						t.Errorf("replay round %v: %+v", request["round"], replay)
					}
				}
				state := h.s.workerLoopStateOf(ctx, run.ID)
				if current := version(); current != saved || !state.Finished || state.FinishRound != 2 || state.Output != answer || state.Corrections != 1 {
					t.Errorf("version %d want %d, state %+v", current, saved, state)
				}
				record, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID)
				if err != nil || record.Output != answer {
					t.Fatalf("saved output %q err=%v", record.Output, err)
				}
			}
		})
	}
}

func TestWorkerLoopFinishReplay(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, run := claimedWorkerLoop(t, repo)
		for i, text := range []string{"Checked the report.", "Report ready."} {
			request := map[string]any{"op": "finish", "phase": "reply", "round": i + 1, "text": text}
			first := h.guard(t, run, request)
			again := h.guard(t, run, request)
			if first != again || i == 0 && first.Nudge == "" || i == 1 && first.Reply != "Checked the report.\n\nReport ready." {
				t.Fatalf("finish %d: %+v then %+v", i, first, again)
			}
		}
		state := h.s.workerLoopStateOf(t.Context(), run.ID)
		if !state.Finished || state.Corrections != 1 || state.Output != "Checked the report.\n\nReport ready." {
			t.Fatalf("saved finish: %+v", state)
		}
	}
}

func TestWorkerLoopToolBudgetChecksHeldAttempt(t *testing.T) {
	for _, stage := range []string{"before count", "before cancel"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			for _, repo := range scaleServerTestStores(t) {
				h, ws, loop := workerToolLoopFixture(t, repo)
				setLoopLimits(h.s, func(limits *loopRunLimits) { limits.MaxToolCalls = 1 })
				record := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC(), OutputContract: &domain.LoopOutputContract{}}
				if _, err := h.s.queueLoopRunOnWorker(ctx, ws, loop, loopTrigger{}, record, h.s.loopLimits()); err != nil {
					t.Fatal(err)
				}
				first := h.claim(t)
				atLimit := func(run store.AgentRun) {
					t.Helper()
					if _, err := h.s.updateWorkerLoopState(ctx, run, func(state *workerLoopState) { state.ToolCalls = 1 }); err != nil {
						t.Fatal(err)
					}
				}
				atLimit(first)
				token := h.call(t, first, "/token", nil, http.StatusCreated)["token"].(string)
				var retry store.AgentRun
				cancelWrites := 0
				delayed := observeWorkerTool(h, func(q string) {
					// The write marker also reads cancel_requested in its predicate.
					cancel := strings.HasPrefix(q, "UPDATE agent_runs SET cancel_requested=1,")
					if strings.HasPrefix(q, "UPDATE agent_runs SET") && strings.Contains(q, "cancel_requested") {
						cancelWrites++
					}
					if retry.ID == "" && (stage == "before count" && strings.Contains(q, " FROM loop_run_records ") || stage == "before cancel" && cancel) {
						retry = reclaimWorkerLoop(t, repo, first)
						atLimit(retry)
					}
				})
				result := callRunTool(t, delayed, token, "list_issues", map[string]any{}, nil)
				held, err := repo.AgentRun(ctx, first.ID)
				state := h.s.workerLoopStateOf(ctx, first.ID)
				if err != nil || retry.ID == "" || held.Attempts != retry.Attempts || held.CancelRequested || state.ToolCalls != 1 || state.FailReason != "" || result["isError"] != true {
					t.Fatalf("attempt %d, cancel %v, calls %d, reason %q, result %v, %v", held.Attempts, held.CancelRequested, state.ToolCalls, state.FailReason, result, err)
				}
				if stage == "before count" && (cancelWrites != 0 || !strings.Contains(runToolText(result), "not executed")) {
					t.Fatal("refused count continued to cancellation")
				}
				if stage == "before cancel" && cancelWrites != 1 {
					t.Fatalf("expected one attempt cancellation, got %d run updates", cancelWrites)
				}
				token = h.call(t, retry, "/token", nil, http.StatusCreated)["token"].(string)
				callRunTool(t, h.handler, token, "list_issues", map[string]any{}, nil)
				if held, err := repo.AgentRun(ctx, retry.ID); err != nil || !held.CancelRequested || h.s.workerLoopStateOf(ctx, retry.ID).FailReason != "budget_exhausted" {
					t.Fatalf("current budget cancellation %v, %v", held.CancelRequested, err)
				}
			}
		})
	}
}

func TestWorkerLoopRetryClearsEmptyResponse(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, first := claimedWorkerLoop(t, repo)
		if got := h.guard(t, first, map[string]any{"op": "finish", "phase": "reply"}); got.Error == "" ||
			h.s.workerLoopStateOf(ctx, first.ID).FailReason != "empty_response" {
			t.Fatalf("expected an empty response failure, got %+v", got)
		}
		// The next worker claims the retry before the reconciler resumes.
		retry := reclaimWorkerLoop(t, repo, first)
		h.guard(t, retry, map[string]any{"op": "start"})
		const answer = "The report is ready."
		if got := h.guard(t, retry, map[string]any{"op": "finish", "phase": "turnLimit", "text": answer}); got.Error != "" || got.Reply != answer {
			t.Fatalf("retry finish = %+v", got)
		}

		// A confirmed write still prevents another restart.
		if err := repo.MarkAgentRunAttemptWrote(ctx, retry.ID, retry.Attempts); err != nil {
			t.Fatal(err)
		}
		h.s.recordAgentRunWrite(ctx, retry, agentWriteOutcome{Tool: "save_issue", Status: agentWriteSucceeded})
		queued, stopped, err := repo.ReleaseExpiredAgentRuns(ctx, time.UnixMilli(retry.LeaseUntil+1), 3)
		if err != nil || len(queued) != 0 || len(stopped) != 1 || stopped[0].ID != retry.ID || !stopped[0].Wrote {
			t.Fatalf("release after write: queued=%d interrupted=%d err=%v", len(queued), len(stopped), err)
		}
		ledger, err := h.s.readAgentRunLedger(ctx, retry)
		if err != nil || len(ledger.outcomes) != 1 || ledger.outcomes[0].Status != agentWriteSucceeded || h.s.workerLoopStateOf(ctx, retry.ID).Output != answer {
			t.Fatalf("interrupted attempt lost its output or write: %+v, %v", ledger, err)
		}
	}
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

func TestWorkerThreadOutputReceipt(t *testing.T) {
	for _, tc := range []struct{ name, key, pause string }{
		{"interrupted receipt", "progress", ""},
		{"concurrent before session read", "progress", "archived_by FROM application_agent_tasks"},
		{"concurrent after session read", "progress", "lease_until FROM application_agent_tasks"},
		{"unkeyed", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, handler, run, task := workerRunReadFixture(t)
			input := map[string]string{"type": "output", "body": "Work in progress"}
			if tc.key != "" {
				input["activityId"] = tc.key
			}
			call := runtimeCall{method: "POST", path: "/internal/agent-runtime/runs/" + run.ID + "/activities",
				worker: run.LeaseOwner, bearer: testWorkerSecret, body: input}
			type reply struct {
				status int
				body   []byte
			}
			post := func(observe func(string)) reply {
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(r.Context(), observe)))
				})
				status, body, _ := runtimeDo(t, h, call)
				return reply{status, body}
			}
			other, resume := make(chan reply, 1), make(chan struct{})
			if tc.pause != "" {
				// Both requests miss the receipt. Pause outside any transaction
				// so the second can commit even on a single SQLite connection.
				ready := make(chan struct{})
				go func() {
					paused := false
					other <- post(func(q string) {
						if !paused && strings.Contains(q, tc.pause) {
							paused = true
							close(ready)
							<-resume
						}
					})
				}()
				select {
				case <-ready:
				case early := <-other:
					t.Fatalf("session read missing, status=%d", early.status)
				}
			} else if tc.key != "" {
				fault := refuseWorkerRead(t, "INSERT INTO agent_run_keys", "")
				broken := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handler.ServeHTTP(w, r.WithContext(fault))
				})
				runtimeDo(t, broken, call) // Discard the first response.
				if fault.Err() == nil {
					t.Fatal("receipt insert was not interrupted")
				}
				if _, found, err := s.store.AgentRunKey(t.Context(), run.ID, "activity:"+tc.key); err != nil || found {
					t.Fatalf("interrupted receipt found=%v err=%v", found, err)
				}
			}
			var reads, inserts, sessions, claims, updates, activities int
			got := post(func(q string) {
				switch {
				case strings.HasPrefix(q, "SELECT result FROM agent_run_keys"):
					reads++
				case strings.HasPrefix(q, "INSERT INTO agent_run_keys"):
					inserts++
				case strings.HasPrefix(q, "SELECT data,status,version,archived_at,archived_by"):
					sessions++
				case strings.HasPrefix(q, "SELECT 1 FROM agent_runs WHERE id="):
					claims++
				case strings.HasPrefix(q, "UPDATE application_agent_tasks"):
					updates++
				case strings.HasPrefix(q, "INSERT INTO application_agent_activities"):
					activities++
				}
			})
			close(resume)
			if tc.pause != "" {
				if repeated := <-other; repeated.status != http.StatusOK || !bytes.Equal(repeated.body, got.body) {
					t.Errorf("concurrent response differs, status=%d", repeated.status)
				}
			}
			wantKeys := 0
			if tc.key != "" {
				wantKeys = 1
				if raw, found, err := s.store.AgentRunKey(t.Context(), run.ID, "activity:"+tc.key); err != nil || !found || !bytes.Equal(raw, got.body) {
					t.Errorf("saved response differs, found=%v err=%v", found, err)
				}
			}
			if got.status != http.StatusOK || reads != wantKeys || inserts != wantKeys || sessions != 2 || claims != 1 || updates != 1 || activities != 1 {
				t.Errorf("status=%d receipt reads/inserts=%d/%d task reads=%d claim checks=%d task updates=%d activity inserts=%d", got.status, reads, inserts, sessions, claims, updates, activities)
			}
			items, err := s.store.AgentActivities(t.Context(), task.WorkspaceKey, task.ID, "")
			if err != nil || len(items) != 1 || items[0].Type != "output" || items[0].Body != input["body"] {
				t.Fatalf("expected one output, got %d activities err=%v", len(items), err)
			}
			saved, err := s.store.AgentTask(t.Context(), task.WorkspaceKey, task.ID)
			var response struct {
				ActivityID string
				Session    domain.AgentTask
			}
			if err != nil || saved.Version != task.Version+1 || json.Unmarshal(got.body, &response) != nil ||
				response.ActivityID != items[0].ID || response.Session.ID != task.ID || response.Session.Version != saved.Version {
				t.Fatalf("expected one version advance and its receipt, version=%d err=%v", saved.Version, err)
			}
		})
	}
}

func TestWorkerThreadOutputCommitReply(t *testing.T) {
	s, handler, run, task := workerRunReadFixture(t)
	call := runtimeCall{method: "POST", path: "/internal/agent-runtime/runs/" + run.ID + "/activities",
		worker: run.LeaseOwner, bearer: testWorkerSecret,
		body: map[string]string{"type": "output", "activityId": "progress", "body": "Work in progress"}}
	var attempts, inserts, commits, confirmations int
	observed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
			switch {
			case strings.Contains(q, "lease_until FROM application_agent_tasks"):
				attempts++
			case strings.HasPrefix(q, "INSERT INTO agent_run_keys"):
				inserts++
			case commits > 0 && strings.HasPrefix(q, "SELECT result FROM agent_run_keys"):
				confirmations++
			}
		})
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	defer s.store.SetObservedCommitAnswerForTesting(func() error {
		if inserts > commits {
			commits++
			return sql.ErrConnDone
		}
		return nil
	})()
	status, body, _ := runtimeDo(t, observed, call)
	if status != http.StatusOK || attempts != 1 || inserts != 1 || commits != 1 || confirmations != 1 {
		t.Fatalf("status=%d attempts=%d inserts=%d commits=%d confirmations=%d", status, attempts, inserts, commits, confirmations)
	}
	replayed, second, _ := runtimeDo(t, handler, call)
	saved, found, err := s.store.AgentRunKey(t.Context(), run.ID, "activity:progress")
	if err != nil || !found || replayed != http.StatusOK || !bytes.Equal(saved, body) || !bytes.Equal(saved, second) {
		t.Fatalf("receipt mismatch on replay, status=%d found=%v err=%v", replayed, found, err)
	}
	items, err := s.store.AgentActivities(t.Context(), task.WorkspaceKey, task.ID, "")
	if err != nil || len(items) != 1 || items[0].Type != "output" {
		t.Fatalf("activities=%d err=%v", len(items), err)
	}
	current, err := s.store.AgentTask(t.Context(), task.WorkspaceKey, task.ID)
	if err != nil || current.Version != task.Version+1 {
		t.Fatalf("session version=%d err=%v", current.Version, err)
	}
}

func TestWorkerThreadOutputWriteRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cause  error
		status int
	}{
		{"temporary", store.ErrDatabaseUnavailable, http.StatusOK},
		{"permanent", errors.New("session read failed"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, run, task := workerRunReadFixture(t)
			fault := failSettingsRead(t.Context(), ".storedAgentTask", tc.cause)
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r, closeReads := beginRequestResourceReads(r.WithContext(fault))
				defer closeReads()
				s.postAgentRunActivity(w, r, agentRuntimeCaller{worker: run.LeaseOwner}, run)
			})
			status, body, _ := runtimeDo(t, h, runtimeCall{method: "POST", path: "/activities",
				body: map[string]string{"type": "output", "activityId": "progress", "body": "Work in progress"}})
			if !fault.fired.Load() || status != tc.status {
				t.Fatalf("injected=%t status=%d want=%d", fault.fired.Load(), status, tc.status)
			}
			want := 0
			if tc.status == http.StatusOK {
				want = 1
			}
			saved, found, err := s.store.AgentRunKey(t.Context(), run.ID, "activity:progress")
			if err != nil || found != (want == 1) || found && !bytes.Equal(saved, body) {
				t.Errorf("receipt found=%v err=%v", found, err)
			}
			items, err := s.store.AgentActivities(t.Context(), task.WorkspaceKey, task.ID, "")
			if err != nil || len(items) != want {
				t.Fatalf("activities=%d want=%d err=%v", len(items), want, err)
			}
		})
	}
}

func TestWorkerThreadChecksAttemptAtWrite(t *testing.T) {
	s, handler, first, task := workerRunReadFixture(t)
	ctx, closeReads := beginMetadataOutputReads(t.Context())
	defer closeReads()
	appendProgress := s.agentRunActivityAppender(ctx, first)
	// Keep the accepted attempt while the same worker claims the retry.
	current := reclaimWorkerLoop(t, s.store, first)
	if err := appendProgress(domain.AgentActivity{Type: "action", Body: "Earlier call"}); !errors.Is(err, store.ErrAgentRunLeaseLost) {
		t.Errorf("late connector progress: %v", err)
	}
	path := "/internal/agent-runtime/runs/" + first.ID
	caller := agentRuntimeCaller{worker: first.LeaseOwner}
	late := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path+"/complete" {
			s.completeAgentRun(w, r, caller, first)
			return
		}
		r, closeReads := beginRequestResourceReads(r)
		defer closeReads()
		var checks, writes int
		ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
			if strings.HasPrefix(q, "SELECT 1 FROM agent_runs WHERE id=") {
				checks++
			}
			if strings.HasPrefix(q, "UPDATE application_agent_tasks") || strings.HasPrefix(q, "UPDATE agent_runs") {
				writes++
			}
		})
		s.postAgentRunActivity(w, r.WithContext(ctx), caller, first)
		if checks != 1 || writes != 0 {
			t.Errorf("late activity: claim checks=%d writes=%d", checks, writes)
		}
	})
	for _, kind := range []string{"output", "response"} {
		call := runtimeCall{method: "POST", path: path + "/activities", body: map[string]string{"type": kind, "activityId": "1:1:" + kind, "body": "Earlier attempt"}}
		if status, body, _ := runtimeDo(t, late, call); status != http.StatusConflict || !strings.Contains(string(body), "does not hold the run") {
			t.Errorf("late %s status=%d", kind, status)
		}
	}
	if status, _, _ := runtimeDo(t, late, runtimeCall{method: "POST", path: path + "/complete", body: map[string]string{"status": "done"}}); status != http.StatusConflict {
		t.Errorf("late completion status=%d", status)
	}
	saved, err := s.store.AgentTask(ctx, task.WorkspaceKey, task.ID)
	if err != nil || saved.Version != task.Version || saved.Status != task.Status {
		t.Fatalf("session version=%d status=%s err=%v", saved.Version, saved.Status, err)
	}
	runtimeJSON[map[string]any](t, handler, runtimeCall{method: "POST", path: path + "/activities", worker: current.LeaseOwner,
		headers: map[string]string{"Flow-Run-Attempt": strconv.Itoa(current.Attempts)}, body: map[string]string{"type": "output", "body": "Current attempt"}}, http.StatusOK)
	saved, err = s.store.AgentTask(ctx, task.WorkspaceKey, task.ID)
	if err != nil || saved.Version != task.Version+1 {
		t.Fatalf("current session version=%d err=%v", saved.Version, err)
	}
	if _, err := s.store.ArchiveAgentTask(ctx, task.WorkspaceKey, task.ID, task.CreatorID); err != nil {
		t.Fatal(err)
	}
	runtimeJSON[map[string]any](t, handler, runtimeCall{method: "POST", path: path + "/activities", worker: current.LeaseOwner,
		headers: map[string]string{"Flow-Run-Attempt": strconv.Itoa(current.Attempts)}, body: map[string]string{"type": "output", "body": "After archive"}}, http.StatusConflict)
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

func TestAgentRunRequeueKeepsNewToken(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		first, old := startWorkerTestRun(t, h.s, h.handler, store.AgentRunInput{
			WorkspaceKey: data.Workspace.URLKey, SessionID: idgen.New("chat-"), Kind: store.AgentRunKindChat,
		}, agentRunPrincipal{Mode: agentRunModeUser, UserID: data.Viewer.ID})
		now := time.UnixMilli(first.LeaseUntil + 1)
		var fresh string
		// Claim as soon as the retry commits, before the releasing server resumes.
		defer repo.SetObservedCommitAnswerForTesting(func() error {
			retry := claimWorkerRetry(t, repo, first, now)
			var err error
			fresh, _, err = h.s.mintAgentRunToken(ctx, retry)
			return err
		})()
		_, _, err := repo.ReleaseExpiredAgentRuns(store.WithSQLStatementObserver(ctx, func(string) {}), now, 2)
		if err != nil || fresh == "" {
			t.Fatalf("requeue and claim: %v", err)
		}
		if _, err := h.s.authenticateAgentRunToken(ctx, old); !errors.Is(err, store.ErrAgentRunTokenInvalid) {
			t.Errorf("previous attempt token: %v", err)
		}
		if _, err := h.s.authenticateAgentRunToken(ctx, fresh); err != nil {
			t.Errorf("new attempt token: %v", err)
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
