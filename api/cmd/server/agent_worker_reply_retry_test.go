package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func boundedWorkerReply(t *testing.T, h workerLoopHarness, key, owner string) (*server, store.AgentRun, workerChatRunInfo) {
	t.Helper()
	repo := h.s.store
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	claim := claimedWorkerChat(t, h, key, owner)
	run, err := repo.AgentRun(t.Context(), claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	info, ok := workerChatInfo(run)
	if !ok {
		t.Fatal("missing worker reply")
	}
	if err := view.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	return &server{store: view}, run, info
}

func postWorkerAnswer(t *testing.T, s *server, run store.AgentRun, info workerChatRunInfo, complete bool, want int) {
	t.Helper()
	var body any = workerChatActivity{Seq: 1, ActivityID: "end", Type: "response", Body: "Ready."}
	path := "/activities"
	if complete {
		path, body = "/complete", map[string]string{"status": "done"}
	}
	code, data, header := runtimeDo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if complete {
			s.completeAgentRun(w, r, agentRuntimeCaller{worker: run.LeaseOwner}, run)
		} else {
			s.postWorkerChatActivity(w, r, run, info)
		}
	}), runtimeCall{method: http.MethodPost, path: path, body: body})
	if code != want || code == 503 && header.Get("Retry-After") == "" {
		t.Fatalf("%s returned %d, want %d with retry advice on refusal: %s", path, code, want, data)
	}
}

func TestWorkerChatReadRefusals(t *testing.T) {
	for _, cause := range []error{store.ErrMetadataWorkBudget, store.ErrMetadataPageBudget, store.ErrTransactionWriteBudget, store.ErrDatabaseWriteBusy, store.ErrDatabaseUnavailable, store.ErrResourceAccessChanged, store.ErrAccessChanged, store.ErrAccessPolicyMoved} {
		w := httptest.NewRecorder()
		if !writeWorkerChatUnavailable(w, fmt.Errorf("read: %w", cause)) || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%v: %d %v", cause, w.Code, w.Header())
		}
	}
	for _, err := range []error{errAgentLiveSkip, store.ErrAuthForbidden} {
		if writeWorkerChatUnavailable(httptest.NewRecorder(), err) {
			t.Errorf("retrying %v", err)
		}
	}
}

func TestWorkerChatCardWithoutFinalText(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		change := domain.AgentChange{Action: "created", EntityType: "issue", EntityID: "saved", Undoable: true}
		seq, err := repo.AppendAgentRunChange(ctx, run, "save_issue", nil, change)
		if err != nil {
			t.Fatal(err)
		}
		h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "action.result", "callId": "save",
			"content": map[string]string{"action": "save_issue", "result": "saved"}, "change": newAgentRunChangeRef(run.ID, seq, change)}, http.StatusOK)
		result := h.call(t, run, "/complete", map[string]string{"status": "done"}, http.StatusOK)
		if result["status"] != store.AgentRunDone {
			t.Errorf("card-only run status=%v", result["status"])
		}
		read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		msg := lastAgentMessage(read.Session)
		if msg.Content != "" || msg.Outcome == nil || msg.Outcome.Status != agentOutcomeCompleted || msg.Outcome.Reason != agentReasonNoReplyText || len(agentChangeParts(msg)) != 1 {
			t.Fatalf("card-only reply outcome=%+v changes=%d", msg.Outcome, len(agentChangeParts(msg)))
		}
	}
}

