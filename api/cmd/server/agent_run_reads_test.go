package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestWorkerChatRetriesResumeBudget(t *testing.T) {
	for _, mode := range []string{"retry", "stop", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			db, h, data := workerReadDatabase(t)
			ctx, owner := t.Context(), data.Viewer.ID
			run := claimedWorkerChat(t, h, db.key, owner)
			waiting, info := saveWorkerChatDecision(t, h, run, owner, "approved")
			raw := []byte(`{"turns":4,"calls":3}`)
			if mode == "invalid" {
				raw = []byte(`{"turns":"unknown"}`)
			}
			personalCheck(t, db.repo.ReplaceAgentRunState(ctx, waiting, workerChatBudgetKey, raw))
			fault := failSettingsRead(ctx, ".AgentRunState", store.ErrDatabaseUnavailable)
			if h.s.resumeWorkerChat(fault, waiting, info) || !fault.fired.Load() {
				t.Fatal("expected to defer the resume")
			}
			want, count, turns, calls := store.AgentRunAwaiting, 2, 4, 3
			switch mode {
			case "stop":
				_, err := db.repo.CancelAgentRun(ctx, run.ID)
				personalCheck(t, err)
				want, count = store.AgentRunCanceled, 1
			case "invalid":
				turns, calls = info.TurnsBefore, 0
			}
			h.s.sweepWorkerChatWorkspace(ctx, db.key, time.Now())
			if mode == "retry" {
				second := failSettingsRead(ctx, ".AgentRunState", store.ErrStoredValueInvalid)
				h.s.resumeWorkerChat(second, waiting, info)
				if !second.fired.Load() {
					t.Fatal("second sweep missed the budget read")
				}
			}
			parent, err := db.repo.AgentRun(ctx, run.ID)
			if err != nil || parent.Status != want {
				t.Fatalf("parent status %s, want %s: %v", parent.Status, want, err)
			}
			runs, err := db.repo.SessionAgentRuns(ctx, db.key, run.SessionID, 10)
			if err != nil || len(runs) != count {
				t.Fatal("unexpected run count", len(runs), err)
			}
			for _, child := range runs {
				if child.ID != run.ID {
					next, ok := workerChatInfo(child)
					if !ok || child.Status != store.AgentRunQueued || next.TurnsBefore != turns || h.s.workerChatBudget(ctx, child).calls != calls {
						t.Fatal("resume did not inherit the reply budget")
					}
				}
			}
		})
	}
}

func runReadLoop(t *testing.T) (*scaleDatabase, *server, domain.Loop) {
	t.Helper()
	db := newScaleDatabase(t)
	s := newEventLoopServer(db.repo)
	cleanupTestServer(t, s)
	ctx, id := t.Context(), idgen.New("loop-")
	loop := domain.Loop{ID: id, OwnerID: db.bootstrap(t).Viewer.ID, Level: "workspace", Status: "published", Enabled: true, Instructions: "Summarize changes."}
	personalCheck(t, db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "loop.created", id, nil, func(d *domain.Bootstrap) error {
		d.Loops = append(d.Loops, loop)
		return nil
	}))
	return db, s, loop
}

