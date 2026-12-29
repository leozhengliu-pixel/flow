package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestWorkerTokenStorageFailure(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		claim := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		run, err := repo.AgentRun(t.Context(), claim.ID)
		if err != nil {
			t.Fatal(err)
		}
		ctx := refuseWorkerRead(t, "INSERT INTO agent_run_tokens", "")
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/token", nil)
		w := httptest.NewRecorder()
		h.s.createAgentRunToken(w, request, agentRuntimeCaller{worker: run.LeaseOwner}, run)
		if w.Code < 500 || w.Code >= 600 {
			t.Fatalf("token storage failure returned %d", w.Code)
		}
		h.call(t, run, "/complete", map[string]string{"status": "failed", "error": "Could not start."}, http.StatusOK)
		ended, err := repo.AgentRun(t.Context(), run.ID)
		if err != nil || ended.Status != store.AgentRunFailed {
			t.Fatalf("run status=%s err=%v", ended.Status, err)
		}
	}
}

func TestWorkerChatRetryAfterResetReadFailure(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		owner := data.Viewer.ID
		first := claimedWorkerChat(t, h, data.Workspace.URLKey, owner)
		save := func(claim store.AgentRun, body string) {
			t.Helper()
			run, err := repo.AgentRun(ctx, claim.ID)
			if err != nil {
				t.Fatal(err)
			}
			info, ok := workerChatInfo(run)
			if !ok {
				t.Fatal("missing reply")
			}
			reply, err := h.s.workerChatReplyFor(ctx, run, info)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(workerChatStoredActivity{workerChatActivity: workerChatActivity{Type: "text.delta", Seq: 1, Body: body}})
			if err != nil {
				t.Fatal(err)
			}
			if fresh, err := repo.SaveAgentRunActivity(ctx, run, run.Attempts, 1, raw); err != nil || !fresh {
				t.Fatal("save delta", err)
			}
			for range 2 {
				if _, err := reply.update(ctx, false, nil); err != nil {
					t.Fatal(err)
				}
			}
		}
		save(first, " partial")
		partial, err := repo.ReadAgentConversation(ctx, first.WorkspaceKey, owner, first.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		saved := lastAgentMessage(partial.Session)
		hasPartial := len(saved.Parts) == 1 && strings.HasSuffix(saved.Parts[0].Text, "partial") && saved.WorkerCursor != nil && saved.WorkerCursor.Attempt == 1 && saved.WorkerCursor.Seq == 1
		partial.Close()
		if !hasPartial {
			t.Fatal("expected the first attempt's saved text")
		}
		expiry := time.UnixMilli(first.LeaseUntil + 1)
		requeued, _, err := repo.ReleaseExpiredAgentRuns(ctx, expiry, 2)
		if err != nil || len(requeued) != 1 || requeued[0].ID != first.ID {
			t.Fatal("release", err)
		}
		fault := refuseQuery(ctx, ".AgentRunActivities")
		if !h.s.recoverWorkerChatRun(fault, requeued[0], true) || !fault.fired.Load() {
			t.Fatal("expected refused reset")
		}
		claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: "w2", Free: map[int]int{first.Priority: 1}, Now: expiry})
		if err != nil || len(claims) != 1 || claims[0].ID != first.ID || claims[0].Attempts != 2 {
			t.Fatal("reclaim", err)
		}
		save(claims[0], "Fresh")
		read, err := repo.ReadAgentConversation(ctx, first.WorkspaceKey, owner, first.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		message := lastAgentMessage(read.Session)
		if len(message.Parts) != 1 || message.Parts[0].Text != "Fresh" || message.WorkerCursor == nil || message.WorkerCursor.Attempt != 2 || message.WorkerCursor.Seq != 1 {
			t.Fatal("expected only the second attempt's text")
		}
	}
}

func TestWorkerChatStopRetriesRunRead(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		ctx := context.WithValue(t.Context(), authUserContextKey{}, data.Viewer)
		cancels := 0
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "UPDATE agent_runs SET") && strings.Contains(query, "cancel_requested=CASE") {
				cancels++
			}
		})
		stop := func(ctx context.Context) int {
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agent/sessions/"+run.SessionID+"/stop", nil)
			r.SetPathValue("id", run.SessionID)
			r.Header.Set("X-Workspace-Key", run.WorkspaceKey)
			w := httptest.NewRecorder()
			h.s.stopAgentSession(w, r)
			return w.Code
		}
		fault := refuseQuery(ctx, ".SessionAgentRuns")
		if status := stop(fault); status != 503 || !fault.fired.Load() || cancels != 0 {
			t.Fatalf("stop with refused run lookup returned %d, cancels %d", status, cancels)
		}
		if status := stop(ctx); status != 204 || cancels != 1 {
			t.Fatalf("stop retry returned %d, cancels %d", status, cancels)
		}
		if current, err := repo.AgentRun(t.Context(), run.ID); err != nil || !current.CancelRequested {
			t.Fatal("stop not recorded", err)
		}
	}
}