func TestWorkerChatAnsweredElicitationWithoutText(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
		reply, err := s.workerChatReplyFor(ctx, run, info)
		if err != nil {
			t.Fatal(err)
		}
		if ended, err := reply.update(ctx, false, func(d *workerChatDraft) {
			d.foldNarration()
			d.changed = true
		}); err != nil || ended {
			t.Fatal("prepare reply", err)
		}
		part := domain.AgentMessagePart{ID: "question", Type: "elicitation", Status: "completed", Elicitation: &domain.AgentElicitation{ID: "question", Action: "accept"}}
		s.workerChatElicitationPart(ctx, run, part, "elicitation.resolved")
		postWorkerAnswer(t, s, run, info, true, http.StatusOK)
		current, err := repo.AgentRun(ctx, run.ID)
		if err != nil || current.Status != store.AgentRunDone {
			t.Errorf("run status=%s err=%v", current.Status, err)
		}
		read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		msg := lastAgentMessage(read.Session)
		if msg.Outcome == nil || msg.Outcome.Status != agentOutcomeCompleted || len(msg.Parts) != 2 || msg.Parts[1].Elicitation == nil {
			t.Fatalf("answered question outcome=%+v parts=%d", msg.Outcome, len(msg.Parts))
		}
	}
}

func TestWorkerChatMissingFinalResponse(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
		// The text before the call is narration. The reply still needs its answer.
		reply, err := s.workerChatReplyFor(ctx, run, info)
		if err != nil {
			t.Fatal(err)
		}
		if ended, err := reply.update(ctx, false, func(d *workerChatDraft) {
			d.foldNarration()
			d.changed = true
		}); err != nil || ended {
			t.Fatal("prepare reply", err)
		}
		restore := s.store.SetMetadataWorkLimitForTesting(1)
		defer restore()
		for range 4 {
			postWorkerAnswer(t, s, run, info, false, http.StatusServiceUnavailable)
		}
		restore()
		postWorkerAnswer(t, s, run, info, true, http.StatusOK)
		current, err := repo.AgentRun(ctx, run.ID)
		if err != nil || current.Status != store.AgentRunFailed {
			t.Errorf("run status=%s err=%v", current.Status, err)
		}
		read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		msg := lastAgentMessage(read.Session)
		if msg.Status != "" || msg.Outcome == nil || msg.Outcome.Status != agentOutcomeFailed || len(msg.Parts) != 2 ||
			msg.Parts[0].Text != "Hello" || msg.Parts[1].Type != "error" || msg.Parts[1].Text == "" {
			t.Fatalf("reply status=%s outcome=%+v parts=%+v", msg.Status, msg.Outcome, msg.Parts)
		}
	}
}

func TestWorkerChatStopDuringResponseResolution(t *testing.T) {
	db, h, data := workerReadDatabase(t)
	ctx, owner := t.Context(), data.Viewer.ID
	for _, repeated := range []bool{false, true} {
		s, run, info := boundedWorkerReply(t, h, db.key, owner)
		if repeated {
			// Replay the answer already stored for this sequence.
			raw := []byte(`{"type":"response","end":"complete","answer":"Ready."}`)
			if fresh, err := db.repo.SaveAgentRunActivity(ctx, run, run.Attempts, 1, raw); err != nil || !fresh {
				t.Fatal("save response", fresh, err)
			}
		}
		// Admission read the active attempt. Stop commits before resolve reads it again.
		if stopped, err := db.repo.CancelAgentRun(ctx, run.ID); err != nil || !stopped.CancelRequested || run.CancelRequested {
			t.Fatal("stop", err)
		}
		events, unsubscribe := workerChatSubscribe(info.MessageID)
		defer unsubscribe()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.postWorkerChatActivity(w, r, run, info)
		})
		post := runtimeCall{method: http.MethodPost, path: "/activities", body: workerChatActivity{Seq: 1, Type: "response", Body: "Ready."}}
		for range 2 {
			if result := runtimeJSON[map[string]any](t, handler, post, http.StatusOK); result["settled"] != true {
				t.Fatalf("repeated=%t: expected the final post to settle the reply", repeated)
			}
		}
		read, err := db.repo.ReadAgentConversation(ctx, db.key, owner, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		msg := lastAgentMessage(read.Session)
		read.Close()
		if msg.Status != "" || msg.Outcome == nil || msg.Outcome.Status != agentOutcomeCanceled || msg.Content != "Hello" {
			t.Fatalf("repeated=%t: status=%q outcome=%+v text=%q", repeated, msg.Status, msg.Outcome, msg.Content)
		}
		if len(events) != 1 || (<-events).Type != workerChatSettledEvent {
			t.Fatal("expected one settlement notification")
		}
		var completed int
		query := pinnedRequestRebind(db.config.Driver, "SELECT COUNT(*) FROM domain_events WHERE aggregate_id=? AND event_type='agent.message_completed'")
		if err := db.reader.QueryRowContext(ctx, query, run.SessionID).Scan(&completed); err != nil || completed != 1 {
			t.Fatalf("completion events=%d err=%v", completed, err)
		}
	}
}