func TestWorkerLoopRetriesConcurrencyRead(t *testing.T) {
	db, s, loop := runReadLoop(t)
	ctx, id := t.Context(), loop.ID
	fault := refuseQuery(ctx, ".RunningLoopRuns")
	if err := s.reserveWorkerLoopRun(fault, db.key, s.loopLimits(), nil); err == nil || !fault.fired.Load() {
		t.Fatal("a failed count should defer admission")
	}
	trigger := loopTrigger{Kind: "manual"}
	run, err := s.startLoopRun(ctx, db.key, id, trigger, "")
	personalCheck(t, err)
	s.agent.WorkerClaimTimeout = time.Nanosecond
	s.reconcileLoopRuns(ctx, false)
	if saved, err := db.repo.LoopRun(ctx, db.key, run.ID); err != nil || saved.Status != "failed" || saved.FailureReason != "unavailable" || saved.Error != workerChatNoWorker {
		t.Error("claim timeout", saved.Status, saved.FailureReason, err)
	}
	prev := domain.LoopRun{ID: idgen.New("run-"), LoopID: id, Status: "running", StartedAt: time.Now().UTC()}
	personalCheck(t, db.repo.CreateLoopRun(ctx, db.key, prev, store.LoopRunLease{}))
	fault = failSettingsRead(ctx, ".LoopRun", store.ErrDatabaseUnavailable)
	if err := s.reserveWorkerLoopRun(fault, db.key, s.loopLimits(), &prev); !errors.Is(err, store.ErrEventReceiversUnavailable) || !fault.fired.Load() {
		t.Fatal("expected a deferred start", err)
	}
	const update = "UPDATE loop_run_records SET data=? WHERE workspace_key=? AND id=?"
	metadataReloadSourceExec(t, db, update, []byte(`{"status":"running","id":false}`), db.key, prev.ID)
	if run, err := s.startLoopRun(ctx, db.key, id, trigger, ""); err != nil || run.Status != "running" {
		t.Fatal("retry", run.Status, err)
	}
}

func TestWorkerLoopRetriesPromptIssue(t *testing.T) {
	db, s, loop := runReadLoop(t)
	s.authDisabled = true
	data := db.bootstrap(t)
	ctx := store.WithDeliveryWorkspace(t.Context(), data.Workspace.ID)
	trigger := loopTrigger{Kind: "event", EntityType: "issue", EntityID: data.Issues[0].ID}
	record, err := s.startLoopRun(t.Context(), db.key, loop.ID, trigger, "")
	personalCheck(t, err)
	lane, _ := store.AgentRunPriority(store.AgentRunKindLoop)
	claims, err := db.repo.ClaimAgentRuns(t.Context(), store.AgentRunClaim{Owner: "worker", Free: map[int]int{lane: 1}})
	if err != nil || len(claims) != 1 || claims[0].SessionID != record.ID {
		t.Fatal("claim", len(claims), err)
	}
	run := claims[0]
	info, ok := workerLoopInfo(run)
	if !ok {
		t.Fatal("missing loop payload")
	}
	fault := failSettingsRead(ctx, ".IssueRecord", store.ErrDatabaseUnavailable)
	prompt, failure := s.workerLoopPayload(fault, run, info)
	if !fault.fired.Load() || failure != "" || prompt == nil || !strings.Contains(prompt.System, data.Issues[0].Identifier) {
		t.Fatal("expected the triggering issue after retry", failure)
	}
	attempt := store.WithDeliveryWorkspace(refuseWorkerRead(t, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", ""), data.Workspace.ID)
	if prompt, failure := s.workerLoopPayload(attempt, run, info); attempt.Err() == nil || prompt != nil || failure != "" {
		t.Fatal("canceled request settled setup", failure)
	}
	if state, err := s.readWorkerLoopState(ctx, run.ID); err != nil || state.FailReason != "" {
		t.Fatal("canceled request saved a failure", err)
	}
	missing := info
	missing.Trigger.EntityID = idgen.New("missing-")
	if prompt, failure := s.workerLoopPayload(ctx, run, missing); prompt == nil || failure != "" || strings.Contains(prompt.System, "Triggering issue:") {
		t.Fatal("expected an empty issue context", failure)
	}
	outage := ctx
	for i := 0; i <= s.loopLimits().RetryAttempts; i++ {
		outage = failSettingsRead(outage, ".IssueRecord", store.ErrDatabaseUnavailable)
	}
	if prompt, failure := s.workerLoopPayload(outage, run, info); prompt != nil || failure == "" {
		t.Fatal("expected setup to stop after retries")
	}
	if state, err := s.readWorkerLoopState(ctx, run.ID); err != nil || state.FailReason != "unavailable" {
		t.Fatal("issue outage", state.FailReason, err)
	}
	_, err = db.repo.CancelAgentRun(ctx, run.ID)
	personalCheck(t, err)
	finished, err := db.repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Status: store.AgentRunFailed, Attempt: run.Attempts}, time.Now())
	if err != nil || finished.Status != store.AgentRunCanceled {
		t.Fatal("stop", finished.Status, err)
	}
	s.finishWorkerLoopRun(ctx, finished, info, finished.Status, finished.Error)
	if saved, err := db.repo.LoopRun(ctx, db.key, record.ID); err != nil || saved.Status != "cancelled" {
		t.Fatal("stop should win over setup failure", saved.Status, err)
	}
}