func TestWorkerChatStopWithUnreadablePayload(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key := data.Workspace.URLKey
		id := newWorkerChatRunID()
		session := domain.AgentSession{ID: "session-" + id, UserID: data.Viewer.ID, Messages: []domain.AgentMessage{{ID: "agent_message_" + id, Status: agentMessageStreaming}}}
		input := store.AgentRunInput{ID: id, WorkspaceKey: key, SessionID: session.ID, Kind: store.AgentRunKindChat, Payload: json.RawMessage(`{"chat":42}`)}
		if _, created, err := repo.EnqueueAgentRun(t.Context(), input); err != nil || !created {
			t.Fatal("enqueue", err)
		}
		input.ID = newWorkerChatRunID()
		if _, created, err := repo.EnqueueAgentRun(t.Context(), input); err != nil || !created {
			t.Fatal("enqueue other", err)
		}
		if stopped, err := h.s.stopWorkerChat(t.Context(), session, key, false); err != nil || !stopped {
			t.Fatal("stop", err)
		}
		if saved, err := repo.AgentRun(t.Context(), id); err != nil || saved.Status != store.AgentRunCanceled {
			t.Fatal("expected canceled run", err)
		}
		if other, err := repo.AgentRun(t.Context(), input.ID); err != nil || other.Status != store.AgentRunQueued {
			t.Fatal("expected unrelated run to stay queued", err)
		}
	}
}

func TestWorkerCompletionRetriesShortReply(t *testing.T) {
	repo, objects := workerReplyBodyStore(t)
	h, data := workerRunFixture(t, repo)
	s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
	before := loadErrorsEventCount(t, repo, "agent.message_completed")
	objects.short.Store(true)
	postWorkerAnswer(t, s, run, info, true, 503)
	objects.short.Store(false)
	if objects.failedReads.Load() == 0 {
		t.Fatal("completion did not read the short object")
	}
	current, err := repo.AgentRun(t.Context(), run.ID)
	if err != nil || current.Status != run.Status || current.LeaseOwner != run.LeaseOwner || current.LeaseUntil != run.LeaseUntil {
		t.Fatal("completion changed the claim", err)
	}
	postWorkerAnswer(t, s, run, info, true, 200)
	postWorkerAnswer(t, s, run, info, true, 409)
	checkWorkerChatAnswer(t, repo, run, data.Viewer.ID, "Hello")
	if n := loadErrorsEventCount(t, repo, "agent.message_completed") - before; n != 1 {
		t.Fatalf("completed %d times", n)
	}
}

func TestWorkerCompletionUnreadableLastAttempt(t *testing.T) {
	repo, objects := workerReplyBodyStore(t)
	h, data := workerRunFixture(t, repo)
	for _, status := range []string{store.AgentRunFailed, store.AgentRunCanceled} {
		s, first, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
		reclaimWorkerLoop(t, repo, first)
		run, err := repo.AgentRun(t.Context(), first.ID)
		if err != nil || run.Attempts != agentRuntimeMaxAttempts {
			t.Fatal("expected the final attempt", err)
		}
		owned, closeReply := beginIndependentMetadataOutputReads(t.Context())
		message, streaming, err := s.workerChatStoredReply(owned, run.WorkspaceKey, run.SessionID, data.Viewer.ID, info.MessageID)
		offloaded := len(message.Parts) == 1 && message.Parts[0].Offloaded["text"].Key != ""
		closeReply()
		if err != nil || !streaming || !offloaded {
			t.Fatalf("%s: streaming %v, offloaded %v, error %v", status, streaming, offloaded, err)
		}
		complete := func(state string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", "/complete", strings.NewReader(`{"status":"`+state+`"}`))
			s.completeAgentRun(w, r, agentRuntimeCaller{worker: run.LeaseOwner}, run)
			return w
		}
		objects.unknown.Store(true)
		w := complete(store.AgentRunDone)
		objects.unknown.Store(false)
		if objects.failedReads.Swap(0) == 0 {
			t.Fatalf("%s: completion did not read the object", status)
		}
		checkSettingsFailure(t, w, 500, "The chat reply could not be read")
		run.Principal = nil
		if _, err := s.workerChatReplyFor(t.Context(), run, info); err != store.ErrAuthForbidden {
			t.Fatalf("%s: expected the missing principal to stop the reply read, got %v", status, err)
		}
		checkSettingsFailure(t, complete(store.AgentRunDone), 500, "The chat reply could not be read")
		w = complete(status)
		current, err := repo.AgentRun(t.Context(), run.ID)
		if w.Code != 200 || err != nil || current.Status != status {
			t.Fatalf("end as %s: HTTP %d, status %s, %v", status, w.Code, current.Status, err)
		}
	}
}

