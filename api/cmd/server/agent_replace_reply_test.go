package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"
	"github.com/alicebob/miniredis/v2"
	redisserver "github.com/alicebob/miniredis/v2/server"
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
	for _, name := range []string{"finished", "stopped", "failed", "removed", "new reply"} {
		t.Run(name, func(t *testing.T) {
			before := load()
			question := before.Messages[0]
			live := s.startAgentLiveReply(r, session.ID, session.UserID, reply.ID, reply.CreatedAt)
			defer live.release()
			snapshot := reply
			snapshot.Status, snapshot.UpdatedAt = agentMessageStreaming, &reply.CreatedAt
			live.write(snapshot)
			if got := load(); len(got.Messages) != 2 || got.Messages[1].ID != reply.ID || got.Messages[1].Status != agentMessageStreaming {
				t.Fatalf("missing streaming reply: %+v", got.Messages)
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
				if _, err := s.persistAgentCompletion(r, current, next); err != nil {
					t.Fatal(err)
				}
			}
			var completed domain.AgentSession
			var err error
			switch name {
			case "stopped", "failed":
				var cause error = context.Canceled
				if name == "failed" {
					cause = context.DeadlineExceeded
				}
				completed, err = s.persistAgentFailure(r, before, reply.ID, "", nil, reply.CreatedAt, "", cause)
			default:
				completed, err = s.persistAgentCompletion(r, before, reply)
			}
			if err != nil {
				t.Errorf("expected a normal completion, got %v", err)
			}
			for _, got := range []domain.AgentSession{load(), completed} {
				if got.ID != session.ID || len(got.Messages) == 0 || got.Messages[0].ID != question.ID || got.Messages[0].UpdatedAt != nil {
					t.Fatalf("expected the original question: %+v", got.Messages)
				}
				if name == "new reply" {
					if len(got.Messages) != 2 || got.Messages[1].ID != "next" {
						t.Fatalf("expected only the new reply: %+v", got.Messages)
					}
				} else if len(got.Messages) != 1 {
					t.Fatalf("expected only the question: %+v", got.Messages)
				}
			}
		})
	}
}

