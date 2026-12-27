package main

import (
	"context"
	"encoding/json"
	"errors"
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
			if err := db.repo.ReplaceAgentRunState(ctx, waiting, workerChatBudgetKey, raw); err != nil {
				t.Fatal(err)
			}
			fault := failSettingsRead(ctx, ".AgentRunState", store.ErrDatabaseUnavailable)
			if h.s.resumeWorkerChat(fault, waiting, info) || !fault.fired.Load() {
				t.Fatal("expected to defer the resume")
			}
			want := store.AgentRunAwaiting
			if mode == "stop" {
				if _, err := db.repo.CancelAgentRun(ctx, run.ID); err != nil {
					t.Fatal(err)
				}
				want = store.AgentRunCanceled
			} else if mode == "invalid" {
				want = store.AgentRunFailed
			}
			h.s.sweepWorkerChatWorkspace(ctx, db.key, time.Now())
			parent, err := db.repo.AgentRun(ctx, run.ID)
			if err != nil || parent.Status != want {
				t.Fatalf("parent status %s, want %s: %v", parent.Status, want, err)
			}
			runs, err := db.repo.SessionAgentRuns(ctx, db.key, run.SessionID, 10)
			if err != nil || mode != "retry" && len(runs) != 1 || mode == "retry" && len(runs) != 2 {
				t.Fatal("unexpected run count", len(runs), err)
			}
			for _, child := range runs {
				if child.ID != run.ID {
					next, ok := workerChatInfo(child)
					if !ok || next.TurnsBefore != 4 || h.s.workerChatBudget(ctx, child).calls != 3 {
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
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "loop.created", id, nil, func(d *domain.Bootstrap) error {
		d.Loops = append(d.Loops, loop)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return db, s, loop
}

func TestWorkerLoopRetriesConcurrencyRead(t *testing.T) {
	db, s, loop := runReadLoop(t)
	ctx, id := t.Context(), loop.ID
	fault := refuseQuery(ctx, ".RunningLoopRuns")
	if err := s.reserveWorkerLoopRun(fault, db.key, s.loopLimits(), nil); err == nil || !fault.fired.Load() {
		t.Fatal("a failed count should defer admission")
	}
	prev := domain.LoopRun{ID: idgen.New("run-"), LoopID: id, Status: "running", StartedAt: time.Now().UTC()}
	if err := db.repo.CreateLoopRun(ctx, db.key, prev, store.LoopRunLease{}); err != nil {
		t.Fatal(err)
	}
	const update = "UPDATE loop_run_records SET data=? WHERE workspace_key=? AND id=?"
	metadataReloadSourceExec(t, db, update, []byte("{"), db.key, prev.ID)
	trigger := loopTrigger{Kind: "event", EntityType: "issue", EntityID: db.bootstrap(t).Issues[0].ID}
	if _, err := s.startLoopRun(ctx, db.key, id, trigger, ""); !errors.Is(err, store.ErrEventReceiversUnavailable) {
		t.Fatalf("expected a deferred start: %v", err)
	}
	raw, _ := json.Marshal(prev)
	metadataReloadSourceExec(t, db, update, raw, db.key, prev.ID)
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
	record := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC()}
	if _, err := s.queueLoopRunOnWorker(t.Context(), db.key, loop, trigger, record, s.loopLimits()); err != nil {
		t.Fatal(err)
	}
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
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	attempt := store.WithSQLStatementObserver(interrupted, func(query string) {
		if strings.Contains(query, " FROM issue_records ") && calledFrom(".IssueRecord") {
			cancel()
		}
	})
	if prompt, failure := s.workerLoopPayload(attempt, run, info); interrupted.Err() == nil || prompt != nil || failure != "" {
		t.Fatal("canceled request settled setup", failure)
	}
	if state, err := s.readWorkerLoopState(ctx, run.ID); err != nil || state.FailReason != "" {
		t.Fatal("canceled request saved a failure", err)
	}
	info.Trigger.EntityID = idgen.New("missing-")
	if prompt, failure := s.workerLoopPayload(ctx, run, info); prompt != nil || failure == "" {
		t.Fatal("missing issue must end setup")
	}
	if _, err := db.repo.CancelAgentRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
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

func savedLocalReply(t *testing.T) (*chatWorkflowFixture, *chatDMReplyLease) {
	t.Helper()
	f, db, _ := chatFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	ctx, closeRead := beginMetadataOutputReads(ctx)
	t.Cleanup(closeRead)
	session := domain.AgentSession{ID: "session-" + db.key, SlugID: "saved", UserID: f.identity.UserID, Messages: []domain.AgentMessage{
		{ID: "question", Role: "user", Content: "Question"},
		{ID: "answer", Role: "assistant", Content: "Saved answer"},
	}}
	personalCheck(t, db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.saved_reply", session.ID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(data.AgentSessions, session)
		return nil
	}))
	p := chatDMReplyJob{Command: chatInboundCommand{OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: "question"}, UserID: f.identity.UserID, Workspace: db.key, CardID: "saved-card", Started: true, SessionID: session.ID, MessageID: "answer"}
	raw, _ := json.Marshal(p)
	id := store.ChatRecordID(f.record.ConnectionID, "saved")
	if ok, err := db.repo.EnqueueChatJob(ctx, domain.ChatJob{ID: id, WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, Kind: chatDMReplyJobKind, DedupKey: id, Payload: raw}); err != nil || !ok {
		t.Fatal("enqueue", ok, err)
	}
	jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
	if err != nil || len(jobs) != 1 {
		t.Fatal("claim", len(jobs), err)
	}
	return f, &chatDMReplyLease{s: f.s, ctx: ctx, cancel: cancel, job: jobs[0], payload: p}
}

func TestChatDMRetriesSavedAnswerRead(t *testing.T) {
	f, l := savedLocalReply(t)
	fault := failSettingsRead(l.ctx, ".ReadAgentConversation", store.ErrDatabaseUnavailable)
	l.ctx = fault
	if err := f.s.processChatDMReplyJob(l); !fault.fired.Load() || !errors.Is(err, store.ErrDatabaseUnavailable) || len(f.patched) != 0 || l.payload.Final != nil {
		t.Fatal("expected to defer the card", err)
	}
	personalCheck(t, f.s.processChatDMReplyJob(l))
	if view := l.payload.Final; view == nil || view.Status != "done" || view.Text != "Saved answer" || view.Retry != "" {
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
	view := chatDMReplyView{Status: "done", Text: "Saved answer"}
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
