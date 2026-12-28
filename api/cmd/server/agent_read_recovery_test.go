package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func workerReadDatabase(t *testing.T) (*scaleDatabase, workerLoopHarness, domain.Bootstrap) {
	t.Helper()
	return workerReadDatabaseWithConfig(t, platformDatabaseFixtureScaleDatabaseConfig(t))
}

// Claims and lease expiry select runs across all workspaces.
func workerQueueConfig(t *testing.T) store.DatabaseConfig {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.Path, config.URL = filepath.Join(t.TempDir(), "worker.db"), ""
		return config
	}
	return metadataPrepareDatabase(t)
}

func workerReadDatabaseWithConfig(t *testing.T, config store.DatabaseConfig) (*scaleDatabase, workerLoopHarness, domain.Bootstrap) {
	t.Helper()
	db := &scaleDatabase{config: config}
	db.repo = openScaleServerTestStore(t, db.config)
	h, data := workerRunFixture(t, db.repo)
	db.key = data.Workspace.URLKey
	reader := db.sqlDB(t)
	t.Cleanup(func() { _ = reader.Close() })
	return db, h, data
}

func unreadableWorkerSession(t *testing.T, db *scaleDatabase, run store.AgentRun, owner string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"id": run.SessionID, "userId": owner, "messages": false})
	if err != nil {
		t.Fatal(err)
	}
	metadataReloadSourceExec(t, db, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='agentSessions' AND record_key=?", raw, run.WorkspaceKey, run.SessionID)
	if read, err := db.repo.ReadAgentConversation(t.Context(), run.WorkspaceKey, owner, run.SessionID, false); err == nil {
		read.Close()
		t.Fatal("expected an unreadable session")
	}
}

func TestWorkerExpiryContinuesAfterReadError(t *testing.T) {
	for _, status := range []string{store.AgentRunQueued, store.AgentRunInterrupted} {
		t.Run(status, func(t *testing.T) {
			db, h, data := workerReadDatabaseWithConfig(t, workerQueueConfig(t))
			run := claimedWorkerChat(t, h, db.key, data.Viewer.ID)
			if status == store.AgentRunInterrupted {
				if err := db.repo.MarkAgentRunWrote(t.Context(), run.ID); err != nil {
					t.Fatal(err)
				}
			}
			refused := refuseWorkerRead(t, "finished_at FROM agent_runs WHERE id=?", "")
			queued, stopped, err := db.repo.ReleaseExpiredAgentRuns(refused, time.UnixMilli(run.LeaseUntil+1), 2)
			released := append(queued, stopped...)
			if err == nil || len(released) != 1 || released[0].ID != run.ID || released[0].Status != status || released[0].LeaseOwner != "" {
				t.Fatalf("queued=%d interrupted=%d err=%v", len(queued), len(stopped), err)
			}
		})
	}
	for _, caller := range []string{"store", "server"} {
		t.Run(caller, func(t *testing.T) {
			db, h, data := workerReadDatabaseWithConfig(t, workerQueueConfig(t))
			ctx, key, owner := t.Context(), data.Workspace.URLKey, data.Viewer.ID
			bad := claimedWorkerChat(t, h, key, owner)
			retry := claimedWorkerChat(t, h, key, owner)
			stop := claimedWorkerChat(t, h, key, owner)
			for _, run := range []store.AgentRun{bad, stop} {
				if err := db.repo.MarkAgentRunWrote(ctx, run.ID); err != nil {
					t.Fatal(err)
				}
			}
			metadataReloadSourceExec(t, db, "UPDATE agent_runs SET lease_until=1 WHERE id=?", bad.ID)
			unreadableWorkerSession(t, db, bad, owner)
			repairFixtureJournal(t, db.repo)
			expiry := time.UnixMilli(max(retry.LeaseUntil, stop.LeaseUntil) + 1)
			if caller == "store" {
				queued, stopped, err := db.repo.ReleaseExpiredAgentRuns(ctx, expiry, 2)
				var decode *json.UnmarshalTypeError
				if !errors.As(err, &decode) || len(queued) != 1 || queued[0].ID != retry.ID || len(stopped) != 1 || stopped[0].ID != stop.ID {
					t.Fatalf("queued=%d interrupted=%d err=%v", len(queued), len(stopped), err)
				}
			} else {
				if queued, stopped := h.s.reconcileAgentRuns(ctx, expiry); queued != 1 || stopped != 1 {
					t.Fatalf("queued=%d interrupted=%d", queued, stopped)
				}
				// Saving the replies needs a complete reload here, which the
				// unreadable session stops. The released runs must still count.
			}
		})
	}
}

