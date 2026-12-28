package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func workerRunFixture(t *testing.T, repo *store.SQLiteStore) (workerLoopHarness, domain.Bootstrap) {
	t.Helper()
	f := resourceAccessScaleFixture(t, repo)
	s := f.service
	s.authDisabled = true // Allow the fixture's loopback connector, as in newWorkerLoopHarness.
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WriteTools = true, true, true
	s.agent.WorkerSecret, s.agent.Runtime = testWorkerSecret, appconfig.AgentRuntimeWorker
	return workerLoopHarness{s: s, handler: f.host.Config.Handler}, f.data
}

func TestWorkerChatStopKeepsRecordedWrite(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		token := h.call(t, run, "/token", nil, http.StatusCreated)["token"].(string)
		save := func(title string) map[string]any {
			t.Helper()
			result, err := peerTool(h.handler, token, "save_issue", map[string]any{"team": data.Teams[0].ID, "title": title}, run.ID+":"+title)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		first := save("First")
		if first["isError"] == true {
			t.Fatal("first write", runToolText(first))
		}
		if stopped, err := repo.CancelAgentRun(ctx, run.ID); err != nil || !stopped.CancelRequested {
			t.Fatal("stop", err)
		}
		if replay := save("First"); replay["isError"] == true || runToolText(replay) != runToolText(first) {
			t.Fatal("expected the saved result")
		}
		if next := save("Second"); next["isError"] != true || !strings.Contains(runToolText(next), "not executed") {
			t.Error("expected the next write to stop before dispatch")
		}
		if changes, err := repo.AgentRunChanges(ctx, run.ID); err != nil || len(changes) != 1 {
			t.Fatalf("changes=%d err=%v", len(changes), err)
		}
		receipt := first["structuredContent"].(map[string]any)
		content := map[string]any{"action": "save_issue", "result": runToolText(first)}
		h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "action.result", "callId": "first", "content": content, "change": receipt["change"]}, 200)
		h.call(t, run, "/complete", map[string]string{"status": "canceled"}, 200)
		read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		reply := lastAgentMessage(read.Session)
		if reply.Outcome == nil || reply.Outcome.Status != agentOutcomeCanceled || len(agentChangeParts(reply)) != 1 {
			t.Fatalf("stopped reply outcome=%+v changes=%d", reply.Outcome, len(agentChangeParts(reply)))
		}
	}
}

func TestWorkerChatStopAfterWriteMarker(t *testing.T) {
	ctx := t.Context()
	for driver, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
		token := h.call(t, run, "/token", nil, http.StatusCreated)["token"].(string)
		// Stop after admission, before the tool starts its own transaction.
		var stopped atomic.Bool
		repo.PauseAfterCommitForTesting(t, func(tx *sql.Tx) (bool, error) {
			var wrote int
			err := tx.QueryRowContext(ctx, pinnedRequestRebind(driver, "SELECT wrote FROM agent_runs WHERE id=?"), run.ID).Scan(&wrote)
			return wrote == 1, err
		}, func() {
			current, err := repo.CancelAgentRun(ctx, run.ID)
			if err != nil || !current.CancelRequested {
				t.Errorf("stop after marker: %v", err)
			}
			stopped.Store(true)
		})
		result, err := peerTool(h.handler, token, "save_issue", map[string]any{"team": data.Teams[0].ID, "title": "Admitted"}, run.ID+":first")
		if !stopped.Load() || err != nil || result["isError"] == true {
			t.Fatalf("stopped=%v write error=%v", stopped.Load(), err)
		}
		receipt := result["structuredContent"].(map[string]any)
		content := map[string]any{"action": "save_issue", "result": runToolText(result)}
		h.call(t, run, "/activities", map[string]any{"seq": 1, "type": "action.result", "callId": "first", "content": content, "change": receipt["change"]}, 200)
		h.call(t, run, "/complete", map[string]string{"status": "done"}, 200)
		current, err := repo.AgentRun(ctx, run.ID)
		if err != nil || current.Status != store.AgentRunCanceled || !current.Wrote {
			t.Errorf("status=%s wrote=%v err=%v", current.Status, current.Wrote, err)
		}
		read, err := repo.ReadAgentConversation(ctx, run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
		if err != nil {
			t.Fatal(err)
		}
		msg := lastAgentMessage(read.Session)
		cards := agentChangeParts(msg)
		if msg.Outcome == nil || msg.Outcome.Status != agentOutcomeCanceled || len(cards) != 1 || !cards[0].ToolCall.Change.Undoable {
			t.Errorf("reply outcome=%+v cards=%d", msg.Outcome, len(cards))
		}
		read.Close()
		request, release := beginRequestResourceReads(httptestRequest(t))
		defer release()
		if applied, err := h.s.applyAgentRunChanges(request, current, nil, true); err != nil || len(applied) != 1 || applied[0].Change.State != "undone" {
			t.Fatalf("undo count=%d err=%v", len(applied), err)
		}
	}
}

