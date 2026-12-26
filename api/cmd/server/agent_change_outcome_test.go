package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestAgentChangeSavedSteps(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	workspace := f.data.Workspace.URLKey
	view := authRequest[domain.SavedView](t, f.admin, http.MethodPost, f.host.URL+"/api/views", map[string]string{"name": "Planning", "scope": "workspace", "resource": "issues"}, workspace, http.StatusCreated)
	now := time.Now().UTC()
	part := func(id, entity string) domain.AgentMessagePart {
		change := &domain.AgentChange{Action: "created", EntityType: "view", EntityID: entity, Undoable: true}
		return domain.AgentMessagePart{ID: id, Type: "toolCall", ToolCall: &domain.AgentToolCall{ID: id, Name: "save_view", Status: "completed", Arguments: json.RawMessage(`{"name":"Planning"}`), Change: change}}
	}
	reply := domain.AgentMessage{ID: "reply", Role: "assistant", CreatedAt: now, Parts: []domain.AgentMessagePart{part("missing", "absent"), part("saved", view.ID)}}
	session := domain.AgentSession{ID: "planning", SlugID: "planning", Title: "Planning", UserID: f.data.Viewer.ID, Location: "page", CreatedAt: now, UpdatedAt: now, Messages: []domain.AgentMessage{reply}}
	if err := repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer)), workspace, "agent.session_created", session.ID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(slices.Clone(data.AgentSessions), session)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	chat := f.host.URL + "/api/agent/sessions/" + session.ID
	action := chat + "/messages/" + reply.ID
	var writes, refusals atomic.Int32
	var refuse atomic.Bool
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "view.deleted" || event.Type == "view.created" {
			writes.Add(1)
			refuse.Store(true)
		}
	})
	repo.SetWriteCommitForTesting(t, false, func() error {
		if refuse.Load() {
			refusals.Add(1)
			return store.ErrWriteLockBusy
		}
		return nil
	}, nil, false)
	check := func(result domain.AgentSession, state string) string {
		t.Helper()
		if len(result.Messages) != 1 {
			t.Fatal("missing reply")
		}
		parts := agentChangeParts(result.Messages[0])
		if len(parts) != 2 || parts[0].ToolCall.Change.State != "" || parts[1].ToolCall.Change.State != state {
			t.Fatalf("want only the saved step in state %q: %v", state, parts)
		}
		return parts[1].ToolCall.Change.EntityID
	}
	for i, step := range []struct{ path, state string }{{"/undo", "undone"}, {"/restore", ""}} {
		refusals.Store(0)
		result := authRequest[domain.AgentSession](t, f.admin, http.MethodPost, action+step.path, map[string]any{}, workspace, http.StatusOK)
		refuse.Store(false)
		id := check(result, step.state)
		if refusals.Load() == 0 || writes.Load() != int32(i+1) || id == "" || i == 1 && id == view.ID {
			t.Fatalf("step %d: refusals %d writes %d view %q", i, refusals.Load(), writes.Load(), id)
		}
		if check(authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, workspace, http.StatusOK), step.state) != id {
			t.Fatal("reloaded card lost its view")
		}
		repeated := authRequest[domain.AgentSession](t, f.admin, http.MethodPost, action+step.path, map[string]any{"partIds": []string{"saved"}}, workspace, http.StatusOK)
		if check(repeated, step.state) != id || writes.Load() != int32(i+1) {
			t.Fatal("repeat did not retain the saved step")
		}
	}
}

func TestAgentChangeLostCommitAnswer(t *testing.T) {
	handler, repo := newAgentChangeTestServer(t, func() []scriptedAgentCall {
		return []scriptedAgentCall{{"save_view", map[string]any{"name": "Planning"}}}
	})
	session, reply := runAgentChangeChat(t, handler, "Create a view")
	view := findAgentChangePart(t, reply, "created", "view")
	var lost atomic.Bool
	repo.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
		if !lost.Load() {
			var count int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM domain_events WHERE event_type='view.deleted' AND aggregate_id=?`, view.ToolCall.Change.EntityID).Scan(&count); err != nil {
				return err
			}
			if count == 1 && lost.CompareAndSwap(false, true) {
				return loseUploadReply(tx)
			}
		}
		return tx.Commit()
	}, false)
	path := "/api/agent/sessions/" + session.ID + "/messages/" + reply.ID + "/undo"
	for range 2 {
		result := requestJSON[domain.AgentSession](t, handler, http.MethodPost, path, map[string]any{}, http.StatusOK)
		change := findAgentChangePart(t, result.Messages[len(result.Messages)-1], "created", "view").ToolCall.Change
		if !lost.Load() || change.State != "undone" {
			t.Fatal("missing the committed view deletion")
		}
	}
}

func TestAgentChangeSharedWait(t *testing.T) {
	repo, err := store.OpenSQLite(filepath.Join(t.TempDir(), "wait.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	synctest.Test(t, func(t *testing.T) {
		ctx, admission := store.WithInteractiveWrite(t.Context(), time.Time{}, repo)
		ctx, _, end := store.WithLegacyViewBusyRecorder(ctx)
		defer end()
		admission.NoteQueueWait(time.Now().Add(time.Second - store.InteractiveWriteAdmissionBudget()))
		s := &server{store: repo, toolCallLimiter: newToolCallLimiter(1)}
		s.toolCallLimiter.slots <- struct{}{}
		call := domain.AgentToolCall{Name: "save_view", Arguments: json.RawMessage(`{"name":"Planning"}`), Change: &domain.AgentChange{Action: "created", EntityType: "view", State: "undone"}}
		start := time.Now()
		for range 2 {
			if _, err := s.applyAgentChange(ctx, mcpActor{}, call, false); err == nil {
				t.Fatal("expected a full tool queue")
			}
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("two steps waited %v, want the one second left on the request", elapsed)
		}
	})
}