func TestWorkerExpiryContinuesPastUnreadablePage(t *testing.T) {
	db, h, data := workerReadDatabaseWithConfig(t, workerQueueConfig(t))
	ctx, owner := t.Context(), data.Viewer.ID
	bad := claimedWorkerChat(t, h, db.key, owner)
	good := claimedWorkerChat(t, h, db.key, owner)
	metadataReloadSourceExec(t, db, "UPDATE agent_runs SET lease_until=1,wrote=1 WHERE id=?", bad.ID)
	// Leave one more unreadable reply at the same lease time across the page boundary.
	for i := range 100 {
		metadataReloadSourceExec(t, db, `INSERT INTO agent_runs
			(id,workspace_key,session_id,kind,priority,status,lease_owner,lease_until,next_attempt_at,attempts,wrote,principal,payload,created_at,updated_at)
			SELECT ?,workspace_key,session_id,kind,priority,status,lease_owner,lease_until,next_attempt_at,attempts,wrote,principal,payload,created_at,updated_at
			FROM agent_runs WHERE id=?`, fmt.Sprintf("%s-%03d", bad.ID, i), bad.ID)
	}
	unreadableWorkerSession(t, db, bad, owner)
	repairFixtureJournal(t, db.repo)
	for sweep, want := range []int{0, 1, 0} {
		queued, stopped, err := db.repo.ReleaseExpiredAgentRuns(ctx, time.UnixMilli(good.LeaseUntil+1), 2)
		var decode *json.UnmarshalTypeError
		if !errors.As(err, &decode) || len(stopped) != 0 || len(queued) != want || want == 1 && queued[0].ID != good.ID {
			t.Fatalf("sweep %d queued=%d interrupted=%d err=%v", sweep, len(queued), len(stopped), err)
		}
	}
}

func TestWorkerExpiryRetriesHealedRunWithNewExpirations(t *testing.T) {
	db, h, data := workerReadDatabaseWithConfig(t, workerQueueConfig(t))
	ctx := t.Context()
	first := claimedWorkerChat(t, h, db.key, data.Viewer.ID)
	metadataReloadSourceExec(t, db, "UPDATE agent_runs SET lease_until=1,wrote=1 WHERE id=?", first.ID)
	addPage := func(lease int) {
		t.Helper()
		var args []any
		for i := range 100 {
			args = append(args, fmt.Sprintf("expiry-%d-%d", lease, i), db.key, lease)
		}
		const row = `(?,?,'thread','thread',1,'leased','worker',?,0,1,'{}','{}',0,0)`
		metadataReloadSourceExec(t, db, `INSERT INTO agent_runs
			(id,workspace_key,session_id,kind,priority,status,lease_owner,lease_until,next_attempt_at,attempts,principal,payload,created_at,updated_at)
			VALUES `+strings.Repeat(row+",", 99)+row, args...)
	}
	addPage(2)
	fault := failSettingsRead(ctx, ".agentSessionPoint", store.ErrDatabaseUnavailable)
	queued, stopped, err := db.repo.ReleaseExpiredAgentRuns(fault, time.UnixMilli(10), 2)
	if !fault.fired.Load() || !errors.Is(err, store.ErrDatabaseUnavailable) || len(queued) != 99 || len(stopped) != 0 {
		t.Fatalf("first read failed=%v queued=%d stopped=%d err=%v", fault.fired.Load(), len(queued), len(stopped), err)
	}
	// Each sweep has another full page available beyond the initial cutoff.
	addPage(10)
	queued, stopped, err = db.repo.ReleaseExpiredAgentRuns(ctx, time.UnixMilli(20), 2)
	if err != nil || len(queued) != 1 || len(stopped) != 0 {
		t.Errorf("end of pass queued=%d stopped=%d err=%v", len(queued), len(stopped), err)
	}
	addPage(20)
	queued, stopped, err = db.repo.ReleaseExpiredAgentRuns(ctx, time.UnixMilli(30), 2)
	if err != nil || len(queued) != 99 || len(stopped) != 1 || stopped[0].ID != first.ID || stopped[0].Status != store.AgentRunInterrupted {
		t.Fatalf("next pass queued=%d stopped=%d err=%v", len(queued), len(stopped), err)
	}
}

