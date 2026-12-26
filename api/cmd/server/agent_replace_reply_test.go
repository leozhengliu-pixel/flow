package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestAgentReplacedReplySaves(t *testing.T) {
	f, r, session, reply := agentViewChangeReply(t)
	s := f.service
	chat := f.host.URL + "/api/agent/sessions/" + session.ID
	load := func() domain.AgentSession {
		return authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, f.data.Workspace.URLKey, http.StatusOK)
	}
	if err := s.appendAgentSessionMessage(r, session.ID, agentMessageInput{Message: "Plan"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"finished", "stopped", "first snapshot", "same text", "removed", "new reply"} {
		t.Run(name, func(t *testing.T) {
			before := load()
			question := before.Messages[0]
			run := r.WithContext(context.WithValue(r.Context(), agentReplyParentKey{}, agentReplyParent(before)))
			live := s.startAgentLiveReply(run, session.ID, session.UserID, reply.ID, reply.CreatedAt)
			defer live.release()
			snapshot := reply
			snapshot.Status, snapshot.UpdatedAt = agentMessageStreaming, &reply.CreatedAt
			if name == "finished" || name == "stopped" || name == "removed" {
				live.write(snapshot)
				if got := load(); len(got.Messages) != 2 || got.Messages[1].ID != reply.ID {
					t.Fatalf("missing streaming reply: %+v", got.Messages)
				}
			}
			if name == "removed" {
				if err := s.mutateAgentConversation(r, session.ID, "agent.message_updated", nil, false, func(chat *domain.AgentSession) (*domain.AgentActivity, error) {
					chat.Messages = chat.Messages[:1]
					return nil, nil
				}); err != nil {
					t.Fatal(err)
				}
			} else if err := s.replaceAgentSessionMessage(r, session.ID, question.ID, agentMessageEdit{Message: question.Content}); err != nil {
				t.Fatal(err)
			}
			if name == "new reply" {
				next := reply
				next.ID = "next"
				current := load()
				nextRun := r.WithContext(context.WithValue(r.Context(), agentReplyParentKey{}, agentReplyParent(current)))
				if _, err := s.persistAgentCompletion(nextRun, current, next); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "stopped":
				_, _ = s.persistAgentFailure(run, before, reply.ID, "", nil, reply.CreatedAt, "", context.Canceled)
			case "first snapshot":
				live.write(snapshot)
			default:
				_, _ = s.persistAgentCompletion(run, before, reply)
			}
			got := load()
			if name == "new reply" {
				if len(got.Messages) != 2 || got.Messages[1].ID != "next" {
					t.Fatalf("expected only the new reply: %+v", got.Messages)
				}
				return
			}
			if len(got.Messages) != 1 || got.Messages[0].ID != question.ID {
				t.Fatalf("expected only the question: %+v", got.Messages)
			}
		})
	}
}

func TestAgentReplacementStopsReply(t *testing.T) {
	f, r, session, reply := agentViewChangeReply(t)
	s, key := f.service, f.data.Workspace.URLKey
	runID := newWorkerChatRunID()
	workerID := "agent_message_" + runID
	payload, err := json.Marshal(map[string]any{"chat": workerChatRunInfo{MessageID: workerID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.EnqueueAgentRun(t.Context(), store.AgentRunInput{ID: runID, WorkspaceKey: key, SessionID: session.ID, Kind: store.AgentRunKindChat, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := s.mutateAgentConversation(r, session.ID, "agent.message_updated", nil, false, func(chat *domain.AgentSession) (*domain.AgentActivity, error) {
		chat.Messages = []domain.AgentMessage{
			{ID: "question", Role: "user", Content: "Plan", CreatedAt: reply.CreatedAt},
			{ID: workerID, Role: "assistant", Status: agentMessageStreaming, CreatedAt: reply.CreatedAt},
			{ID: reply.ID, Role: "assistant", Status: agentMessageStreaming, CreatedAt: reply.CreatedAt},
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	stopped := false
	s.agentRuns.Store(session.ID, &agentRun{workspace: key, messageID: reply.ID, cancel: func() { stopped = true }})
	defer s.agentRuns.Delete(session.ID)
	if err := s.replaceAgentSessionMessage(r, session.ID, "question", agentMessageEdit{Message: "Retry"}); err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Error("expected the replaced local reply to stop")
	}
	if run, err := s.store.AgentRun(t.Context(), runID); err != nil || run.Status != store.AgentRunCanceled {
		t.Errorf("replaced worker run status %q, err %v", run.Status, err)
	}
	nextStopped := false
	s.agentRuns.Store(session.ID, &agentRun{workspace: key, messageID: "next", cancel: func() { nextStopped = true }})
	stop, _ := json.Marshal(agentForwardedAnswer{Kind: "stop", ID: reply.ID, SessionID: session.ID, UserID: session.UserID})
	s.receiveForwardedAgentAnswer(key, domain.RealtimeEvent{Payload: stop})
	if nextStopped {
		t.Error("a previous reply's stop reached the new reply")
	}
	stop, _ = json.Marshal(agentForwardedAnswer{Kind: "stop", ID: "next", SessionID: session.ID, UserID: session.UserID})
	s.receiveForwardedAgentAnswer(key, domain.RealtimeEvent{Payload: stop})
	if !nextStopped {
		t.Error("expected a matching forwarded stop to reach the reply")
	}
}