func TestWorkerLoopRequiresWriteMarker(t *testing.T) {
	for _, outcome := range []string{"refused", "unconfirmed", "committed"} {
		t.Run(outcome, func(t *testing.T) {
			for _, repo := range scaleServerTestStores(t) {
				h, data := workerRunFixture(t, repo)
				notes := newAnnotatedMCP(t)
				workspace := data.Workspace.URLKey
				loop := domain.Loop{ID: idgen.New("loop-"), OwnerID: data.Viewer.ID, Name: "Notes", Instructions: "Post a note.", Status: "published", ConnectorIDs: []string{"notes"}, AllowExternalSync: true}
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "application_policy.updated", "notes", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.MCPConnectorsEnabled = true
					setApplicationPolicies(data, []applicationPolicy{{ID: "notes", Kind: "mcp", Name: "Notes", URL: notes.URL, Status: "approved", Shared: true}})
					data.Loops = append(data.Loops, loop)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				record := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC()}
				if _, err := h.s.queueLoopRunOnWorker(t.Context(), workspace, loop, loopTrigger{}, record, h.s.loopLimits()); err != nil {
					t.Fatal(err)
				}
				run := h.claim(t)
				token := h.call(t, run, "/token", nil, http.StatusCreated)["token"].(string)
				name := connectorToolName("notes", "post_note")
				if listedRunTools(t, h.handler, token)[name] == nil {
					t.Fatal("missing connector tool")
				}
				// The first request reads and stores the loop's output contract in the background.
				h.s.loopContractFor(t.Context(), workspace, loop)

				var marker, injected atomic.Bool
				repo.SetWriteCommitForTesting(t, false, func() error {
					if outcome == "refused" && marker.Swap(false) {
						injected.Store(true)
						return errors.New("marker refused")
					}
					return nil
				}, func(tx *sql.Tx) error {
					if !marker.Swap(false) {
						return tx.Commit()
					}
					injected.Store(true)
					if outcome == "committed" {
						if err := tx.Commit(); err != nil {
							return err
						}
					} else if err := tx.Rollback(); err != nil {
						return err
					}
					return store.ErrCommitOutcomeUnknown
				}, false)
				observed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
						if strings.HasPrefix(q, "UPDATE agent_runs SET wrote=1") && !injected.Load() {
							marker.Store(true)
						}
					})
					h.handler.ServeHTTP(w, r.WithContext(ctx))
				})
				result := callRunTool(t, observed, token, name, map[string]any{}, nil)
				if notes.called("post_note") != 0 || result["isError"] != true || !strings.Contains(runToolText(result), "not executed") {
					t.Fatalf("calls %d, result %v", notes.called("post_note"), result)
				}
				if !injected.Load() {
					t.Fatal("marker failure not exercised")
				}
				saved, err := repo.LoopRun(t.Context(), workspace, record.ID)
				step := loopRunCall(saved, name, 0)
				if err != nil || step.Status != "blocked" || !strings.Contains(step.Error, "not executed") {
					t.Fatalf("step %+v: %v", step, err)
				}
				_, _, err = repo.ReleaseExpiredAgentRuns(t.Context(), time.UnixMilli(run.LeaseUntil+1), 2)
				if err != nil {
					t.Fatal(err)
				}
				current, err := repo.AgentRun(t.Context(), run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if outcome == "refused" {
					if current.Wrote || current.Status != store.AgentRunQueued {
						t.Fatalf("refusal: %s wrote=%v", current.Status, current.Wrote)
					}
					if _, err := repo.CancelAgentRun(t.Context(), run.ID); err != nil {
						t.Fatal(err)
					}
				} else if !current.Wrote || current.Status != store.AgentRunInterrupted {
					t.Fatalf("uncertain: %s wrote=%v", current.Status, current.Wrote)
				}
			}
		})
	}
}

func TestAgentRunRequeueChecksMarker(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		run, _ := startWorkerTestRun(t, h.s, h.handler, store.AgentRunInput{WorkspaceKey: data.Workspace.URLKey, SessionID: idgen.New("chat-"), Kind: store.AgentRunKindChat}, agentRunPrincipal{Mode: agentRunModeUser, UserID: data.Viewer.ID})
		marked := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.HasPrefix(q, "UPDATE agent_runs SET status='queued'") && !marked {
				marked = true
				if err := repo.MarkAgentRunWrote(t.Context(), run.ID); err != nil {
					t.Fatal(err)
				}
			}
		})
		expiry := time.UnixMilli(run.LeaseUntil + 1)
		if _, _, err := repo.ReleaseExpiredAgentRuns(ctx, expiry, 2); err != nil {
			t.Fatal(err)
		}
		if _, _, err := repo.ReleaseExpiredAgentRuns(t.Context(), expiry, 2); err != nil {
			t.Fatal(err)
		}
		current, err := repo.AgentRun(t.Context(), run.ID)
		if !marked || err != nil || !current.Wrote || current.Status != store.AgentRunInterrupted {
			t.Fatalf("marked=%v status=%s wrote=%v err=%v", marked, current.Status, current.Wrote, err)
		}
	}
}