func TestAgentReplacementKeepsLateToolCard(t *testing.T) {
	f, edit, session, _ := agentViewChangeReply(t)
	s, ws := f.service, f.data.Workspace.URLKey
	issues := f.host.URL + "/api/issue-records"
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, issues,
		domain.IssueCreateInput{TeamID: f.data.Teams[0].ID, Title: "Original"}, ws, http.StatusCreated)
	chat := f.host.URL + "/api/agent/sessions/" + session.ID
	if err := s.appendAgentSessionMessage(edit, session.ID, agentMessageInput{Message: "Rename " + issue.Identifier + " to Planned"}); err != nil {
		t.Fatal(err)
	}
	question := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, ws, http.StatusOK).Messages[0]

	// Start the tool once the streaming reply is visible to the editor.
	visible := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-visible:
		case <-time.After(10 * time.Second):
			t.Error("missing streaming reply")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chatToolCallSSE("rename", "save_issue", map[string]any{"id": issue.Identifier, "title": "Planned"}))
	}))
	defer provider.Close()
	s.agent = appconfig.AgentConfig{Enabled: true, BaseURL: provider.URL, Model: "flow-test", ToolsEnabled: true, WriteTools: true}
	s.agentClient = provider.Client()
	var once sync.Once
	var writes atomic.Int32
	f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "agent.message_updated" && event.AggregateID == session.ID {
			once.Do(func() { close(visible) })
		}
		// The issue is committed, and the tool has yet to return its result.
		if event.Type == "issue.updated" && event.AggregateID == issue.ID && writes.Add(1) == 1 {
			if err := s.replaceAgentSessionMessage(edit, session.ID, question.ID, agentMessageEdit{Message: "Revised"}); err != nil {
				t.Error(err)
			}
		}
	})
	defer f.repository.SetRealtimeSink(nil)
	ctx := mcpRouteContext(t.Context(), mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, chat+"/messages/stream", nil)
	writer, err := newAgentEventWriter(httptest.NewRecorder(), r.Context())
	if err != nil {
		t.Fatal(err)
	}
	completed, err := s.runAgentSession(r, session.ID, writer)
	if err != nil {
		t.Fatal(err)
	}
	title := func() string {
		return authRequest[domain.Issue](t, f.admin, http.MethodGet, issues+"/"+issue.ID, nil, ws, http.StatusOK).Title
	}
	if title() != "Planned" || writes.Load() != 1 {
		t.Fatalf("expected one saved rename, got %d writes", writes.Load())
	}
	stored := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, ws, http.StatusOK)
	for _, got := range []domain.AgentSession{completed, stored} {
		if len(got.Messages) != 2 || got.Messages[0].ID != question.ID || got.Messages[0].Content != "Revised" {
			t.Fatalf("expected the revised message and a change card, got %+v", got.Messages)
		}
		card := got.Messages[1]
		part := findAgentChangePart(t, card, "updated", "issue")
		if card.Status != "" || card.Content != "" || len(card.Parts) != 1 || !part.ToolCall.Change.Undoable || part.ToolCall.Change.EntityID != issue.ID {
			t.Fatalf("expected only the undoable rename, got %+v", card)
		}
		if _, ok := storedAgentToolCall(got, *part.ToolCall); !ok {
			t.Fatal("missing saved result for a repeat of the same call")
		}
	}
	card := stored.Messages[1]
	undo := authRequest[changeAnswer](t, f.admin, http.MethodPost, chat+"/messages/"+card.ID+"/undo", map[string]any{}, ws, http.StatusOK)
	if undo.Outcomes[card.Parts[0].ID] != "Undone" || title() != "Original" || writes.Load() != 2 {
		t.Fatalf("expected one Undo, got %v and %d writes", undo.Outcomes, writes.Load())
	}
}

func TestAgentReplacementKeepsNewAnswerWithLateCard(t *testing.T) {
	f, r, session, reply := agentViewChangeReply(t)
	s, ws := f.service, f.data.Workspace.URLKey
	if err := s.appendAgentSessionMessage(r, session.ID, agentMessageInput{Message: "Plan"}); err != nil {
		t.Fatal(err)
	}
	chat := f.host.URL + "/api/agent/sessions/" + session.ID
	load := func() domain.AgentSession {
		return authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, ws, http.StatusOK)
	}
	question := load().Messages[0]
	live := s.startAgentLiveReply(r, session.ID, session.UserID, reply.ID, reply.CreatedAt)
	defer live.release()
	snapshot := reply
	snapshot.Status, snapshot.UpdatedAt = agentMessageStreaming, &reply.CreatedAt
	snapshot.Parts = reply.Parts[1:]
	live.write(snapshot)
	if live.written == nil {
		t.Fatal("expected a saved snapshot")
	}
	if err := s.replaceAgentSessionMessage(r, session.ID, question.ID, agentMessageEdit{Message: "Revised"}); err != nil {
		t.Fatal(err)
	}
	next := domain.AgentMessage{ID: "next", Role: "assistant", Content: "New answer", CreatedAt: time.Now().UTC()}
	if _, err := s.persistAgentCompletion(r, session, next); err != nil {
		t.Fatal(err)
	}
	reply.Content = "Old answer"
	reply.Parts[0].ToolCall.Result = mustJSON(t, map[string]string{"id": reply.Parts[0].ToolCall.Change.EntityID})
	reply.Parts = append(reply.Parts, domain.AgentMessagePart{ID: "text", Type: "text", Text: reply.Content})
	for range 2 {
		if _, err := s.persistAgentCompletion(r, session, reply); err != nil {
			t.Fatal(err)
		}
	}
	got := load()
	if len(got.Messages) != 3 || got.Messages[0].Content != "Revised" || got.Messages[2].ID != next.ID || got.Messages[2].Content != next.Content {
		t.Fatalf("expected the edit, one card and the new answer, got %+v", got.Messages)
	}
	card := got.Messages[1]
	if card.Content != "" || len(card.Parts) != 1 || card.Parts[0].ID != "saved" || len(agentChangeParts(card)) != 1 {
		t.Fatalf("expected only the newly completed change, got %+v", card)
	}
	history := agentProviderHistory(got, "system", nil)
	if len(history) != 3 || history[1].Content != "Revised" || history[2].Content != next.Content {
		t.Fatal("expected the model to see only the revised conversation")
	}
}