func TestWorkerAwaitingRetriesShortReply(t *testing.T) {
	for _, stage := range []string{"preflight", "settlement"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			repo, objects := workerReplyBodyStore(t)
			h, data := workerRunFixture(t, repo)
			key, owner := data.Workspace.URLKey, data.Viewer.ID
			s, run, info := boundedWorkerReply(t, h, key, owner)
			complete := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r := httptest.NewRequest("POST", "/complete", strings.NewReader(`{"status":"awaiting"}`))
				s.completeAgentRun(w, r, agentRuntimeCaller{worker: run.LeaseOwner}, run)
				return w
			}
			before := loadErrorsEventCount(t, repo, "agent.message_completed")
			objects.shortOn.Store(1)
			if stage == "settlement" {
				objects.shortOn.Store(2)
			}
			w := complete()
			if objects.failedReads.Load() != 1 {
				t.Fatal("expected one short object read")
			}
			current, err := repo.AgentRun(ctx, run.ID)
			personalCheck(t, err)
			if !s.workerChatStoredReplyStreaming(ctx, key, run.SessionID, owner, info.MessageID) {
				t.Fatal("expected an open reply until recovery")
			}
			wantSweep := 1
			if stage == "preflight" {
				if w.Code != 503 || w.Header().Get("Retry-After") == "" || current.Status != run.Status || current.LeaseOwner != run.LeaseOwner || current.LeaseUntil != run.LeaseUntil {
					t.Fatalf("expected a retry on the same claim, HTTP %d, status %s", w.Code, current.Status)
				}
				w = complete()
				wantSweep = 0
			} else if current.Status != store.AgentRunAwaiting {
				t.Fatalf("expected a suspended run, got %s", current.Status)
			}
			if w.Code != 200 {
				t.Fatalf("completion HTTP %d", w.Code)
			}
			now := time.Now().Add(agentApprovalTimeout + time.Minute)
			if n := s.sweepWorkerChatWorkspace(ctx, key, now); n != wantSweep {
				t.Fatalf("swept %d, want %d", n, wantSweep)
			}
			current, err = repo.AgentRun(ctx, run.ID)
			if err != nil || current.Status != store.AgentRunFailed {
				t.Fatalf("expected missing approval to end the run, got %s, %v", current.Status, err)
			}
			if n := s.sweepWorkerChatWorkspace(ctx, key, now); n != 0 || loadErrorsEventCount(t, repo, "agent.message_completed")-before != 1 {
				t.Fatal("expected one settlement")
			}
		})
	}
}

func TestWorkerCompletionMissingOwnerExpires(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		ctx := t.Context()
		for _, status := range []string{store.AgentRunDone, store.AgentRunAwaiting} {
			run := claimedWorkerChat(t, h, data.Workspace.URLKey, "missing-"+newWorkerChatRunID())
			run = reclaimWorkerLoop(t, repo, run)
			current, err := repo.AgentRun(ctx, run.ID)
			personalCheck(t, err)
			info, ok := workerChatInfo(current)
			if !ok || current.Attempts != agentRuntimeMaxAttempts {
				t.Fatal("expected a final chat attempt")
			}
			if _, err := h.s.workerChatReplyFor(ctx, current, info); err != sql.ErrNoRows {
				t.Fatal("expected an absent owner", err)
			}
			h.call(t, run, "/complete", map[string]string{"status": status}, 500)
			if _, interrupted := h.s.reconcileAgentRuns(ctx, time.UnixMilli(current.LeaseUntil+1)); interrupted != 1 {
				t.Fatalf("%s: expected final lease expiry", status)
			}
			ended, err := repo.AgentRun(ctx, run.ID)
			if err != nil || ended.Status != store.AgentRunInterrupted {
				t.Fatalf("%s: status %s, %v", status, ended.Status, err)
			}
		}
	}
}