func TestWorkerClaimEndsUnreadableChat(t *testing.T) {
	for _, reason := range []string{"decode", "missing"} {
		t.Run(reason, func(t *testing.T) {
			db, h, data := workerReadDatabase(t)
			first := claimedWorkerChat(t, h, data.Workspace.URLKey, data.Viewer.ID)
			run := reclaimWorkerLoop(t, db.repo, first)
			if reason == "decode" {
				unreadableWorkerSession(t, db, run, data.Viewer.ID)
			} else {
				metadataReloadSourceExec(t, db, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions' AND record_key=?", db.key, run.SessionID)
			}
			if got := h.s.aiPolicyClaimedRuns(t.Context(), run.LeaseOwner, []store.AgentRun{run}); len(got) != 0 {
				t.Fatal("dispatched unreadable chat")
			}
			current, err := db.repo.AgentRun(t.Context(), run.ID)
			if err != nil || current.Status != store.AgentRunFailed || current.Error != "The agent run failed." || current.Attempts != run.Attempts || current.LeaseOwner != "" {
				t.Fatalf("status=%s attempts=%d error=%q err=%v", current.Status, current.Attempts, current.Error, err)
			}
		})
	}
}

func TestWorkerLoopInvalidStateEndsOnce(t *testing.T) {
	for _, status := range []string{"done", "failed"} {
		t.Run(status, func(t *testing.T) {
			for _, repo := range scaleServerTestStores(t) {
				h, run := claimedWorkerLoop(t, repo)
				ctx := t.Context()
				if err := repo.ReplaceAgentRunState(ctx, run, workerLoopStateKey, []byte("{")); err != nil {
					t.Fatal(err)
				}
				h.call(t, run, "/complete", map[string]any{"status": status, "unconfirmedRound": 1}, 200)
				for range 2 {
					h.s.reconcileLoopRuns(ctx, false)
				}
				current, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID)
				if err != nil || current.Status != "failed" || current.Error == "" {
					t.Fatalf("status=%s error=%q err=%v", current.Status, current.Error, err)
				}
				events, err := repo.LoopRunEvents(ctx, run.WorkspaceKey, run.SessionID, 0)
				finished := 0
				for _, event := range events {
					if event.Kind == "finished" {
						finished++
					}
				}
				if err != nil || finished != 1 {
					t.Fatalf("finished=%d err=%v", finished, err)
				}
			}
		})
	}
}

func TestWorkerChatCorruptReplyBody(t *testing.T) {
	repo, objects := workerReplyBodyStore(t)
	h, data := workerRunFixture(t, repo)
	s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
	reply, err := s.workerChatReplyFor(t.Context(), run, info)
	if err != nil {
		t.Fatal(err)
	}
	objects.corrupt.Store(true)
	finished, err := reply.update(t.Context(), false, nil)
	if err != nil || !finished {
		t.Fatalf("finished=%v err=%v", finished, err)
	}
	damaged, err := repo.ReadAgentConversation(t.Context(), run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
	if err != nil {
		t.Fatal("read failed reply", err)
	}
	if msg := lastAgentMessage(damaged.Session); msg.Outcome == nil || msg.Outcome.Status != agentOutcomeFailed {
		t.Fatal("missing failure outcome")
	}
	damaged.Close()
	objects.corrupt.Store(false)
	read, err := repo.ReadAgentConversation(t.Context(), run.WorkspaceKey, data.Viewer.ID, run.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	msg := lastAgentMessage(read.Session)
	if msg.Status != "" || msg.Outcome == nil || msg.Outcome.Status != agentOutcomeFailed || len(msg.Parts) == 0 || !strings.Contains(msg.Parts[len(msg.Parts)-1].Text, "missing") {
		t.Fatalf("reply status=%s outcome=%+v", msg.Status, msg.Outcome)
	}
}

func TestWorkerChatMissingBodyEndsApproval(t *testing.T) {
	for _, stage := range []string{"activity", "completion"} {
		t.Run(stage, func(t *testing.T) {
			repo, objects := workerReplyBodyStore(t)
			h, data := workerRunFixture(t, repo)
			s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
			objects.missing.Store(true)
			if stage == "activity" {
				reply, err := s.workerChatReplyFor(t.Context(), run, info)
				if err != nil {
					t.Fatal(err)
				}
				if finished, err := reply.update(t.Context(), false, nil); err != nil || !finished {
					t.Fatal("close reply", err)
				}
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				s.completeAgentRun(w, r, agentRuntimeCaller{worker: run.LeaseOwner}, run)
			})
			got := runtimeJSON[store.AgentRun](t, handler, runtimeCall{method: http.MethodPost, path: "/complete", body: map[string]string{"status": "awaiting"}}, 200)
			if objects.failedReads.Load() == 0 {
				t.Fatalf("%s did not read the missing reply body", stage)
			}
			current, err := repo.AgentRun(t.Context(), run.ID)
			if err != nil || current.Status != store.AgentRunFailed || got.Status != current.Status {
				t.Fatalf("returned=%s stored=%s err=%v", got.Status, current.Status, err)
			}
		})
	}
}

func TestWorkerQuestionChecksCurrentStop(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, data.Viewer.ID)
		reply, err := s.workerChatReplyFor(t.Context(), run, info)
		if err != nil {
			t.Fatal(err)
		}
		if current, err := repo.CancelAgentRun(t.Context(), run.ID); err != nil || !current.CancelRequested {
			t.Fatal("stop", err)
		}
		got, err := reply.resolve(t.Context(), workerChatActivity{Type: "elicitation", Elicitation: &workerChatElicitation{Kind: "select"}})
		if err != nil || got.End != "stop" {
			t.Fatalf("end=%q err=%v", got.End, err)
		}
	}
}