func TestAgentReplyWithLaterQuestion(t *testing.T) {
	f, r, session, reply := agentViewChangeReply(t)
	s := f.service
	appendQuestion := func(t *testing.T, text string) {
		t.Helper()
		if err := s.appendAgentSessionMessage(r, session.ID, agentMessageInput{Message: text}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"before snapshot", "after snapshot", "without snapshot"} {
		t.Run(name, func(t *testing.T) {
			appendQuestion(t, "Plan")
			chat := f.host.URL + "/api/agent/sessions/" + session.ID
			before := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, f.data.Workspace.URLKey, http.StatusOK)
			reply.ID = "reply-" + name
			live := s.startAgentLiveReply(r, session.ID, session.UserID, reply.ID, reply.CreatedAt)
			defer live.release()
			snapshot := reply
			snapshot.Status, snapshot.UpdatedAt = agentMessageStreaming, &reply.CreatedAt
			if name == "after snapshot" {
				live.write(snapshot)
			}
			appendQuestion(t, name)
			if name == "before snapshot" {
				live.write(snapshot)
			}
			if name != "without snapshot" && live.written == nil {
				t.Fatal("expected a saved snapshot")
			}
			got, err := s.persistAgentCompletion(r, before, reply)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(got.Messages, func(m domain.AgentMessage) bool { return m.ID == reply.ID && m.Status == "" }) ||
				!slices.ContainsFunc(got.Messages, func(m domain.AgentMessage) bool { return m.Role == "user" && m.Content == name }) {
				t.Fatalf("expected the completed reply and the later question: %+v", got.Messages)
			}
		})
	}
}

func blockedAgentReplyFixture(t *testing.T) workerChatFixture {
	t.Helper()
	f := newWorkerChatFixture(t)
	release := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		writeAgentTestDelta(w, "Working")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(provider.Close)
	t.Cleanup(func() { close(release) })
	f.s.agent.Runtime = appconfig.AgentRuntimeInProcess
	f.s.agent.Protocol, f.s.agent.BaseURL, f.s.agent.Model = "openai-responses", provider.URL, "flow-test"
	f.s.agentClient = provider.Client()
	return f
}

func TestAgentStopOverlappingReplies(t *testing.T) {
	f := blockedAgentReplyFixture(t)
	first := f.stream("/api/agent/sessions/stream", `{"message":"Plan","location":"page"}`)
	a := nextEvent(t, first, "session.started")
	id := a.Session.ID
	second := f.stream("/api/agent/sessions/"+id+"/messages/stream", `{"message":"Continue"}`)
	b := nextEvent(t, second, "session.started")
	if !f.s.stopAgentRun(f.data.Workspace.URLKey, id, a.MessageID) {
		t.Fatal("first reply is no longer reachable")
	}
	drain(t, first)
	if f.s.stopAgentRun(f.data.Workspace.URLKey, id, a.MessageID) || !f.s.stopAgentRun(f.data.Workspace.URLKey, id, b.MessageID) {
		t.Fatal("expected only the second reply to remain")
	}
	drain(t, second)
	if f.s.stopAgentRun(f.data.Workspace.URLKey, id, b.MessageID) {
		t.Fatal("completed reply still registered")
	}
}