func runReadAnchor(t *testing.T) (*scaleDatabase, *server, domain.AgentTask) {
	t.Helper()
	db, h, data := workerReadDatabase(t)
	ctx, s := t.Context(), h.s
	s.coding = &codingServices{service: coding.NewService(coding.Options{Store: s.codingStore()})}
	id := idgen.New("session-")
	task := domain.AgentTask{ID: "task-" + id, WorkspaceKey: db.key, AppUserID: "agent", CreatorID: data.Viewer.ID, CodingSessionID: id, Status: "active"}
	session := domain.CodingSession{ID: id, WorkspaceKey: db.key, AgentSessionID: task.ID, CreatorID: task.CreatorID, Phase: domain.CodingPhaseRunning, CreatedAt: time.Now().UTC()}
	if _, created, err := db.repo.CreateCodingSession(ctx, session, task, ""); err != nil || !created {
		t.Fatal("create", created, err)
	}
	task, err := db.repo.AgentTask(ctx, db.key, task.ID)
	personalCheck(t, err)
	return db, s, task
}

func TestCodingAnchorRetriesPhaseRead(t *testing.T) {
	db, _, task := runReadAnchor(t)
	ctx := t.Context()
	var err error
	appendActivity := func(ctx context.Context, kind string) {
		t.Helper()
		task, err = db.repo.AppendAgentActivity(ctx, db.key, task.ID, task.Version, domain.AgentActivity{ActorID: task.AppUserID, Type: kind, Body: "Update"})
		if err != nil {
			t.Fatal(kind, err)
		}
	}
	for _, kind := range []string{"response", "elicitation"} {
		appendActivity(ctx, kind)
		fault := failSettingsRead(ctx, ".codingAnchorPhase", store.ErrDatabaseUnavailable)
		appendActivity(fault, "action")
		if !fault.fired.Load() || task.Status != "active" {
			t.Fatal("phase not recovered")
		}
	}
	appendActivity(ctx, "response")
	metadataReloadSourceExec(t, db, "DELETE FROM coding_sessions WHERE workspace_key=? AND id=?", db.key, task.CodingSessionID)
	lookups := 0
	observed := store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "SELECT phase FROM coding_sessions") {
			lookups++
		}
	})
	if _, err := db.repo.AppendAgentActivity(observed, db.key, task.ID, task.Version, domain.AgentActivity{Type: "action"}); !errors.Is(err, store.ErrIssueVersion) || lookups != 1 {
		t.Fatal("missing anchor", lookups, err)
	}
}

func TestCodingAnchorRetriesStopRead(t *testing.T) {
	db, s, task := runReadAnchor(t)
	ctx, id := t.Context(), task.CodingSessionID
	stop := domain.AgentActivity{Type: "prompt", Signal: "stop", ActorID: task.CreatorID}
	task, err := db.repo.AppendAgentActivity(ctx, db.key, task.ID, task.Version, stop)
	personalCheck(t, err)
	fault := failSettingsRead(ctx, ".CodingSessionByAgentSession", store.ErrDatabaseUnavailable)
	s.codingAnchorActivity(fault, task, stop)
	current, err := db.repo.CodingSession(ctx, db.key, id)
	if !fault.fired.Load() || err != nil || !current.StopRequested {
		t.Fatal("stop not recorded", err)
	}
	if _, err := db.repo.AppendAgentActivity(ctx, db.key, task.ID, task.Version, domain.AgentActivity{Type: "action"}); !errors.Is(err, store.ErrIssueVersion) {
		t.Fatal("stopped task reopened", err)
	}
}

