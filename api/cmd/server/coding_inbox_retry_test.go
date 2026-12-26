package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type retryInboxStore struct {
	coding.CoreStore
	grant            coding.SandboxGrant
	saveErr, markErr error
	afterCount       func()
}

func (r *retryInboxStore) AuthenticateSandboxToken(context.Context, string) (coding.SandboxGrant, error) {
	return r.grant, nil
}

func (r *retryInboxStore) UpdateCodingSession(ctx context.Context, workspace, id string, mutate func(*domain.CodingSession) error) (domain.CodingSession, error) {
	if r.saveErr != nil {
		return domain.CodingSession{}, r.saveErr
	}
	return r.CoreStore.UpdateCodingSession(ctx, workspace, id, mutate)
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
	for _, action := range []string{"restart", "startOver"} {
		t.Run(action, func(t *testing.T) {
			r, svc, id, seq := setup(t, domain.CodingPhaseDone)
			if err := r.MarkCodingInboxDelivered(ctx, id, seq, time.Now()); err != nil {
				t.Fatal(err)
			}
			restart := func() error {
				if action == "startOver" {
					_, err := svc.StartOver(ctx, ws, id, f.data.Viewer.ID, "test-model")
					return err
				}
				_, err := svc.Restart(ctx, ws, id, f.data.Viewer.ID, false)
				return err
			}
			// Let the other request finish after both have read the same empty queue.
			r.afterCount = func() {
				if err := restart(); err != nil {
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