func TestAgentReplacementCompletesStream(t *testing.T) {
	f := blockedAgentReplyFixture(t)
	events := f.stream("/api/agent/sessions/stream", `{"message":"Plan","location":"page"}`)
	started := nextEvent(t, events, "session.started")
	session := waitForAgentReply(t, f.api.URL, started.Session.ID, func(m domain.AgentMessage) bool {
		return m.ID == started.MessageID && m.Status == agentMessageStreaming && m.Content == "Working"
	})
	ctx := mcpRouteContext(t.Context(), mcpActor{WorkspaceKey: f.data.Workspace.URLKey, User: f.data.Viewer})
	r := httptest.NewRequest(http.MethodPatch, "/", nil).WithContext(workspaceFixtureContext(ctx))
	if err := f.s.replaceAgentSessionMessage(r, session.ID, session.Messages[0].ID, agentMessageEdit{Message: "Revised"}); err != nil {
		t.Fatal(err)
	}
	rest := drain(t, events)
	if len(rest) == 0 || slices.ContainsFunc(rest, func(e agentStreamEvent) bool { return e.Type == "error" }) {
		t.Fatal("expected the stream to end without an error")
	}
	last := rest[len(rest)-1]
	if last.Type != "session.completed" || last.Session == nil || len(last.Session.Messages) != 1 || last.Session.Messages[0].Content != "Revised" {
		t.Fatalf("expected the edited chat at completion, got %+v", last)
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

func TestAgentStopTargetsVisibleReply(t *testing.T) {
	f, r, session, reply := agentViewChangeReply(t)
	s, key := f.service, f.data.Workspace.URLKey
	reply.Status = agentMessageStreaming
	if err := s.mutateAgentConversation(r, session.ID, "agent.message_updated", nil, false, func(chat *domain.AgentSession) (*domain.AgentActivity, error) {
		chat.Messages = []domain.AgentMessage{reply}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	peer := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{peer.Addr()}})
	if err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close()
	published := make(chan coordination.EventEnvelope, 1)
	peer.Server().SetPreHook(func(_ *redisserver.Peer, cmd string, args ...string) bool {
		var event coordination.EventEnvelope
		if cmd == "PUBLISH" && len(args) == 2 && json.Unmarshal([]byte(args[1]), &event) == nil && event.Event.Type == agentAnswerEventType {
			published <- event
		}
		return false
	})
	stop := func(server *server, id string) {
		t.Helper()
		req := httptest.NewRequestWithContext(r.Context(), http.MethodPost, "/api/agent/sessions/"+session.ID+"/stop?messageId="+id, nil)
		req.SetPathValue("id", session.ID)
		w := httptest.NewRecorder()
		server.stopAgentSession(w, req)
		if w.Code != http.StatusNoContent {
			t.Fatalf("stop returned %d", w.Code)
		}
	}
	stop(&server{store: s.store, coordinator: coordinator}, reply.ID)
	var forwarded coordination.EventEnvelope
	select {
	case forwarded = <-published:
	default:
		t.Fatal("expected a forwarded stop")
	}

	stops := 0
	run := &agentRun{workspace: key, messageID: "next", cancel: func() { stops++ }}
	s.agentRuns.Store(session.ID, run)
	defer s.agentRuns.Delete(session.ID)
	s.receiveForwardedAgentAnswer(forwarded.Workspace, forwarded.Event)
	if stops != 0 {
		t.Error("forwarded stop should leave the next reply running")
	}
	stop(s, reply.ID)
	if stops != 0 {
		t.Error("local stop should leave the next reply running")
	}
	run.messageID = reply.ID
	s.receiveForwardedAgentAnswer(forwarded.Workspace, forwarded.Event)
	stop(s, reply.ID)
	stop(s, "")
	if stops != 3 {
		t.Errorf("expected matching forwarded, local and untargeted stops, got %d", stops)
	}
}
