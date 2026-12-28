package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/objectstore"
	"flow/api/internal/store"
)

type workerReplyObjects struct {
	flatObjects
	refused     atomic.Bool
	missing     atomic.Bool
	corrupt     atomic.Bool
	short       atomic.Bool
	unknown     atomic.Bool
	failedReads atomic.Int32
	shortOn     atomic.Int32
}

func (o *workerReplyObjects) Open(ctx context.Context, key string) (io.ReadCloser, string, int64, error) {
	if o.unknown.Load() {
		o.failedReads.Add(1)
		return nil, "", 0, io.ErrUnexpectedEOF
	}
	if o.short.Load() || o.shortOn.Load() > 0 && o.shortOn.Add(-1) == 0 {
		o.failedReads.Add(1)
		return io.NopCloser(strings.NewReader("part")), "", 8, nil
	}
	if o.corrupt.Load() {
		return io.NopCloser(strings.NewReader("bad")), "", 3, nil
	}
	if o.missing.Load() {
		o.failedReads.Add(1)
		return nil, "", 0, fs.ErrNotExist
	}
	if o.refused.Load() {
		return nil, "", 0, store.ErrDatabaseUnavailable
	}
	return o.flatObjects.Open(ctx, key)
}

func workerReplyBodyStore(t *testing.T) (*store.SQLiteStore, *workerReplyObjects) {
	t.Helper()
	ctx := t.Context()
	local, err := objectstore.Open(ctx, objectstore.Config{Driver: "local", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	objects := &workerReplyObjects{flatObjects: flatObjects{local}}
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	config.ContentStore, config.ContentCacheBytes, config.AgentOffloadBytes = objects, 1, 4
	return openScaleServerTestStore(t, config), objects
}

func TestWorkerChatRetriesOffloadedDraft(t *testing.T) {
	ctx := t.Context()
	repo, objects := workerReplyBodyStore(t)
	h, data := workerRunFixture(t, repo)
	key, owner := data.Workspace.URLKey, data.Viewer.ID
	s, run, info := boundedWorkerReply(t, h, key, owner)
	reply, err := s.workerChatReplyFor(ctx, run, info)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(workerChatStoredActivity{workerChatActivity: workerChatActivity{Type: "text.delta", Seq: 1, Body: " world"}})
	if err != nil {
		t.Fatal(err)
	}
	if fresh, err := repo.SaveAgentRunActivity(ctx, run, run.Attempts, 1, raw); err != nil || !fresh {
		t.Fatal("save delta", fresh, err)
	}
	objects.refused.Store(true)
	_, err = reply.update(ctx, false, nil)
	objects.refused.Store(false)
	if !errors.Is(err, store.ErrDatabaseUnavailable) {
		t.Errorf("draft read returned %v", err)
	}
	read, err := repo.ReadAgentConversation(ctx, key, owner, run.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	before := lastAgentMessage(read.Session)
	if before.WorkerCursor != nil || len(before.Parts) != 1 || before.Parts[0].Text != "Hello" {
		t.Error("refused draft changed text or advanced the cursor")
	}
	read.Close()
	for range 2 {
		if _, err := reply.update(ctx, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !reply.settle(ctx, store.AgentRunDone, "") {
		t.Fatal("reply did not settle")
	}
	checkWorkerChatAnswer(t, repo, run, owner, "Hello world")
}

func refuseWorkerRead(t *testing.T, match, key string) context.Context {
	t.Helper()
	var reached atomic.Bool
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		if !reached.Load() {
			t.Errorf("did not reach %s %s", match, key)
		}
		cancel()
	})
	return store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if strings.Contains(query, match) && (key == "" || len(args) == 2 && args[1] == key) {
			reached.Store(true)
			cancel()
		}
	})
}

func TestWorkerLoopRetriesStateRead(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, claim := claimedWorkerLoop(t, repo)
		run, err := repo.AgentRun(ctx, claim.ID)
		if err != nil {
			t.Fatal(err)
		}
		info, ok := workerLoopInfo(run)
		if !ok {
			t.Fatal("missing loop info")
		}
		if err := repo.ReplaceAgentRunState(ctx, run, workerLoopStateKey, []byte(`{"output":"First","toolCalls":2}`)); err != nil {
			t.Fatal(err)
		}
		input := workerRunGuardRequest{Op: "model", ModelTurn: &workerLoopModelTurn{Text: "Second", Finished: true,
			Calls: []agentRunPromptToolCall{{ID: "step", Name: "list_teams", Arguments: "{}"}}}}
		refused := refuseWorkerRead(t, "FROM agent_run_states", workerLoopStateKey)
		if _, err := h.s.workerLoopModelGuard(refused, run, info, input); err == nil {
			t.Error("accepted turn without its saved state")
		}
		if state := h.s.workerLoopStateOf(ctx, run.ID); state.Output != "First" || state.ToolCalls != 2 {
			t.Error("refused turn changed the saved output or counters")
		}
		if _, err := h.s.workerLoopModelGuard(ctx, run, info, input); err != nil {
			t.Fatal(err)
		}
		if state := h.s.workerLoopStateOf(ctx, run.ID); state.Output != "First\n\nSecond" || state.ToolCalls != 2 {
			t.Fatal("retry did not append exactly one turn")
		}
	}
}

