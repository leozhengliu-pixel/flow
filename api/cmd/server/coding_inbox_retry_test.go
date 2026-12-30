package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type retryInboxStore struct {
	coding.CoreStore
	grant                             coding.SandboxGrant
	saveErr, markErr, enqueueErr      error
	afterCount, afterRead, beforeSave func()
}

func (r *retryInboxStore) AuthenticateSandboxToken(context.Context, string) (coding.SandboxGrant, error) {
	return r.grant, nil
}

func (r *retryInboxStore) UndeliveredCodingInbox(ctx context.Context, id string) ([]coding.InboxItem, error) {
	items, err := r.CoreStore.UndeliveredCodingInbox(ctx, id)
	if run := r.afterRead; run != nil {
		r.afterRead = nil
		run()
	}
	return items, err
}

func (r *retryInboxStore) UpdateCodingSession(ctx context.Context, workspace, id string, mutate func(*domain.CodingSession) error) (domain.CodingSession, error) {
	if r.saveErr != nil {
		return domain.CodingSession{}, r.saveErr
	}
	return r.CoreStore.UpdateCodingSession(ctx, workspace, id, mutate)
}

func (r *retryInboxStore) RestartCodingSession(ctx context.Context, session domain.CodingSession, item coding.InboxItem) (domain.CodingSession, error) {
	if run := r.beforeSave; run != nil {
		r.beforeSave = nil
		run()
	}
	if r.saveErr != nil {
		return session, r.saveErr
	}
	if r.enqueueErr != nil && item.Turn != nil {
		return session, r.enqueueErr
	}
	return r.CoreStore.RestartCodingSession(ctx, session, item)
}

func (r *retryInboxStore) MarkCodingInboxDelivered(ctx context.Context, id string, seq int64, at time.Time) error {
	if r.markErr != nil {
		return r.markErr
	}
	return r.CoreStore.MarkCodingInboxDelivered(ctx, id, seq, at)
}

func (r *retryInboxStore) PendingCodingTurns(ctx context.Context, id string) (int, error) {
	n, err := r.CoreStore.PendingCodingTurns(ctx, id)
	if run := r.afterCount; run != nil && n == 0 && err == nil {
		r.afterCount = nil
		run()
	}
	return n, err
}

func TestCodingPromptReceipt(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ws, user := f.data.Workspace.URLKey, f.data.Viewer
		ctx := context.WithValue(workspaceFixtureContext(t.Context()), authUserContextKey{}, user)
		id := idgen.New("session_")
		anchor := domain.AgentTask{ID: idgen.New("task_"), WorkspaceKey: ws, Status: "pending", CodingSessionID: id}
		session := domain.CodingSession{ID: id, WorkspaceKey: ws, AgentSessionID: anchor.ID, CreatorID: user.ID, SandboxID: "sandbox", Phase: domain.CodingPhaseRunning, CreatedAt: time.Now().UTC()}
		r := &retryInboxStore{CoreStore: f.service.codingStore()}
		if _, created, err := r.CreateCodingSession(ctx, session, anchor, ""); err != nil || !created {
			t.Fatalf("create session: %v %v", created, err)
		}
		s := &server{store: repo, authDisabled: true, coding: &codingServices{service: coding.NewService(coding.Options{Store: r})}}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/coding/sessions/{id}/prompt", s.promptCodingSession)
		handler := s.withHTTPCreateReceipts(mux, mux)
		send := func(ctx context.Context, key string, status, count int) {
			t.Helper()
			req := httptest.NewRequestWithContext(ctx, "POST", "/api/coding/sessions/"+id+"/prompt", strings.NewReader(`{"prompt":"Continue"}`))
			req.Header.Set("X-Workspace-Key", ws)
			req.Header.Set("Idempotency-Key", key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			items, err := repo.CodingInbox(t.Context(), id, 0)
			if err != nil || w.Code != status || len(items) != count {
				t.Fatalf("got %d with %d turns, want %d with %d: %v", w.Code, len(items), status, count, err)
			}
		}
		fault := failSettingsRead(ctx, ".CodingSession", syscall.ECONNRESET)
		fault.caller = "Prompt"
		send(fault, "read", 500, 0)
		if !fault.fired.Load() {
			t.Fatal("expected prompt session read")
		}
		send(ctx, "read", 200, 1)
		send(ctx, "read", 200, 1)
		r.saveErr = syscall.ECONNRESET
		send(ctx, "update", 500, 2)
		r.saveErr = nil
		send(ctx, "update", 503, 2)
	}
}