func TestCodingAnchorDeliveryChecksExistence(t *testing.T) {
	db, h, data := workerReadDatabase(t)
	ctx, key, id := t.Context(), data.Workspace.URLKey, idgen.New("session-")
	task := domain.AgentTask{ID: "task-" + id, WorkspaceKey: key, AppUserID: "agent", CreatorID: data.Viewer.ID, CodingSessionID: id, Status: "active"}
	session := domain.CodingSession{ID: id, WorkspaceKey: key, AgentSessionID: task.ID, CreatorID: task.CreatorID, Phase: domain.CodingPhaseRunning, CreatedAt: time.Now().UTC()}
	if _, created, err := db.repo.CreateCodingSession(ctx, session, task, ""); err != nil || !created {
		t.Fatal("create anchor", err)
	}
	task, err := db.repo.AgentTask(ctx, key, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := db.repo.ClaimApplicationTask(ctx, &task); err != nil || !claimed {
		t.Fatal("claim anchor", err)
	}
	metadataReloadSourceExec(t, db, "UPDATE coding_sessions SET data=? WHERE id=?", []byte("{"), id)
	var next string
	h.s.deliverApplicationTask(store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.Contains(q, "FROM coding_sessions") && !strings.Contains(q, "COUNT(*)") {
			t.Error("delivery loaded session data")
		}
		if strings.Contains(q, "UPDATE application_agent_tasks SET lease_until='',next_attempt=") {
			next, _ = args[0].(string)
		}
	}), task)
	when, err := time.Parse(time.RFC3339Nano, next)
	if err != nil || time.Until(when) < 23*time.Hour {
		t.Fatalf("anchor next attempt=%q err=%v", next, err)
	}
}

func TestLoopScheduleRefreshRechecksOccurrence(t *testing.T) {
	for _, change := range []string{"type", "config", "occurrence"} {
		t.Run(change, func(t *testing.T) {
			db := newScaleDatabase(t)
			s := newEventLoopServer(db.repo)
			cleanupTestServer(t, s)
			id := idgen.New("daily-")
			due := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			edit := func(fn func(*domain.Bootstrap)) {
				t.Helper()
				if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.schedule", "", nil, func(data *domain.Bootstrap) error {
					fn(data)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			edit(func(data *domain.Bootstrap) {
				data.Loops = []domain.Loop{{ID: id, OwnerID: data.Viewer.ID, Creator: data.Viewer, Name: "Daily", Level: "workspace",
					Instructions: "Summarize changes.", Status: "published", Enabled: true, TriggerType: "schedule",
					CreatedAt: due.AddDate(0, 0, -1), NextRunAt: &due, TriggerConfig: map[string]any{"unit": "day", "time": "10:00"}}}
			})
			var restore func()
			db.repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
				if event.Type == "loop.scheduled" && restore == nil {
					restore = db.repo.SetMetadataWorkLimitForTesting(1)
				}
			})
			q := &s.waitingEvents.starts
			q.running = true
			s.runDueLoops(db.key, due.Add(time.Second))
			if restore == nil {
				t.Fatal("schedule was not stamped")
			}
			restore()
			if len(q.events) != 1 {
				t.Fatalf("queued=%d", len(q.events))
			}
			edit(func(data *domain.Bootstrap) {
				loop := loopByID(data, id)
				switch change {
				case "type":
					loop.TriggerType = "event"
				case "config":
					loop.TriggerConfig = map[string]any{"unit": "day", "time": "11:00"}
				case "occurrence":
					later := loop.NextRunAt.AddDate(0, 0, 1)
					loop.NextRunAt = &later
				}
			})
			s.routeWaitingStarts(t.Context())
			runs, err := db.repo.ListLoopRuns(t.Context(), db.key, id, 10)
			if err != nil || len(runs) != 0 {
				t.Fatalf("started=%d err=%v", len(runs), err)
			}
		})
	}
}