func TestWorkerChatStopDuringCompletion(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		for _, kind := range []string{"response", "error", "no post"} {
			s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
			if kind != "no post" {
				raw, err := json.Marshal(workerChatStoredActivity{workerChatActivity: workerChatActivity{Seq: 2, Type: kind, Body: "Late."}, Answer: "Late."})
				if err != nil {
					t.Fatal(err)
				}
				if fresh, err := repo.SaveAgentRunActivity(ctx, run, run.Attempts, 2, raw); err != nil || !fresh {
					t.Fatal("save activity", fresh, err)
				}
			}
			// Completion has already read the claim, but the reply is still open.
			if stopped, err := repo.CancelAgentRun(ctx, run.ID); err != nil || !stopped.CancelRequested {
				t.Fatal("stop", err)
			}
			postWorkerAnswer(t, s, run, info, true, http.StatusOK)
			current, err := repo.AgentRun(ctx, run.ID)
			if err != nil || current.Status != store.AgentRunCanceled || current.Error != "" {
				t.Errorf("%s: run status=%s error=%q err=%v", kind, current.Status, current.Error, err)
			}
			read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
			if err != nil {
				t.Fatal(err)
			}
			msg := lastAgentMessage(read.Session)
			read.Close()
			if msg.Status != "" || msg.Outcome == nil || msg.Outcome.Status != agentOutcomeCanceled || msg.Content != "Hello" {
				t.Errorf("%s: status=%s outcome=%+v text=%q", kind, msg.Status, msg.Outcome, msg.Content)
			}
		}
	}
}

