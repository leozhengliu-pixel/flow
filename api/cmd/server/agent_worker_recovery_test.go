package main

import (
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestWorkerChatRecoveryAfterFinish(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		key, owner := data.Workspace.URLKey, data.Viewer.ID
		for _, tc := range []struct{ status, failure, want string }{
			{store.AgentRunDone, "", agentOutcomeCompleted},
			{store.AgentRunFailed, "The request timed out.", agentOutcomeFailed},
		} {
			runID, sessionID := newWorkerChatRunID(), idgen.New("session-")
			mid, at := "agent_message_"+runID, time.Now().UTC()
			msg := domain.AgentMessage{ID: mid, Role: "assistant", Status: agentMessageStreaming, CreatedAt: at, UpdatedAt: &at,
				Parts: []domain.AgentMessagePart{{ID: mid + "_text", Type: "text", Text: "Hello", Status: "running"}}}
			if err := repo.MutateWorkspaceScoped(ctx, key, "agent.message_updated", "", nil, store.MetadataRecordScope{Fields: []string{"agentSessions"}}, func(d *domain.Bootstrap) error {
				d.AgentSessions = append(d.AgentSessions, domain.AgentSession{ID: sessionID, UserID: owner, Messages: []domain.AgentMessage{msg}, CreatedAt: at, UpdatedAt: at})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(map[string]any{"chat": workerChatRunInfo{MessageID: mid}})
			if err != nil {
				t.Fatal(err)
			}
			run, _ := startWorkerTestRun(t, h.s, h.handler, store.AgentRunInput{ID: runID, WorkspaceKey: key, SessionID: sessionID, Kind: store.AgentRunKindChat, Payload: payload}, agentRunPrincipal{Mode: agentRunModeUser, UserID: owner})
			result := map[string]string{"status": tc.status, "error": tc.failure}
			t.Run(tc.status, func(t *testing.T) {
				// Allow the run commit and refuse the reply's metadata commit.
				var attempted atomic.Bool
				repo.SetWriteCommitForTesting(t, true, func() error {
					attempted.Store(true)
					return errors.New("reply save refused")
				}, nil, false)
				h.call(t, run, "/complete", result, 200)
				if !attempted.Load() {
					t.Fatal("reply save was not attempted")
				}
			})
			stored, err := repo.AgentRun(ctx, runID)
			if open := h.s.workerChatStoredReplyStreaming(ctx, key, sessionID, owner, mid); err != nil || stored.Status != tc.status || !open {
				t.Fatalf("run %s, reply open %t: %v", stored.Status, open, err)
			}
			h.call(t, run, "/complete", result, 409)
			now := time.UnixMilli(stored.FinishedAt).Add(2 * time.Minute)
			if n := h.s.sweepWorkerChatWorkspace(ctx, key, now); n != 1 {
				t.Fatalf("swept %d replies", n)
			}
			owned, closeReply := beginIndependentMetadataOutputReads(ctx)
			final, open := h.s.workerChatStoredReply(owned, key, sessionID, owner, mid)
			if open || final.Outcome == nil || final.Outcome.Status != tc.want {
				t.Errorf("%s: reply open %t, outcome %+v", tc.status, open, final.Outcome)
			}
			loaded, err := repo.LoadAgentSessionBodies(ctx, key, domain.AgentSession{ID: sessionID, UserID: owner, Messages: []domain.AgentMessage{final}})
			if err != nil || len(loaded.Messages) != 1 {
				closeReply()
				t.Fatalf("read reply: %v", err)
			}
			reply := loaded.Messages[0]
			if reply.Content != "Hello" || (tc.failure != "" && (len(reply.Parts) == 0 || reply.Parts[len(reply.Parts)-1].Text != tc.failure)) {
				t.Errorf("%s: reply lost its text or error", tc.status)
			}
			closeReply()
			if n := h.s.sweepWorkerChatWorkspace(ctx, key, now); n != 0 {
				t.Errorf("settled %d replies again", n)
			}
		}
	}
}

func TestWorkerLoopRecoveryAfterFinish(t *testing.T) {
	ctx := t.Context()
	for _, repo := range scaleServerTestStores(t) {
		h, run := claimedWorkerLoop(t, repo)
		// Stop after saving the agent result, before finishing the loop.
		if _, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Attempt: run.Attempts, Status: store.AgentRunCanceled}, time.Now()); err != nil {
			t.Fatal(err)
		}
		h.s.reconcileLoopRuns(ctx, true)
		record, err := repo.LoopRun(ctx, run.WorkspaceKey, run.SessionID)
		if err != nil || record.Status != "cancelled" {
			t.Errorf("loop status %s: %v", record.Status, err)
		}
	}
}