func TestCodingInboxRetry(t *testing.T) {
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	setup := func(t *testing.T, phase domain.CodingSessionPhase) (*retryInboxStore, *coding.Service, string, int64) {
		t.Helper()
		id := idgen.New("session_")
		anchor := domain.AgentTask{ID: idgen.New("task_"), WorkspaceKey: ws, Status: "pending", CodingSessionID: id}
		session := domain.CodingSession{ID: id, WorkspaceKey: ws, AgentSessionID: anchor.ID, CreatorID: f.data.Viewer.ID, SandboxID: "sandbox", Phase: phase, CreatedAt: time.Now().UTC()}
		r := &retryInboxStore{CoreStore: f.service.codingStore(), grant: coding.SandboxGrant{WorkspaceKey: ws, SessionID: id, SandboxID: session.SandboxID}}
		if _, created, err := r.CreateCodingSession(ctx, session, anchor, ""); err != nil || !created {
			t.Fatalf("create session: %v %v", created, err)
		}
		seq, err := r.EnqueueCodingInbox(ctx, ws, id, coding.InboxItem{Kind: coding.InboxTurn, Turn: &coding.Turn{ID: "turn", Prompt: "Check the build"}})
		if err != nil {
			t.Fatal(err)
		}
		return r, coding.NewService(coding.Options{Store: r, Workspaces: codingWorkspaces{f.service}}), id, seq
	}
	t.Run("signalPages", func(t *testing.T) {
		r, svc, id, after := setup(t, domain.CodingPhaseIdle)
		for range 101 {
			if _, err := r.EnqueueCodingInbox(ctx, ws, id, coding.InboxItem{Kind: coding.InboxSignal, Signal: "continue"}); err != nil {
				t.Fatal(err)
			}
		}
		for _, want := range []int{100, 1, 0} {
			reply, err := svc.Inbox(ctx, coding.SandboxTokenPrefix+id, after, 0)
			if err != nil || len(reply.Items) != want {
				t.Fatalf("after %d got %d signals, want %d: %v", after, len(reply.Items), want, err)
			}
			for _, item := range reply.Items {
				if item.Seq <= after || item.Kind != coding.InboxSignal {
					t.Fatalf("unexpected signal at %d after %d", item.Seq, after)
				}
				after = item.Seq
			}
		}
	})
	for _, action := range []string{"restart", "startOver", "rollback"} {
		t.Run("atomic/"+action, func(t *testing.T) {
			r, svc, id, seq := setup(t, domain.CodingPhaseDone)
			if err := r.MarkCodingInboxDelivered(ctx, id, seq, time.Now()); err != nil {
				t.Fatal(err)
			}
			before, err := r.CodingSession(ctx, ws, id)
			if err != nil {
				t.Fatal(err)
			}
			var published atomic.Bool
			repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				if event.Type != "coding_session.updated" || event.AggregateID != id || published.Swap(true) {
					return
				}
				items, err := r.UndeliveredCodingInbox(ctx, id)
				if err != nil || len(items) == 0 || items[0].Turn == nil || items[0].Turn.Kind != coding.TurnRestart {
					t.Errorf("first turn at publication: %+v %v", items, err)
				}
			})
			defer repo.SetRealtimeSink(nil)
			write, cancel := context.WithCancel(ctx)
			defer cancel()
			steps := 0
			done := make(chan error, 1)
			write = store.WithSQLStatementObserver(write, func(q string) {
				if !strings.HasPrefix(q, "UPDATE coding_sessions SET") && !strings.HasPrefix(q, "INSERT INTO coding_session_inbox") {
					return
				}
				steps++
				if steps != 2 {
					return
				}
				if action == "rollback" {
					cancel()
					return
				}
				// Submit a second tab's turn while the first write is still in progress.
				inserting := make(chan struct{})
				go func() {
					follow := store.WithSQLStatementObserver(ctx, func(q string) {
						if strings.HasPrefix(q, "INSERT INTO coding_session_inbox") {
							select {
							case <-inserting:
							default:
								close(inserting)
							}
						}
					})
					_, err := svc.Prompt(follow, ws, id, coding.PromptInput{ActivityID: "next", Prompt: "Follow up"})
					done <- err
				}()
				select {
				case <-inserting:
				case err := <-done:
					t.Fatalf("follow-up ended before insert: %v", err)
				}
			})
			if action == "startOver" {
				_, err = svc.StartOver(write, ws, id, f.data.Viewer.ID, "test-model")
			} else {
				_, err = svc.Restart(write, ws, id, f.data.Viewer.ID, false)
			}
			if steps < 2 {
				t.Fatalf("expected both writes: %v", err)
			}
			if action == "rollback" {
				after, readErr := r.CodingSession(ctx, ws, id)
				n, countErr := r.PendingCodingTurns(ctx, id)
				if err == nil || published.Load() || readErr != nil || countErr != nil || after.Version != before.Version || after.Phase != before.Phase || n != 0 {
					t.Fatalf("rollback: save=%v published=%v read=%v count=%v phase=%s version=%d pending=%d", err, published.Load(), readErr, countErr, after.Phase, after.Version, n)
				}
				return
			}
			if followErr := <-done; err != nil || followErr != nil || !published.Load() {
				t.Fatalf("restart=%v follow-up=%v published=%v", err, followErr, published.Load())
			}
			items, err := r.UndeliveredCodingInbox(ctx, id)
			if err != nil || len(items) != 2 || items[0].Turn == nil || items[0].Turn.Kind != coding.TurnRestart || items[1].Turn == nil || items[1].Turn.ID != "next" {
				t.Fatalf("turn order: %+v %v", items, err)
			}
		})
	}
	for _, phase := range []domain.CodingSessionPhase{domain.CodingPhaseStarting, domain.CodingPhaseIdle} {
		t.Run(string(phase), func(t *testing.T) {
			r, svc, id, seq := setup(t, phase)
			token := coding.SandboxTokenPrefix + id
			read := func() (*coding.Turn, error) {
				if phase == domain.CodingPhaseStarting {
					boot, err := svc.Bootstrap(ctx, token, 0)
					return boot.Turn, err
				}
				reply, err := svc.Inbox(ctx, token, 0, 0)
				if err != nil || len(reply.Items) != 1 || reply.Items[0].Seq != seq {
					return nil, err
				}
				return reply.Items[0].Turn, nil
			}
			r.saveErr = errors.New("session save failed")
			if _, err := read(); !errors.Is(err, r.saveErr) {
				t.Fatalf("save error: %v", err)
			}
			if n, err := r.PendingCodingTurns(ctx, id); err != nil || n != 1 {
				t.Fatalf("pending before retry: %d %v", n, err)
			}
			r.saveErr = nil
			r.markErr = errors.New("delivery stamp failed")
			if _, err := read(); !errors.Is(err, r.markErr) {
				t.Fatalf("stamp error: %v", err)
			}
			if current, err := r.CodingSession(ctx, ws, id); err != nil || current.CurrentTurnID != "turn" {
				t.Fatalf("current turn before stamp: %q %v", current.CurrentTurnID, err)
			}
			r.markErr = nil
			for range 2 {
				if turn, err := read(); err != nil || turn == nil || turn.ID != "turn" {
					t.Fatalf("retry: %+v %v", turn, err)
				}
			}
			if current, err := r.CodingSession(ctx, ws, id); err != nil || current.CurrentTurnID != "turn" {
				t.Fatalf("current turn: %q %v", current.CurrentTurnID, err)
			}
			if n, err := r.PendingCodingTurns(ctx, id); err != nil || n != 0 {
				t.Fatalf("pending after delivery: %d %v", n, err)
			}
			if reply, err := svc.Inbox(ctx, token, seq, 0); err != nil || len(reply.Items) != 0 {
				t.Fatalf("past delivered cursor: %+v %v", reply, err)
			}
		})
	}
	t.Run("earlyAnswer", func(t *testing.T) {
		r, svc, id, seq := setup(t, domain.CodingPhaseStarting)
		token := coding.SandboxTokenPrefix + id
		boot, err := svc.Bootstrap(ctx, token, 0)
		if err != nil || boot.Turn == nil {
			t.Fatalf("bootstrap: %v", err)
		}
		first, err := svc.Inbox(ctx, token, 0, 0)
		if err != nil || len(first.Items) != 1 || first.Items[0].Seq != seq || first.Items[0].Turn == nil || first.Items[0].Turn.ID != boot.Turn.ID {
			t.Fatalf("first poll: %+v %v", first, err)
		}
		events := []coding.RunnerEvent{
			{ID: "started", Type: coding.EventStatus, Phase: "running", TurnID: boot.Turn.ID},
			{ID: "ask", Type: coding.EventElicitation, Body: "Which test?", TurnID: boot.Turn.ID},
		}
		if result, err := svc.Events(ctx, token, coding.EventsRequest{Events: events}); err != nil || result.Accepted != 2 {
			t.Fatalf("question: %+v %v", result, err)
		}
		session, err := svc.Prompt(ctx, ws, id, coding.PromptInput{Prompt: "Check the inbox", TurnID: "answer", AuthorID: f.data.Viewer.ID})
		if err != nil || session.Phase != domain.CodingPhaseAwaitingUser || session.CurrentTurnID != boot.Turn.ID {
			t.Fatalf("prompt: phase %s current %q %v", session.Phase, session.CurrentTurnID, err)
		}
		if held, err := svc.Inbox(ctx, token, seq, 0); err != nil || len(held.Items) != 0 {
			t.Fatalf("poll while asking: %+v %v", held, err)
		}
		if n, err := r.PendingCodingTurns(ctx, id); err != nil || n != 1 {
			t.Fatalf("pending answer: %d %v", n, err)
		}
		// Finish after the long poll reads the open turn, before it waits.
		r.afterRead = func() {
			if _, err := svc.CompleteTurn(ctx, token, boot.Turn.ID, coding.TurnCompleteRequest{Status: coding.TurnAwaitingInput}); err != nil {
				t.Fatal(err)
			}
		}
		reply, err := svc.Inbox(ctx, token, seq, 5*time.Second)
		if err != nil || len(reply.Items) != 1 || reply.Items[0].Turn == nil || reply.Items[0].Turn.ID != "answer" {
			t.Fatalf("answer after completion: %+v %v", reply, err)
		}
		if current, err := r.CodingSession(ctx, ws, id); err != nil || current.CurrentTurnID != "answer" || current.Phase != domain.CodingPhaseRunning {
			t.Fatalf("answer: phase %s current %q %v", current.Phase, current.CurrentTurnID, err)
		}
		if n, err := r.PendingCodingTurns(ctx, id); err != nil || n != 0 {
			t.Fatalf("pending after answer: %d %v", n, err)
		}
		if again, err := svc.Inbox(ctx, token, reply.Items[0].Seq, 0); err != nil || len(again.Items) != 0 {
			t.Fatalf("poll past answer: %+v %v", again, err)
		}
	})
	t.Run("stopWithPendingAnswer", func(t *testing.T) {
		r, svc, id, seq := setup(t, domain.CodingPhaseStarting)
		token := coding.SandboxTokenPrefix + id
		if _, err := svc.Bootstrap(ctx, token, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Prompt(ctx, ws, id, coding.PromptInput{Prompt: "Continue", TurnID: "answer"}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Stop(ctx, ws, id, f.data.Viewer.ID, false); err != nil {
			t.Fatal(err)
		}
		if reply, err := svc.Inbox(ctx, token, seq, 0); err != nil || len(reply.Items) != 1 || reply.Items[0].Kind != coding.InboxStop {
			t.Fatalf("stop: %+v %v", reply, err)
		}
		if n, err := r.PendingCodingTurns(ctx, id); err != nil || n != 1 {
			t.Fatalf("pending after stop: %d %v", n, err)
		}
	})
	t.Run("turnChangedDuringPoll", func(t *testing.T) {
		r, svc, id, _ := setup(t, domain.CodingPhaseIdle)
		r.afterRead = func() {
			if _, err := r.UpdateCodingSession(ctx, ws, id, func(current *domain.CodingSession) error {
				current.Phase, current.CurrentTurnID = domain.CodingPhaseAwaitingUser, "asking"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if reply, err := svc.Inbox(ctx, coding.SandboxTokenPrefix+id, 0, 0); err != nil || len(reply.Items) != 0 {
			t.Fatalf("changed turn: %+v %v", reply, err)
		}
		if n, err := r.PendingCodingTurns(ctx, id); err != nil || n != 1 {
			t.Fatalf("pending after changed turn: %d %v", n, err)
		}
	})
	for _, action := range []string{"restartAfterFailure", "startOverAfterFailure", "rejectedStartOver", "retryEmptyQueue", "legacyRestart", "restartAfterFirstPage", "latestAfterFirstPage"} {
		t.Run(action, func(t *testing.T) {
			r, svc, id, seq := setup(t, domain.CodingPhaseDone)
			if err := r.MarkCodingInboxDelivered(ctx, id, seq, time.Now()); err != nil {
				t.Fatal(err)
			}
			if action == "restartAfterFirstPage" || action == "latestAfterFirstPage" {
				for range 199 {
					signal, err := r.EnqueueCodingInbox(ctx, ws, id, coding.InboxItem{Kind: coding.InboxSignal, Signal: "continue"})
					if err != nil {
						t.Fatal(err)
					}
					if err := r.MarkCodingInboxDelivered(ctx, id, signal, time.Now()); err != nil {
						t.Fatal(err)
					}
				}
			}
			latest := &coding.Turn{ID: "latest", Prompt: "Check the release"}
			last, err := r.EnqueueCodingInbox(ctx, ws, id, coding.InboxItem{Kind: coding.InboxTurn, Turn: latest})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.MarkCodingInboxDelivered(ctx, id, last, time.Now()); err != nil {
				t.Fatal(err)
			}
			pending := func() coding.Turn {
				t.Helper()
				items, err := r.UndeliveredCodingInbox(ctx, id)
				if err != nil || len(items) != 1 || items[0].Turn == nil || items[0].Turn.Kind != coding.TurnRestart {
					t.Fatalf("pending restart: %+v %v", items, err)
				}
				return *items[0].Turn
			}
			if action == "latestAfterFirstPage" {
				if _, err := svc.Restart(ctx, ws, id, f.data.Viewer.ID, false); err != nil {
					t.Fatal(err)
				}
				if got := pending(); got.Prompt != latest.Prompt {
					t.Fatalf("latest turn: %+v", got)
				}
				return
			}
			if action == "retryEmptyQueue" {
				r.saveErr = errors.New("session save failed")
				if _, err := svc.Restart(ctx, ws, id, f.data.Viewer.ID, false); !errors.Is(err, r.saveErr) {
					t.Fatalf("restart save: %v", err)
				}
				if n, err := r.PendingCodingTurns(ctx, id); err != nil || n != 0 {
					t.Fatalf("failed save queued %d turns: %v", n, err)
				}
				r.saveErr = nil
				r.enqueueErr = errors.New("queue unavailable")
				if _, err := svc.Restart(ctx, ws, id, f.data.Viewer.ID, false); !errors.Is(err, r.enqueueErr) {
					t.Fatalf("enqueue: %v", err)
				}
				r.enqueueErr = nil
				if _, err := svc.Restart(ctx, ws, id, f.data.Viewer.ID, false); err != nil {
					t.Fatal(err)
				}
				if got := pending(); got.Prompt != latest.Prompt {
					t.Fatalf("retried restart: %+v", got)
				}
				return
			}
			// Recreate a restart left queued by a previous server before its session save failed.
			session, err := r.CodingSession(ctx, ws, id)
			if err != nil {
				t.Fatal(err)
			}
			restart := *latest
			restart.ID, restart.Kind = fmt.Sprintf("turn_%s_restart_%d", id, session.Version), coding.TurnRestart
			if action == "legacyRestart" {
				restart.ID = "turn_" + coding.NewID()
			}
			if _, err := r.EnqueueCodingInbox(ctx, ws, id, coding.InboxItem{Kind: coding.InboxTurn, Turn: &restart}); err != nil {
				t.Fatal(err)
			}
			before := pending()
			if before.Prompt != latest.Prompt {
				t.Fatalf("restart prompt: %q", before.Prompt)
			}
			if action == "startOverAfterFailure" {
				r.saveErr = errors.New("session save failed")
				if _, err := svc.StartOver(ctx, ws, id, f.data.Viewer.ID, "test-model"); !errors.Is(err, r.saveErr) {
					t.Fatalf("start over save: %v", err)
				}
				if got := pending(); got.ID != before.ID || got.Prompt != before.Prompt {
					t.Fatalf("failed save changed restart: %+v", got)
				}
				r.saveErr = nil
				write, cancel := context.WithCancel(ctx)
				defer cancel()
				write = store.WithSQLStatementObserver(write, func(q string) {
					if strings.HasPrefix(q, "UPDATE coding_sessions SET") {
						cancel()
					}
				})
				if _, err := svc.StartOver(write, ws, id, f.data.Viewer.ID, "test-model"); err == nil {
					t.Fatal("expected canceled session write")
				}
				after, err := r.CodingSession(ctx, ws, id)
				if got := pending(); err != nil || after.Version != session.Version || got.ID != before.ID || got.Prompt != before.Prompt {
					t.Fatalf("replacement rollback: version=%d turn=%+v err=%v", after.Version, got, err)
				}
			}
			if action == "rejectedStartOver" {
				r.beforeSave = func() {
					if _, err := svc.Restart(ctx, ws, id, f.data.Viewer.ID, false); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := svc.StartOver(ctx, ws, id, f.data.Viewer.ID, "test-model"); !errors.Is(err, coding.ErrConflict) {
					t.Fatalf("start over: %v", err)
				}
				if got := pending(); got.ID != before.ID || got.Prompt != before.Prompt {
					t.Fatalf("accepted restart changed: %+v", got)
				}
			} else if action == "restartAfterFailure" {
				if _, err := svc.Restart(ctx, ws, id, f.data.Viewer.ID, false); err != nil {
					t.Fatal(err)
				}
				if got := pending(); got.ID != before.ID || got.Prompt != before.Prompt {
					t.Fatalf("retried restart: %+v", got)
				}
			} else {
				if _, err := svc.StartOver(ctx, ws, id, f.data.Viewer.ID, "test-model"); err != nil {
					t.Fatal(err)
				}
				if got := pending(); got.ID == before.ID || got.Prompt != "Check the build" {
					t.Fatalf("start over: %+v", got)
				}
			}
		})
	}
	for _, action := range []string{"restart", "startOver", "restartWins", "startOverWins"} {
		t.Run(action, func(t *testing.T) {
			r, svc, id, seq := setup(t, domain.CodingPhaseDone)
			if err := r.MarkCodingInboxDelivered(ctx, id, seq, time.Now()); err != nil {
				t.Fatal(err)
			}
			restart := func() error {
				if action == "startOver" || action == "restartWins" {
					_, err := svc.StartOver(ctx, ws, id, f.data.Viewer.ID, "test-model")
					return err
				}
				_, err := svc.Restart(ctx, ws, id, f.data.Viewer.ID, false)
				return err
			}
			// Let the other request finish after both have read the same empty queue.
			r.afterCount = func() {
				var err error
				switch action {
				case "restartWins":
					_, err = svc.Restart(ctx, ws, id, f.data.Viewer.ID, false)
				case "startOverWins":
					_, err = svc.StartOver(ctx, ws, id, f.data.Viewer.ID, "test-model")
				default:
					err = restart()
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := restart(); !errors.Is(err, coding.ErrConflict) {
				t.Fatalf("second restart: %v", err)
			}
			if n, err := r.PendingCodingTurns(ctx, id); err != nil || n != 1 {
				t.Fatalf("pending restart turns: %d %v", n, err)
			}
		})
	}
}