func TestWorkerChatGapAfterRunCommit(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		for _, outcome := range []string{"done", "stop", "stop with lost reply commit"} {
			t.Run(fmt.Sprintf("bounded=%t/%s", bounded, outcome), func(t *testing.T) {
				db, h, data := workerReadDatabase(t)
				ctx, owner := t.Context(), data.Viewer.ID
				s, run, info := boundedWorkerReply(t, h, db.key, owner)
				// Run the timer callback explicitly after the run commits.
				<-s.backgroundWork().stop()
				delayed, err := s.workerChatReplyFor(ctx, run, info)
				if err != nil {
					t.Fatal(err)
				}
				save := func(seq int64, raw string) {
					t.Helper()
					if fresh, err := db.repo.SaveAgentRunActivity(ctx, run, run.Attempts, seq, []byte(raw)); err != nil || !fresh {
						t.Fatalf("post %d: fresh=%t err=%v", seq, fresh, err)
					}
				}
				save(1, `{"type":"action.result","callId":"lookup","content":{"action":"get_issue","result":"found"}}`)
				save(2, `{"type":"text.delta","body":"In progress."}`)
				save(4, `{"type":"response","end":"complete","answer":"Ready."}`)
				var statements, runReads atomic.Int64
				counted := store.WithSQLStatementObserver(ctx, func(q string) {
					statements.Add(1)
					if strings.Contains(q, "FROM agent_runs ") {
						runReads.Add(1)
					}
				})
				update := func(event string) (finished bool, err error) {
					if bounded {
						return delayed.update(counted, false, nil)
					}
					// Exercise the same save on the legacy session writer.
					err = s.store.WithColdMetadataMutation(counted, "server/agent_stream.go:resolveAgentApproval", db.key, event, nil, func(ctx context.Context, facade *store.SQLiteStore) error {
						local := *delayed
						local.s = &server{store: facade}
						<-local.s.backgroundWork().stop()
						var saveErr error
						finished, saveErr = local.update(ctx, false, nil)
						return saveErr
					})
					return finished, err
				}
				if finished, err := update("agent.message_updated"); err != nil || finished {
					t.Fatalf("streaming save: finished=%t err=%v", finished, err)
				}
				t.Logf("streaming save: %d statements, %d run reads", statements.Load(), runReads.Load())
				if statements.Load() == 0 || runReads.Load() != 0 {
					t.Fatal("expected a streaming save without a run lookup")
				}
				result := store.AgentRunResult{Attempt: run.Attempts, Status: store.AgentRunDone}
				reply, err := s.workerChatReplyForResult(ctx, run, info, &result)
				if err != nil || reply == nil || result.Status != store.AgentRunDone {
					t.Fatalf("completion preview: %s %v", result.Status, err)
				}
				result.ChatReplyOpen = true
				wantRun, wantReply, wantText := store.AgentRunDone, agentOutcomeCompleted, "Ready."
				if outcome != "done" {
					wantRun, wantReply, wantText = store.AgentRunCanceled, agentOutcomeCanceled, "In progress."
					if stopped, err := db.repo.CancelAgentRun(ctx, run.ID); err != nil || !stopped.CancelRequested {
						t.Fatal("stop", err)
					}
				}
				metadataReloadSourceExec(t, db, "UPDATE agent_run_activities SET created_at=1 WHERE run_id=? AND seq=4", run.ID)
				var fired atomic.Bool
				db.repo.PauseAfterCommitForTesting(t, func(tx *sql.Tx) (bool, error) {
					var status string
					err := tx.QueryRowContext(ctx, pinnedRequestRebind(db.config.Driver, "SELECT status FROM agent_runs WHERE id=?"), run.ID).Scan(&status)
					return status == wantRun, err
				}, func() {
					fired.Store(true)
					finished, err := update("agent.message_completed")
					if outcome == "done" && (!finished || err != nil) {
						t.Errorf("delayed save: finished=%t err=%v", finished, err)
					}
					if outcome != "done" && (finished || !errors.Is(err, sql.ErrNoRows)) {
						t.Errorf("expected settlement to own the canceled reply: finished=%t err=%v", finished, err)
					}
				})
				current, err := db.repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, result, time.Now())
				if err != nil || current.Status != wantRun || !fired.Load() {
					t.Fatalf("run=%s callback=%t err=%v", current.Status, fired.Load(), err)
				}
				reply.run = current
				if outcome == "stop with lost reply commit" {
					t.Run("commit", func(t *testing.T) {
						var lost atomic.Bool
						db.repo.SetWriteCommitForTesting(t, true, nil, func(tx *sql.Tx) error {
							lost.Store(true)
							return loseUploadReply(tx)
						}, false)
						if reply.settle(ctx, current.Status, "") || !lost.Load() {
							t.Fatal("expected an unconfirmed reply commit")
						}
					})
				} else {
					reply.settle(ctx, current.Status, "")
				}
				readReply := func() domain.AgentMessage {
					t.Helper()
					read, err := db.repo.ReadAgentConversation(ctx, db.key, owner, run.SessionID, true)
					if err != nil {
						t.Fatal(err)
					}
					defer read.Close()
					return lastAgentMessage(read.Session)
				}
				msg := readReply()
				if msg.Status != "" || msg.Outcome == nil || msg.Outcome.Status != wantReply || msg.Content != wantText {
					t.Fatalf("reply status=%q outcome=%+v text=%q", msg.Status, msg.Outcome, msg.Content)
				}
				if len(msg.Parts) < 2 || msg.Parts[1].ToolCall == nil || msg.Parts[1].ToolCall.Status != "completed" || string(msg.Parts[1].ToolCall.Result) != `"found"` {
					t.Fatal("missing completed tool result")
				}
				if runReads.Load() != 1 {
					t.Errorf("delayed terminal save read the run %d times", runReads.Load())
				}
				postWorkerAnswer(t, s, run, info, true, http.StatusConflict)
				reply.settle(ctx, current.Status, "")
				after, err := db.repo.AgentRun(ctx, run.ID)
				if err != nil || !reflect.DeepEqual(after, current) || !reflect.DeepEqual(msg, readReply()) {
					t.Fatalf("retry changed the run or reply: %v", err)
				}
				var events int
				query := pinnedRequestRebind(db.config.Driver, "SELECT COUNT(*) FROM domain_events WHERE aggregate_id=? AND event_type='agent.message_completed'")
				if err := db.reader.QueryRowContext(ctx, query, run.SessionID).Scan(&events); err != nil || events != 1 {
					t.Fatalf("completion events=%d err=%v", events, err)
				}
			})
		}
	}
}