func TestWorkerLoopRetriesUnreadableFinish(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, run := claimedWorkerLoop(t, repo)
		const answer = "Report ready."
		if err := repo.ReplaceAgentRunState(ctx, run, workerLoopStateKey, []byte(`{"corrections":1}`)); err != nil {
			t.Fatal(err)
		}
		if got := h.guard(t, run, map[string]any{"op": "finish", "phase": "reply", "text": answer}); got.Reply != answer {
			t.Fatalf("finish: %+v", got)
		}
		saved, _, found, err := repo.AgentRunState(ctx, run.ID, workerLoopStateKey)
		if err != nil || !found {
			t.Fatal("finish state", err)
		}
		// End the read snapshot at the state query. The saved answer remains intact.
		ended, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Status: store.AgentRunDone, Attempt: run.Attempts}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		snapshot, closeRead, err := repo.BeginWorkspaceRead(workspaceFixtureContext(ctx), run.WorkspaceKey)
		if err != nil {
			t.Fatal(err)
		}
		closed := false
		snapshot = store.WithSQLStatementObserver(snapshot, func(q string) {
			if !closed && strings.Contains(q, "FROM agent_run_states") {
				closed = true
				closeRead()
			}
		})
		info, _ := workerLoopInfo(ended)
		h.s.finishWorkerLoopRun(snapshot, ended, info, ended.Status, "")
		if !closed {
			closeRead()
			t.Fatal("missed state read")
		}
		if current, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID); err != nil || current.Status != "running" || current.Output != answer {
			t.Fatalf("before recovery: status=%s output=%q err=%v", current.Status, current.Output, err)
		}
		if after, _, found, err := repo.AgentRunState(ctx, run.ID, workerLoopStateKey); err != nil || !found || string(after) != string(saved) {
			t.Fatal("state changed during refused read", err)
		}
		for range 2 {
			h.s.reconcileLoopRuns(ctx, false)
		}
		current, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID)
		if err != nil || current.Status != "completed" || current.Output != answer {
			t.Fatalf("after recovery: status=%s output=%q err=%v", current.Status, current.Output, err)
		}
		events, err := repo.LoopRunEvents(ctx, run.WorkspaceKey, run.SessionID, 0)
		finished := 0
		for _, event := range events {
			if event.Kind == "finished" {
				finished++
			}
		}
		if err != nil || finished != 1 {
			t.Fatalf("finish events=%d err=%v", finished, err)
		}
	}
}

func TestWorkerChatRetriesAnswerReads(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		claim := claimedWorkerChat(t, h, key, owner)
		run, err := repo.AgentRun(ctx, claim.ID)
		if err != nil {
			t.Fatal(err)
		}
		info, _ := workerChatInfo(run)
		reply, err := h.s.workerChatReplyFor(ctx, run, info)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ kind, query, key string }{
			{"error", "FROM agent_runs WHERE id=", ""},
			{"response", "FROM agent_runs WHERE id=", ""},
			{"response", "FROM agent_run_states", workerRunGuardKey},
			{"response", "FROM agent_run_tool_calls", ""},
			{"response", "FROM agent_run_states", workerChatBudgetKey},
		} {
			input := workerChatActivity{Type: tc.kind, Seq: 1, Body: "Ready."}
			if result, err := reply.resolve(refuseWorkerRead(t, tc.query, tc.key), input); err == nil {
				t.Errorf("%s %s: accepted %s as %s", tc.query, tc.key, tc.kind, result.End)
			}
			result, err := reply.resolve(ctx, input)
			if err != nil || tc.kind == "response" && result.Answer != input.Body || tc.kind == "error" && result.End != "fail" {
				t.Fatalf("retry %s: %s %q %v", tc.kind, result.End, result.Answer, err)
			}
		}
		for range 2 {
			postWorkerAnswer(t, h.s, run, info, false, 200)
		}
		if rows, err := repo.AgentRunActivities(ctx, run.ID, run.Attempts, 0); err != nil || len(rows) != 1 {
			t.Fatalf("answer count=%d err=%v", len(rows), err)
		}
		checkWorkerChatAnswer(t, repo, run, owner, "Ready.")
	}
}