func TestCodingDecisionReadRecovery(t *testing.T) {
	for _, failure := range []string{"anchor", "settings", "decision"} {
		t.Run(failure, func(t *testing.T) {
			db, h, data := workerReadDatabase(t)
			ctx, s, owner := t.Context(), h.s, data.Viewer
			if failure == "settings" {
				personalCheck(t, db.repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(ctx), "workspaceSettings"), db.key, "test.settings", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.CodingAgentSettings.Model = strings.Repeat("selected coding model ", 16000)
					return nil
				}))
				view, err := db.repo.BoundedMetadataViewForWorkspacesForTesting(ctx, db.key)
				personalCheck(t, err)
				s = &server{store: view, authDisabled: true}
				_, _, err = view.WorkspaceMetadataFieldsScoped(ctx, db.key, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "workspaceSettings", ID: "codingAgentSettings"}}}, "workspaceSettings")
				if !errors.Is(err, store.ErrMetadataPageBudget) {
					t.Fatal("expected unreadable starter settings", err)
				}
			}
			s.coding = &codingServices{}
			s.coding.config.Enabled = true
			s.coding.service = coding.NewService(coding.Options{Config: s.coding.config, Store: s.codingStore()})
			id := idgen.New("session-")
			task := domain.AgentTask{ID: "task-" + id, WorkspaceKey: db.key, ResourceType: codingAnchorAgentChat, AppUserID: "agent", CreatorID: owner.ID, CodingSessionID: id, Status: "awaitingInput"}
			session := domain.CodingSession{ID: id, WorkspaceKey: db.key, AgentSessionID: task.ID, CreatorID: owner.ID, Source: domain.CodingSourceAgentChat, State: domain.CodingSessionAwaitingInput, Phase: domain.CodingPhaseAwaitingApproval, ApprovalState: "required", CreatedAt: time.Now().UTC()}
			if _, created, err := db.repo.CreateCodingSession(ctx, session, task, ""); err != nil || !created {
				t.Fatal("create", created, err)
			}
			task, err := db.repo.AgentTask(ctx, db.key, task.ID)
			personalCheck(t, err)
			ctx = context.WithValue(ctx, workspaceKeyContextKey{}, db.key)
			ctx = context.WithValue(ctx, authUserContextKey{}, owner)
			answer := codingRejectValuePrefix + id
			post := func(ctx context.Context) *httptest.ResponseRecorder {
				body := fmt.Sprintf(`{"type":"prompt","expectedVersion":%d,"body":%q}`, task.Version, answer)
				r := httptest.NewRequestWithContext(ctx, "POST", "/api/agent-tasks/"+task.ID+"/activities", strings.NewReader(body))
				r.SetPathValue("id", task.ID)
				w := httptest.NewRecorder()
				s.appendApplicationAgentActivity(w, r)
				return w
			}
			switch failure {
			case "anchor":
				fault := failRoleRead(ctx, "CodingSessionByAgentSession")
				w := post(fault)
				current, err := db.repo.AgentTask(ctx, db.key, task.ID)
				if !fault.fired.Load() || w.Code != 503 || err != nil || current.Version != task.Version {
					t.Fatalf("anchor failed=%v HTTP %d version=%d err=%v", fault.fired.Load(), w.Code, current.Version, err)
				}
			case "decision":
				fault := failSettingsRead(ctx, ".CodingSession", store.ErrDatabaseUnavailable)
				w := post(fault)
				current, err := db.repo.AgentTask(ctx, db.key, task.ID)
				if !fault.fired.Load() || w.Code != 409 || !strings.Contains(w.Body.String(), "Reply saved") || err != nil || current.Version != task.Version+1 || current.Prompt != answer {
					t.Fatalf("decision failed=%v HTTP %d version=%d err=%v", fault.fired.Load(), w.Code, current.Version, err)
				}
			}
			w := post(ctx)
			current, err := db.repo.CodingSession(ctx, db.key, id)
			if w.Code != 200 || err != nil || current.ApprovalState != coding.ApprovalRejected || current.ApprovedBy != owner.ID {
				t.Fatalf("HTTP %d state=%s err=%v", w.Code, current.ApprovalState, err)
			}
			items, err := db.repo.AgentActivities(ctx, db.key, task.ID, paddedVersion(task.Version))
			personalCheck(t, err)
			prompts := 0
			for _, item := range items {
				if item.Type == "prompt" {
					prompts++
				}
			}
			if prompts != 1 {
				t.Fatalf("saved %d prompts", prompts)
			}
		})
	}
}