func TestWorkerChatTerminalSaveChecksAttempt(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
		reply, err := s.workerChatReplyFor(t.Context(), run, info)
		if err != nil {
			t.Fatal(err)
		}
		reclaimWorkerLoop(t, repo, run)
		_, err = reply.update(t.Context(), true, func(d *workerChatDraft) { d.complete("Ready.", 1) })
		if !errors.Is(err, sql.ErrNoRows) || !s.workerChatStoredReplyStreaming(t.Context(), run.WorkspaceKey, run.SessionID, data.Viewer.ID, info.MessageID) {
			t.Fatalf("expected the new attempt to retain the open reply: %v", err)
		}
	}
}

func TestWorkerChatStopBeforeResponseRetry(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		for _, seq := range []int64{1, 2} {
			s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
			<-s.backgroundWork().stop()
			// With a missing delta the final post is applied at completion.
			post := func(want int) {
				t.Helper()
				input := workerChatActivity{Seq: seq, ActivityID: "end", Type: "response", Body: "Ready."}
				status, _, _ := runtimeDo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					s.postWorkerChatActivity(w, r, run, info)
				}), runtimeCall{method: http.MethodPost, path: "/activities", body: input})
				if status != want {
					t.Fatalf("post %d: status=%d want=%d", seq, status, want)
				}
			}
			restore := s.store.SetMetadataWorkLimitForTesting(1)
			post(http.StatusServiceUnavailable)
			restore()
			if current, err := repo.CancelAgentRun(ctx, run.ID); err != nil || !current.CancelRequested {
				t.Fatal("stop", err)
			}
			post(http.StatusOK)
			postWorkerAnswer(t, s, run, info, true, http.StatusOK)
			current, err := repo.AgentRun(ctx, run.ID)
			if err != nil || current.Status != store.AgentRunCanceled {
				t.Errorf("post %d: run status=%s err=%v", seq, current.Status, err)
			}
			read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
			if err != nil {
				t.Fatal(err)
			}
			msg := lastAgentMessage(read.Session)
			if msg.Status != "" || msg.Outcome == nil || msg.Outcome.Status != agentOutcomeCanceled || msg.Content != "Hello" {
				t.Errorf("post %d: reply status=%s outcome=%+v text=%q", seq, msg.Status, msg.Outcome, msg.Content)
			}
			read.Close()
		}
	}
}