func TestWorkerChatSweepRetriesRunAndLedger(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		run := claimedWorkerChat(t, h, key, owner)
		message := domain.AgentMessage{ID: "agent_message_" + run.ID, Status: agentMessageStreaming}
		now := time.Now().Add(2 * agentLiveStaleAfter)
		refused := refuseWorkerRead(t, "FROM agent_runs WHERE workspace_key=", "")
		if _, _, abandoned := h.s.workerChatReplyAbandoned(refused, key, run.SessionID, message, now); abandoned {
			t.Error("unreadable run declared abandoned")
		}
		if current, _, abandoned := h.s.workerChatReplyAbandoned(ctx, key, run.SessionID, message, now); abandoned || current.ID != run.ID {
			t.Fatal("live run not found on retry")
		}
		outcome := agentWriteOutcome{Tool: "save_issue", Target: "DEV-1", Status: agentWriteFailed, Reason: "Issue closed"}
		h.s.recordAgentRunWrite(ctx, run, outcome)
		if _, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Attempt: run.Attempts, Status: store.AgentRunDone}, time.Now()); err != nil {
			t.Fatal(err)
		}
		refused = refuseWorkerRead(t, "FROM agent_run_tool_calls", "")
		if n := h.s.sweepWorkerChatWorkspace(refused, key, now); n != 0 || !h.s.workerChatStoredReplyStreaming(ctx, key, run.SessionID, owner, message.ID) {
			t.Fatal("settled without a ledger")
		}
		for _, want := range []int{1, 0} {
			if n := h.s.sweepWorkerChatWorkspace(ctx, key, now); n != want {
				t.Fatalf("settled %d, want %d", n, want)
			}
		}
		ledger := &agentWriteLedger{outcomes: []agentWriteOutcome{outcome}}
		checkWorkerChatAnswer(t, repo, run, owner, ledger.report("Hello", false))
	}
}

func TestWorkerLoopRetriesRunLookup(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, key, loop := workerToolLoopFixture(t, repo)
		record := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC()}
		if _, err := h.s.queueLoopRunOnWorker(ctx, key, loop, loopTrigger{}, record, h.s.loopLimits()); err != nil {
			t.Fatal(err)
		}
		run, _, ok := h.s.workerLoopRunOf(ctx, key, record.ID)
		if !ok {
			t.Fatal("no queued run")
		}
		item := store.RunningLoopRun{Workspace: key, ID: record.ID, LeaseOwner: workerLoopLeaseOwner(run.ID)}
		if !h.s.workerLoopRunPending(refuseWorkerRead(t, "FROM agent_runs WHERE id=", ""), item) {
			t.Error("unreadable run released for interruption")
		}
		if !h.s.workerLoopRunPending(ctx, item) {
			t.Fatal("queued run not held on retry")
		}
		claimed := h.claim(t)
		if claimed.ID != run.ID {
			t.Fatal("claimed a different run")
		}
		h.call(t, claimed, "/complete", map[string]string{"status": "canceled"}, 200)
		if current, err := repo.LoopRun(ctx, key, record.ID); err != nil || current.Status != "cancelled" {
			t.Fatalf("loop status=%s err=%v", current.Status, err)
		}
	}
}

func TestWorkerThreadRetriesRunLookup(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		task := domain.AgentTask{ID: idgen.New("mention_"), WorkspaceKey: data.Workspace.URLKey, AppUserID: "agent", CreatorID: data.Viewer.ID, Status: "pending", Version: 1}
		if err := repo.CreateMentionTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		claim := func() {
			t.Helper()
			if ok, err := repo.ClaimApplicationTask(ctx, &task); !ok || err != nil {
				t.Fatal("claim task", ok, err)
			}
		}
		check := func(want int) {
			t.Helper()
			runs, err := repo.SessionAgentRuns(ctx, task.WorkspaceKey, task.ID, 2)
			if err != nil || len(runs) != want {
				t.Fatalf("runs=%d want=%d err=%v", len(runs), want, err)
			}
		}
		claim()
		h.s.deliverBuiltinTaskToWorker(refuseWorkerRead(t, "FROM agent_runs WHERE workspace_key=", ""), task, data)
		check(0)
		claim()
		h.s.deliverBuiltinTaskToWorker(ctx, task, data)
		check(1)
	}
}