func savedLocalReply(t *testing.T) (*chatWorkflowFixture, *chatDMReplyLease) {
	t.Helper()
	f, db, _ := savedReplyCard(t, "answer")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	ctx, closeRead := beginMetadataOutputReads(ctx)
	t.Cleanup(closeRead)
	jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
	if err != nil || len(jobs) != 1 {
		t.Fatal("claim", len(jobs), err)
	}
	l := &chatDMReplyLease{s: f.s, ctx: ctx, cancel: cancel, job: jobs[0]}
	personalCheck(t, json.Unmarshal(l.job.Payload, &l.payload))
	return f, l
}

func TestChatDMRetriesSavedAnswerRead(t *testing.T) {
	f, l := savedLocalReply(t)
	fault := failSettingsRead(l.ctx, ".ReadAgentConversation", store.ErrDatabaseUnavailable)
	l.ctx = fault
	if err := f.s.processChatDMReplyJob(l); !fault.fired.Load() || !errors.Is(err, store.ErrDatabaseUnavailable) || len(f.patched) != 0 || l.payload.Final != nil {
		t.Fatal("expected to defer the card", err)
	}
	personalCheck(t, f.s.processChatDMReplyJob(l))
	if view := l.payload.Final; view == nil || view.Status != "done" || view.Text != "First answer" || view.Retry != "" {
		t.Fatal("missing saved answer")
	}
}

func TestChatGroupRetriesTranscriptRead(t *testing.T) {
	f, l := savedLocalReply(t)
	const root = "question"
	f.s.chatGroupUpdateThread(l.ctx, f.record, root, true, func(thread *chatGroupThread) {
		thread.add(chatGroupLine{MessageID: root, Text: "Question"})
	})
	mention := failSettingsRead(l.ctx, ".GetChatAction", store.ErrDatabaseUnavailable)
	f.s.chatGroupUpdateThread(mention, f.record, root, true, func(*chatGroupThread) {
		t.Fatal("must read the existing transcript before adding a mention")
	})
	if !mention.fired.Load() {
		t.Fatal("missed the transcript read")
	}
	dm := chatDMRequest{record: f.record, identity: f.identity, command: l.payload.Command, group: &chatGroupReply{ChatID: chatDMTestChat, Root: root}}
	fault := failSettingsRead(l.ctx, ".GetChatAction", store.ErrDatabaseUnavailable)
	l.ctx = fault
	view := chatDMReplyView{Status: "done", Text: "First answer"}
	if err := f.s.chatDMDeliverReplyFinal(l, dm, view); !fault.fired.Load() || !errors.Is(err, store.ErrDatabaseUnavailable) || l.payload.Final == nil {
		t.Fatal("expected to retry the saved card", err)
	}
	for range 2 {
		personalCheck(t, f.s.chatDMDeliverReplyFinal(l, dm, view))
	}
	thread, err := f.s.chatGroupThreadFor(t.Context(), f.record, root)
	if err != nil || len(thread.Lines) != 2 || thread.Lines[0].MessageID != root || thread.Lines[1].MessageID != l.payload.CardID || thread.Lines[1].Text != view.Text {
		t.Fatal("expected one question and one answer", err)
	}
}