func TestWorkerChatReplyReadRetries(t *testing.T) {
	for _, complete := range []bool{false, true} {
		for _, refusals := range []int{1, 3} {
			t.Run(fmt.Sprintf("complete=%t/refusals=%d", complete, refusals), func(t *testing.T) {
				repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
				h, data := workerRunFixture(t, repo)
				owner := data.Viewer.ID
				s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, owner)
				ctx := t.Context()
				if complete {
					// Completion must apply the durable response even if no draft update ran.
					raw, err := json.Marshal(workerChatStoredActivity{workerChatActivity: workerChatActivity{Seq: 1, ActivityID: "end", Type: "response", Body: "Ready."}, End: "complete", Answer: "Ready."})
					if err != nil {
						t.Fatal(err)
					}
					if fresh, err := repo.SaveAgentRunActivity(ctx, run, run.Attempts, 1, raw); err != nil || !fresh {
						t.Fatalf("save response: fresh=%t err=%v", fresh, err)
					}
				}
				reply, err := s.workerChatReplyFor(ctx, run, info)
				if err != nil {
					t.Fatal(err)
				}
				restore := s.store.SetMetadataWorkLimitForTesting(1)
				defer restore()
				if finished, err := reply.updateOnce(ctx, true, nil); finished || !errors.Is(err, store.ErrMetadataWorkBudget) {
					t.Fatalf("refused update finished=%t err=%v", finished, err)
				}
				for range refusals {
					postWorkerAnswer(t, s, run, info, complete, http.StatusServiceUnavailable)
					current, err := repo.AgentRun(ctx, run.ID)
					if err != nil || current.LeaseOwner != run.LeaseOwner || current.Status != run.Status {
						t.Fatalf("refusal changed the run: %s %v", current.Status, err)
					}
					if rows, err := repo.AgentRunActivities(ctx, run.ID, run.Attempts, 0); err != nil || len(rows) != 0 && !complete {
						t.Fatalf("activity count after refusal=%d err=%v", len(rows), err)
					}
				}
				restore()
				if !complete {
					for range 2 {
						postWorkerAnswer(t, s, run, info, false, 200)
					}
				}
				postWorkerAnswer(t, s, run, info, true, 200)
				if rows, err := repo.AgentRunActivities(ctx, run.ID, run.Attempts, 0); err != nil || len(rows) != 1 {
					t.Fatalf("response count=%d err=%v", len(rows), err)
				}
				checkWorkerChatAnswer(t, repo, run, owner, "Ready.")
			})
		}
	}
}

// Measure both reads with their independent output scopes. Run the deferred
// update explicitly so the timer cannot race the header counters.
func TestAgentSessionReplyCosts(t *testing.T) {
	useProductionAggregateLookups(t)
	var baseline [3]int64
	for _, n := range []int{30, 3000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			repo := openScaleServerTestStore(t, workerQueueConfig(t))
			h, data := workerRunFixture(t, repo)
			key, owner := data.Workspace.URLKey, data.Viewer.ID
			ctx := t.Context()
			// Claim while the scoped fixture still fits. Keep that reply
			// last when adding the unrelated chats, then reload the reader.
			s, run, info := boundedWorkerReply(t, h, key, owner)
			<-s.backgroundWork().stop()
			if err := repo.MutateWorkspace(store.WithColdWork(ctx, "reply fixture"), key, "test.seed", "", nil, func(d *domain.Bootstrap) error {
				if len(d.AgentSessions) != 1 || d.AgentSessions[0].ID != run.SessionID {
					return fmt.Errorf("expected one claimed session, got %d", len(d.AgentSessions))
				}
				d.AgentSessions = append(make([]domain.AgentSession, n-1, n), d.AgentSessions[0])
				for i := range n - 1 {
					d.AgentSessions[i] = domain.AgentSession{ID: fmt.Sprintf("agent_session_%04d", i), SlugID: fmt.Sprintf("chat-%d", i), UserID: owner}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.store.ReloadWorkspaceFromSQLForTesting(ctx, key); err != nil {
				t.Fatalf("reload %d sessions: %v", n, err)
			}
			reply, err := s.workerChatReplyFor(ctx, run, info)
			if err != nil {
				t.Fatal(err)
			}
			var counts [3]int64
			start := store.AgentSessionHeaderReadsForTesting.Load()
			post := func(activity workerChatActivity) {
				t.Helper()
				code, body, _ := runtimeDo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					s.postWorkerChatActivity(w, r, run, info)
				}), runtimeCall{method: http.MethodPost, path: "/activities", body: activity})
				if code != 200 {
					t.Fatalf("post %d: %s", code, body)
				}
			}
			post(workerChatActivity{Seq: 1, Type: "text.delta", Body: " part"})
			counts[0] = store.AgentSessionHeaderReadsForTesting.Load() - start
			start += counts[0]
			if settled, err := reply.update(ctx, false, nil); err != nil || settled {
				t.Fatalf("save: settled=%t err=%v", settled, err)
			}
			counts[1] = store.AgentSessionHeaderReadsForTesting.Load() - start
			start += counts[1]
			post(workerChatActivity{Seq: 2, Type: "response", ActivityID: "end", Body: "Ready."})
			counts[2] = store.AgentSessionHeaderReadsForTesting.Load() - start
			checkWorkerChatAnswer(t, repo, run, owner, "Ready.")
			t.Logf("session headers: delta=%d update=%d response=%d", counts[0], counts[1], counts[2])
			if n == 30 {
				baseline = counts
			}
			if counts[0] == 0 || counts[1] == 0 || counts[2] == 0 || counts != baseline {
				t.Fatalf("headers %v, want %v", counts, baseline)
			}
		})
	}
}