func TestCodingAnchorRetriesDeliveryRead(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, id := data.Workspace.URLKey, idgen.New("session-")
		task := domain.AgentTask{ID: "task-" + id, WorkspaceKey: key, AppUserID: "agent", CreatorID: data.Viewer.ID, CodingSessionID: id, Status: "active"}
		session := domain.CodingSession{ID: id, WorkspaceKey: key, AgentSessionID: task.ID, CreatorID: task.CreatorID, Phase: domain.CodingPhaseRunning, CreatedAt: time.Now().UTC()}
		if _, created, err := repo.CreateCodingSession(ctx, session, task, ""); err != nil || !created {
			t.Fatal("create coding session", created, err)
		}
		task, err := repo.AgentTask(ctx, key, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if claimed, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !claimed {
			t.Fatal("claim anchor", claimed, err)
		}
		// An expired snapshot refuses the lookup and leaves the delivery lease intact.
		expired, closeRead, err := repo.BeginWorkspaceRead(workspaceFixtureContext(ctx), key)
		if err != nil {
			t.Fatal(err)
		}
		closeRead()
		checked, deferred := 0, 0
		for _, attempt := range []context.Context{expired, ctx} {
			h.s.deliverApplicationTask(store.WithSQLStatementObserver(attempt, func(q string) {
				switch {
				case strings.Contains(q, "FROM coding_sessions"):
					checked++
				case strings.Contains(q, "FROM application_installations"):
					t.Error("checked application delivery for a coding anchor")
				case strings.Contains(q, "UPDATE application_agent_tasks SET lease_until='',next_attempt="):
					deferred++
				}
			}), task)
		}
		current, err := repo.AgentTask(ctx, key, task.ID)
		if checked != 2 || deferred != 1 || err != nil || current.Status != "active" || current.Version != task.Version {
			t.Fatalf("checked=%d deferred=%d status=%s err=%v", checked, deferred, current.Status, err)
		}
	}
}

func TestWorkerChatResumeReplaysToolResult(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		const suffix = ":comment:1234567890abcdef"
		const saved = `{"content":[{"type":"text","text":"saved"}]}`
		key := "mcp:" + run.ID + suffix
		if err := repo.SaveAgentRunKey(ctx, run, key, []byte(saved)); err != nil {
			t.Fatal(err)
		}
		waiting, info := saveWorkerChatDecision(t, h, run, data.Viewer.ID, "approved")
		if !h.s.resumeWorkerChat(ctx, waiting, info) {
			t.Fatal("expected resume")
		}
		claims, err := repo.ClaimAgentRuns(ctx, store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}})
		if err != nil || len(claims) != 1 {
			t.Fatal("claim resume", err)
		}
		child := claims[0]
		if child.ID == run.ID || child.SessionID != run.SessionID {
			t.Fatal("missing continuation")
		}
		if fresh, err := repo.ClaimAgentRunKey(ctx, child, key); err != nil || fresh {
			t.Fatal("already saved call claimed again", err)
		}
		if raw, found, err := repo.AgentRunKey(ctx, child.ID, key); err != nil || !found || string(raw) != saved {
			t.Fatalf("replay %q, %v", raw, err)
		}
		token := h.call(t, child, "/token", map[string]any{}, 201)["token"].(string)
		for _, id := range []string{child.ID, run.ID} {
			got, err := peerTool(h.handler, token, "save_comment", map[string]any{"documentId": "doc", "body": "Comment"}, id+suffix)
			if err != nil || runToolText(got) != "saved" {
				t.Fatalf("replay on resume: %v %v", got, err)
			}
		}
		if fresh, err := repo.ClaimAgentRunKey(ctx, child, key+"2"); err != nil || !fresh {
			t.Fatal("different call unavailable", err)
		}
	}
}

func TestWorkerChatRetriesUndispatchedClaim(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		first := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		second := reclaimWorkerLoop(t, repo, first)
		refused := refuseWorkerRead(t, "FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions'", "")
		if got := h.s.aiPolicyClaimedRuns(refused, second.LeaseOwner, []store.AgentRun{second}); len(got) != 0 {
			t.Fatal("handed out an unchecked reply")
		}
		current, err := repo.AgentRun(ctx, first.ID)
		if err != nil || current.Status != store.AgentRunQueued || current.Attempts != 1 || current.LeaseOwner != "" || current.NextAttemptAt < second.LeaseUntil {
			t.Fatalf("after refusal: %s attempt %d next %d err=%v", current.Status, current.Attempts, current.NextAttemptAt, err)
		}
		retry := claimWorkerRetry(t, repo, first, time.UnixMilli(second.LeaseUntil+1))
		if got := h.s.aiPolicyClaimedRuns(ctx, retry.LeaseOwner, []store.AgentRun{retry}); len(got) != 1 {
			t.Fatal("expected the recovered second attempt")
		}
		h.call(t, retry, "/activities", map[string]any{"seq": 1, "type": "response", "body": "Ready."}, 200)
		h.call(t, retry, "/complete", map[string]string{"status": "done"}, 200)
		checkWorkerChatAnswer(t, repo, retry, data.Viewer.ID, "Ready.")
	}
}

