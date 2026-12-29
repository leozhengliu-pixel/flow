package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type workerReceiptChat struct {
	workerLoopHarness
	db     *scaleDatabase
	data   domain.Bootstrap
	parent store.AgentRun
}

func newWorkerReceiptChat(t *testing.T) workerReceiptChat {
	t.Helper()
	db, h, data := workerReadDatabaseWithConfig(t, workerQueueConfig(t))
	claim := claimedWorkerChat(t, h, db.key, data.Viewer.ID)
	parent, err := db.repo.AgentRun(t.Context(), claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	return workerReceiptChat{h, db, data, parent}
}

func (c workerReceiptChat) save(t *testing.T, run store.AgentRun, name string) map[string]any {
	t.Helper()
	token := c.call(t, run, "/token", nil, http.StatusCreated)["token"].(string)
	result, err := peerTool(c.handler, token, "save_issue", map[string]any{
		"team": c.data.Teams[0].ID, "title": name,
	}, run.ID+":"+name)
	if err != nil || result["isError"] == true {
		t.Fatalf("save %s: %v, %s", name, err, runToolText(result))
	}
	content, _ := result["structuredContent"].(map[string]any)
	var ref agentRunChangeRef
	if err := json.Unmarshal(mustJSON(t, content["change"]), &ref); err != nil || ref.RunID != c.parent.ID || ref.EntityID == "" || !ref.Undoable {
		t.Fatalf("expected a recorded, undoable parent change for %s: %v", name, err)
	}
	return map[string]any{"type": "action.result", "callId": name, "change": ref,
		"content": map[string]string{"action": "save_issue", "result": runToolText(result)}}
}

func (c workerReceiptChat) check(t *testing.T, results ...map[string]any) {
	t.Helper()
	read, err := c.db.repo.ReadAgentConversation(t.Context(), c.db.key, c.data.Viewer.ID, c.parent.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	var got, want []string
	for _, part := range agentChangeParts(lastAgentMessage(read.Session)) {
		change := part.ToolCall.Change
		if !change.Undoable || change.State != "" {
			t.Errorf("expected Undo on %s", change.EntityID)
		}
		got = append(got, change.EntityID)
	}
	for _, body := range results {
		want = append(want, body["change"].(agentRunChangeRef).EntityID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Undo targets in last reply %v, want %v", got, want)
	}
}

func (c workerReceiptChat) resume(t *testing.T, run store.AgentRun, seq int) store.AgentRun {
	t.Helper()
	waiting, info := saveWorkerChatDecisionAt(t, c.workerLoopHarness, run, c.data.Viewer.ID, "approved", seq)
	if !c.s.resumeWorkerChat(t.Context(), waiting, info) {
		t.Fatal("expected a queued resume")
	}
	claims, err := c.db.repo.ClaimAgentRuns(t.Context(), store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}})
	if err != nil || len(claims) != 1 || claims[0].IdempotencyKey != store.AgentChatResumePrefix+run.ID {
		t.Fatalf("resume: %d claims, %v", len(claims), err)
	}
	return claims[0]
}

func (c workerReceiptChat) nextReply(t *testing.T) (store.AgentRun, map[string]any) {
	t.Helper()
	first := c.save(t, c.parent, "First")
	c.call(t, c.parent, "/activities", first, http.StatusOK)
	c.call(t, c.parent, "/complete", map[string]string{"status": "done"}, http.StatusOK)
	c.check(t, first)

	// A new turn in the same conversation has its own reply and no writes.
	id, now := newWorkerChatRunID(), time.Now().UTC()
	info := workerChatRunInfo{MessageID: "agent_message_" + id}
	ctx := workspaceFixtureContext(mcpRouteContext(t.Context(), mcpActor{WorkspaceKey: c.db.key, User: c.data.Viewer}))
	err := c.s.mutateAgentConversationFor(withAgentReplyFields(ctx), c.db.key, c.data.Viewer.ID, c.parent.SessionID, "agent.message_updated", nil, false, func(chat *domain.AgentSession) (*domain.AgentActivity, error) {
		chat.Messages = append(chat.Messages, domain.AgentMessage{ID: info.MessageID, Role: "assistant",
			Status: agentMessageStreaming, CreatedAt: now, UpdatedAt: &now, Parts: []domain.AgentMessagePart{}})
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	next, _ := startWorkerTestRun(t, c.s, c.handler, store.AgentRunInput{
		ID: id, WorkspaceKey: c.db.key, SessionID: c.parent.SessionID, Kind: store.AgentRunKindChat,
		Payload: mustJSON(t, map[string]any{"chat": info}),
	}, agentRunPrincipal{Mode: agentRunModeUser, UserID: c.data.Viewer.ID})
	return next, first
}

func (c workerReceiptChat) checkPlainResult(t *testing.T, body map[string]any) {
	t.Helper()
	read, err := c.db.repo.ReadAgentConversation(t.Context(), c.db.key, c.data.Viewer.ID, c.parent.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	reply := lastAgentMessage(read.Session)
	part := toolPart(reply.Parts, body["callId"].(string))
	want := workerChatResultJSON(body["content"].(map[string]string)["result"])
	if part == nil || part.ToolCall.Status != "completed" || !jsonEqual(part.ToolCall.Result, want) {
		t.Error("expected the completed tool result")
	}
	if len(agentChangeParts(reply)) != 0 {
		t.Error("expected no Undo targets in the new reply")
	}
}

func (c workerReceiptChat) storedResult(t *testing.T, run store.AgentRun) workerChatStoredActivity {
	t.Helper()
	rows, err := c.db.repo.AgentRunActivities(t.Context(), run.ID, run.Attempts, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected one activity, got %d: %v", len(rows), err)
	}
	var stored workerChatStoredActivity
	if err := json.Unmarshal(rows[0].Data, &stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestWorkerChatReceiptAfterReclaim(t *testing.T) {
	c := newWorkerReceiptChat(t)
	first := c.save(t, c.parent, "First")
	second := c.save(t, c.parent, "Second")
	c.call(t, c.parent, "/activities", first, http.StatusOK)
	c.check(t, first)
	// Only the first result reached the reply before approval. The resume
	// retrieves the second from the inherited tool history without a new write.
	child := c.resume(t, c.parent, 2)
	post := func(run store.AgentRun) {
		t.Helper()
		replay := c.save(t, run, "Second")
		if replay["change"] != second["change"] {
			t.Fatal("expected the same receipt")
		}
		c.call(t, run, "/activities", replay, http.StatusOK)
	}
	post(child)
	c.check(t, first, second)
	// Claim before the reconciler resets the saved reply.
	retry := reclaimWorkerLoop(t, c.db.repo, child)
	post(retry)
	c.call(t, retry, "/complete", map[string]string{"status": "done"}, http.StatusOK)
	c.check(t, first, second)
}

func TestWorkerChatReceiptSeparateReply(t *testing.T) {
	c := newWorkerReceiptChat(t)
	next, first := c.nextReply(t)
	c.call(t, next, "/activities", first, http.StatusOK)
	if c.storedResult(t, next).ChangeData != nil {
		t.Error("expected a plain result in the stored activity")
	}
	c.call(t, next, "/complete", map[string]string{"status": "done"}, http.StatusOK)
	c.checkPlainResult(t, first)
}

func TestWorkerChatReceiptAfterApproval(t *testing.T) {
	c := newWorkerReceiptChat(t)
	first := c.save(t, c.parent, "First")
	child := c.resume(t, c.parent, 1)
	replay := c.save(t, child, "First")
	if replay["change"] != first["change"] {
		t.Fatal("expected the same receipt after approval")
	}
	replay["seq"] = 1
	c.call(t, child, "/activities", replay, http.StatusOK)
	c.check(t, first)
	c.call(t, child, "/activities", replay, http.StatusOK)
	c.call(t, child, "/complete", map[string]string{"status": "done"}, http.StatusOK)
	c.check(t, first)
}

func TestWorkerChatReceiptOtherOwner(t *testing.T) {
	c := newWorkerReceiptChat(t)
	child := c.resume(t, c.parent, 1)
	// Match the workspace, conversation and reply, changing only the acting user.
	other, created, err := c.db.repo.EnqueueAgentRun(t.Context(), store.AgentRunInput{
		WorkspaceKey: c.db.key, SessionID: c.parent.SessionID, Kind: store.AgentRunKindChat, Payload: c.parent.Payload,
		Principal: mustJSON(t, agentRunPrincipal{Mode: agentRunModeUser, UserID: "other-user"}),
	})
	if err != nil || !created {
		t.Fatal("queue other user's run", err)
	}
	change := domain.AgentChange{Action: "deleted", EntityType: "issue", EntityID: "one", Undoable: true}
	seq, err := c.db.repo.AppendAgentRunChange(t.Context(), other, "delete_issue", nil, change)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"type": "action.result", "callId": "delete", "change": newAgentRunChangeRef(other.ID, seq, change),
		"content": map[string]string{"action": "delete_issue", "result": "done"}}
	c.call(t, child, "/activities", body, http.StatusOK)
	c.checkPlainResult(t, body)
}

func TestWorkerChatReceiptSavedBeforeUpdate(t *testing.T) {
	c := newWorkerReceiptChat(t)
	next, first := c.nextReply(t)
	// An older server already resolved the activity and saved it for the new
	// reply's continuation. The original reply keeps its own saved card.
	stored := c.storedResult(t, c.parent)
	if stored.ChangeData == nil || stored.Change == nil {
		t.Fatal("expected a saved card and receipt")
	}
	child := c.resume(t, next, 1)
	if fresh, err := c.db.repo.SaveAgentRunActivity(t.Context(), child, child.Attempts, 1, mustJSON(t, stored)); err != nil || !fresh {
		t.Fatal("save pending activity", err)
	}
	info, ok := workerChatInfo(child)
	if !ok {
		t.Fatal("missing resumed reply")
	}
	reply, err := c.s.workerChatReplyFor(t.Context(), child, info)
	if err != nil {
		t.Fatal(err)
	}
	refused := refuseWorkerRead(t, "finished_at FROM agent_runs WHERE id=?", "")
	if _, err := reply.update(refused, false, nil); err == nil {
		t.Error("expected the pending result to wait for a successful read")
	}
	c.call(t, child, "/complete", map[string]string{"status": "done"}, http.StatusOK)
	c.checkPlainResult(t, first)
}