func TestWorkerChatRecoveredPayload(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		for _, saved := range []bool{false, true} {
			run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
			if saved {
				h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "response", "activityId": "end", "body": "Ready."}, 200)
			}
			expiry := time.UnixMilli(run.LeaseUntil + 1)
			queued, _, err := repo.ReleaseExpiredAgentRuns(ctx, expiry, 2)
			if err != nil || len(queued) != 1 || queued[0].ID != run.ID {
				t.Fatalf("release: %d %v", len(queued), err)
			}
			if !h.s.recoverWorkerChatRun(ctx, queued[0], true) {
				t.Fatal("expected chat recovery")
			}
			claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}, Now: expiry})
			if err != nil || len(claims) != 1 || claims[0].ID != run.ID || claims[0].Attempts != 2 {
				t.Fatalf("reclaim: %d %v", len(claims), err)
			}
			call := runtimeCall{method: http.MethodGet, path: "/internal/agent-runtime/runs/" + run.ID + "/payload", worker: run.LeaseOwner}
			payload := runtimeJSON[struct {
				Settled bool `json:"settled"`
			}](t, h.handler, call, 200)
			if payload.Settled != saved {
				t.Fatalf("saved=%t settled=%t", saved, payload.Settled)
			}
			if !saved {
				h.call(t, claims[0], "/activities", map[string]any{"seq": 1, "type": "response", "activityId": "end", "body": "Ready."}, 200)
			}
			h.call(t, claims[0], "/complete", map[string]string{"status": "done"}, 200)
			checkWorkerChatAnswer(t, repo, run, data.Viewer.ID, "Ready.")
			if saved {
				if rows, err := repo.AgentRunActivities(ctx, run.ID, 2, 0); err != nil || len(rows) != 0 {
					t.Fatalf("repeated activities=%d err=%v", len(rows), err)
				}
			}
		}
	}
}