func TestWorkerChatExpiryKeepsSavedAnswer(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		for _, wrote := range []bool{true, false} {
			run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
			if wrote {
				if err := h.s.markAgentRunWrite(ctx, run); err != nil {
					t.Fatal(err)
				}
			} else {
				run = reclaimWorkerLoop(t, repo, run)
			}
			h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "response", "body": "Ready."}, 200)
			expiry := time.UnixMilli(run.LeaseUntil + 1)
			refused := refuseWorkerRead(t, "FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions'", "")
			if _, _, err := repo.ReleaseExpiredAgentRuns(refused, expiry, 2); err == nil {
				t.Error("expiry did not report the refused reply read")
			}
			if held, err := repo.AgentRun(ctx, run.ID); err != nil || !store.AgentRunHeld(held.Status) {
				t.Fatalf("after refused expiry: %s err=%v", held.Status, err)
			}
			for range 2 {
				queued, interrupted, err := repo.ReleaseExpiredAgentRuns(ctx, expiry, 2)
				if err != nil || len(queued) != 0 || len(interrupted) != 0 {
					t.Fatalf("queued=%d interrupted=%d err=%v", len(queued), len(interrupted), err)
				}
			}
			current, err := repo.AgentRun(ctx, run.ID)
			if err != nil || current.Status != store.AgentRunDone || current.Error != "" || current.LeaseOwner != "" {
				t.Fatalf("expiry: %s %s err=%v", current.Status, current.Error, err)
			}
			checkWorkerChatAnswer(t, repo, run, data.Viewer.ID, "Ready.")
		}
	}
}

func TestWorkerChatStopBeforeSelection(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		if current, err := repo.CancelAgentRun(ctx, run.ID); err != nil || !current.CancelRequested {
			t.Fatal("stop", err)
		}
		for range 2 {
			h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "elicitation", "elicitation": map[string]string{
				"kind": "select", "callId": "ask1", "arguments": `{"question":"Which team?","options":[{"label":"Dev"},{"label":"Ops"}]}`,
			}}, 200)
		}
		h.call(t, run, "/complete", map[string]string{"status": "done"}, 200)
		current, err := repo.AgentRun(ctx, run.ID)
		if err != nil || current.Status != store.AgentRunCanceled {
			t.Errorf("run %s err=%v", current.Status, err)
		}
		read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		msg := lastAgentMessage(read.Session)
		if msg.Outcome == nil || msg.Outcome.Status != agentOutcomeCanceled || toolPart(msg.Parts, "ask1") != nil {
			t.Fatalf("stopped reply: %+v", msg.Outcome)
		}
		read.Close()
	}
}

func TestWorkerChatMissingBodyEndsOnce(t *testing.T) {
	ctx := t.Context()
	repo, objects := workerReplyBodyStore(t)
	h, data := workerRunFixture(t, repo)
	key, owner := data.Workspace.URLKey, data.Viewer.ID
	s, run, _ := boundedWorkerReply(t, h, key, owner)
	if _, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Attempt: run.Attempts, Status: store.AgentRunDone}, time.Now()); err != nil {
		t.Fatal(err)
	}
	objects.missing.Store(true)
	for _, want := range []int{1, 0} {
		if got := s.sweepWorkerChatWorkspace(ctx, key, time.Now().Add(2*time.Minute)); got != want {
			t.Fatalf("swept %d, want %d", got, want)
		}
	}
	objects.missing.Store(false)
	read, err := repo.ReadAgentConversation(ctx, key, owner, run.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	msg := lastAgentMessage(read.Session)
	if msg.Outcome == nil || msg.Outcome.Status != agentOutcomeFailed || msg.Status != "" || len(msg.Parts) == 0 || !strings.Contains(msg.Parts[len(msg.Parts)-1].Text, "missing") {
		t.Fatalf("missing reply outcome=%+v parts=%+v", msg.Outcome, msg.Parts)
	}
}
