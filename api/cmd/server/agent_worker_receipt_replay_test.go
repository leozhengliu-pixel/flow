package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/store"
)

func TestWorkerChatReceiptPendingReplay(t *testing.T) {
	for _, scenario := range []string{"unreadable change", "invalid owner", "missing run", "retry", "retry change", "restart"} {
		t.Run(scenario, func(t *testing.T) {
			c := newWorkerReceiptChat(t)
			first := c.save(t, c.parent, "First")
			child := c.resume(t, c.parent, 1)
			ctx := t.Context()
			info, ok := workerChatInfo(child)
			if !ok {
				t.Fatal("missing reply")
			}
			reply, err := c.s.workerChatReplyFor(ctx, child, info)
			if err != nil {
				t.Fatal(err)
			}
			var input workerChatActivity
			if err := json.Unmarshal(mustJSON(t, first), &input); err != nil {
				t.Fatal(err)
			}
			input.Seq = 1
			stored, err := reply.resolve(ctx, input)
			if err != nil || stored.ChangeData == nil {
				t.Fatal("resolve inherited result", err)
			}
			if fresh, err := c.db.repo.SaveAgentRunActivity(ctx, child, child.Attempts, 1, mustJSON(t, stored)); err != nil || !fresh {
				t.Fatal("store inherited result", err)
			}
			switch scenario {
			case "unreadable change":
				metadataReloadSourceExec(t, c.db, "UPDATE agent_run_changes SET change_data=? WHERE run_id=? AND seq=?", []byte("[]"), c.parent.ID, input.Change.Seq)
			case "invalid owner":
				metadataReloadSourceExec(t, c.db, "UPDATE agent_runs SET principal=? WHERE id=?", []byte("{}"), c.parent.ID)
			case "missing run":
				metadataReloadSourceExec(t, c.db, "DELETE FROM agent_runs WHERE id=?", c.parent.ID)
			case "retry", "retry change":
				query := "finished_at FROM agent_runs WHERE id=?"
				if scenario == "retry change" {
					query = "FROM agent_run_changes WHERE run_id=?"
				}
				refused := refuseWorkerRead(t, query, "")
				if _, err := reply.update(refused, false, nil); err == nil {
					t.Fatal("expected a retry after an unavailable read")
				}
				c.check(t)
			}
			if scenario == "restart" {
				// A fresh server completes the reply from the saved run and activity.
				c.db.repo = openScaleServerTestStore(t, c.db.config)
				child, err = c.db.repo.AgentRun(ctx, child.ID)
				if err != nil {
					t.Fatal(err)
				}
				postWorkerAnswer(t, &server{store: c.db.repo}, child, info, true, http.StatusOK)
			} else {
				c.call(t, child, "/complete", map[string]string{"status": "done"}, http.StatusOK)
			}
			read, err := c.db.repo.ReadAgentConversation(ctx, c.db.key, c.data.Viewer.ID, child.SessionID, true)
			if err != nil {
				t.Fatal(err)
			}
			message := lastAgentMessage(read.Session)
			part := toolPart(message.Parts, input.CallID)
			if message.Outcome == nil || message.Outcome.Status != agentOutcomeCompleted || part == nil || part.ToolCall.Status != "completed" || !jsonEqual(part.ToolCall.Result, workerChatResultJSON(input.Content.Result)) {
				t.Error("expected completed reply and saved tool result")
			}
			read.Close()
			switch scenario {
			case "retry", "retry change", "restart":
				c.check(t, first)
			default:
				c.check(t)
			}
		})
	}
}

func TestWorkerChatReceiptReplayReads(t *testing.T) {
	c := newWorkerReceiptChat(t)
	first := c.save(t, c.parent, "First")
	second := c.save(t, c.parent, "Second")
	child := c.resume(t, c.parent, 1)
	info, ok := workerChatInfo(child)
	if !ok {
		t.Fatal("missing reply")
	}
	reply, err := c.s.workerChatReplyFor(t.Context(), child, info)
	if err != nil {
		t.Fatal(err)
	}
	var runs, changes int
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
		if len(args) == 0 || args[0] != c.parent.ID {
			return
		}
		switch {
		case strings.Contains(query, " FROM agent_runs WHERE id="):
			runs++
		case strings.Contains(query, " FROM agent_run_changes WHERE run_id="):
			changes++
		}
	})
	for i, body := range []map[string]any{first, second} {
		var input workerChatActivity
		if err := json.Unmarshal(mustJSON(t, body), &input); err != nil {
			t.Fatal(err)
		}
		input.Seq = int64(i + 1)
		stored, err := reply.resolve(ctx, input)
		if err != nil || stored.ChangeData == nil {
			t.Fatal("resolve inherited result", err)
		}
		if fresh, err := c.db.repo.SaveAgentRunActivity(ctx, child, child.Attempts, input.Seq, mustJSON(t, stored)); err != nil || !fresh {
			t.Fatal("save inherited result", err)
		}
	}
	t.Logf("resolve two results: %d run, %d change reads", runs, changes)
	runs, changes = 0, 0
	if _, err := reply.update(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	t.Logf("apply two results: %d run, %d change reads", runs, changes)
	c.check(t, first, second)
	runs, changes = 0, 0
	for range 3 {
		if !c.s.workerChatStoredReplyStreaming(ctx, c.db.key, child.SessionID, c.data.Viewer.ID, info.MessageID) {
			t.Fatal("expected an open reply")
		}
		if _, err := reply.update(ctx, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	if runs != 0 || changes != 0 {
		t.Fatalf("after cursor advance: %d run, %d change reads", runs, changes)
	}
}