func TestWorkerChatDelayedReadRetries(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
		reply, err := s.workerChatReplyFor(t.Context(), run, info)
		if err != nil {
			t.Fatal(err)
		}
		restore := s.store.SetMetadataWorkLimitForTesting(1)
		defer restore()
		synctest.Test(t, func(t *testing.T) {
			// Keep shutdown and the timers on the same clock.
			local := &server{}
			bg := local.backgroundWork()
			defer func() { <-bg.stop() }()
			local.store = s.store
			reply.s = local
			if done, err := reply.update(t.Context(), false, nil); done || !errors.Is(err, store.ErrMetadataWorkBudget) {
				t.Fatalf("update done=%t err=%v", done, err)
			}
			key := info.MessageID + "\x00save"
			for i, delay := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
				synctest.Wait()
				if _, ok := workerChatLater.Load(key); !ok {
					t.Fatalf("retry %d missing", i+1)
				}
				// A firing timer removes its entry before scheduling the next one.
				workerChatLater.Store(key, i)
				time.Sleep(delay - time.Nanosecond)
				synctest.Wait()
				if marker, _ := workerChatLater.Load(key); marker != i {
					t.Fatalf("retry %d before %s", i+1, delay)
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if marker, _ := workerChatLater.Load(key); marker == i {
					t.Fatalf("retry %d after %s", i+1, delay)
				}
			}
			if _, scheduled := workerChatLater.Load(key); scheduled {
				t.Fatal("retry still scheduled after three refusals")
			}
		})
		restore()
		postWorkerAnswer(t, s, run, info, false, 200)
		postWorkerAnswer(t, s, run, info, true, 200)
		checkWorkerChatAnswer(t, repo, run, data.Viewer.ID, "Ready.")
	}
}

func TestWorkerChatClaimFinishesSavedAnswer(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		for _, saved := range []bool{true, false} {
			run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
			payload := runtimeJSON[map[string]any](t, h.handler, runtimeCall{
				method: http.MethodGet, path: "/internal/agent-runtime/runs/" + run.ID + "/payload", worker: run.LeaseOwner,
			}, 200)
			if payload["settled"] != false {
				t.Fatal("expected an explicit open reply in the chat payload")
			}
			response := map[string]any{"seq": 1, "type": "response", "activityId": "end", "body": "Ready."}
			if saved {
				h.call(t, run, "/activities", response, 200)
			}
			if _, err := repo.HeartbeatAgentRun(ctx, run.ID, run.LeaseOwner, time.Minute, time.Now().Add(-2*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if queued, interrupted := h.s.reconcileAgentRuns(ctx, time.Now()); queued != 1 || interrupted != 0 {
				t.Fatalf("recovery queued=%d interrupted=%d", queued, interrupted)
			}
			claim := runtimeJSON[struct {
				Runs []store.AgentRun `json:"runs"`
			}](t, h.handler, runtimeCall{method: http.MethodPost, path: "/internal/agent-runtime/claim", worker: run.LeaseOwner,
				body: map[string]any{"free": map[string]int{"chat": 1}}}, 200)
			if saved {
				if len(claim.Runs) != 0 {
					t.Fatal("expected the server to finish the saved reply")
				}
			} else {
				if len(claim.Runs) != 1 || claim.Runs[0].ID != run.ID || claim.Runs[0].Attempts != 2 {
					t.Fatal("expected a second attempt for the open reply")
				}
				h.call(t, claim.Runs[0], "/activities", response, 200)
				h.call(t, claim.Runs[0], "/complete", map[string]string{"status": "done"}, 200)
			}
			finished, err := repo.AgentRun(ctx, run.ID)
			if err != nil || finished.Status != store.AgentRunDone || finished.LeaseOwner != "" || finished.FinishedAt == 0 {
				t.Fatalf("finished status=%s owner=%q err=%v", finished.Status, finished.LeaseOwner, err)
			}
			checkWorkerChatAnswer(t, repo, run, data.Viewer.ID, "Ready.")
			count := 0
			err = repo.StreamMetadataRecords(ctx, run.WorkspaceKey, "agentActivities", func(_ store.RecordKey, reader io.Reader) error {
				var activity domain.AgentActivity
				if err := json.NewDecoder(reader).Decode(&activity); err != nil {
					return err
				}
				if activity.SessionID == run.SessionID {
					count++
					if activity.Type != "response" || activity.Metadata["runId"] != run.ID {
						t.Errorf("unexpected activity %s", activity.Type)
					}
				}
				return nil
			})
			if err != nil || count != 1 {
				t.Fatalf("reply activities=%d err=%v", count, err)
			}
		}
	}
}
