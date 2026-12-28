package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type changeAnswer struct {
	domain.AgentSession
	Outcomes        map[string]string
	ConflictReasons map[string]string
}

type changeRefusal struct {
	Error   string
	Current changeAnswer
}

func TestAgentChangeUndoPointWrites(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	reply := domain.AgentMessage{ID: "reply", Role: "assistant", CreatedAt: now}
	for _, name := range []string{"Planning", "Backlog", "Archive"} {
		view := authRequest[domain.SavedView](t, f.admin, http.MethodPost, f.host.URL+"/api/views",
			map[string]string{"name": name, "scope": "workspace", "resource": "issues"}, ws, http.StatusCreated)
		change := &domain.AgentChange{Action: "created", EntityType: "view", EntityID: view.ID, Undoable: true}
		call := &domain.AgentToolCall{ID: name, Name: "save_view", Status: "completed", Change: change}
		reply.Parts = append(reply.Parts, domain.AgentMessagePart{ID: name, Type: "toolCall", ToolCall: call})
	}
	session := domain.AgentSession{ID: "agent_session_views", SlugID: "view-planning", UserID: f.data.Viewer.ID,
		Title: "Views", Location: "page", CreatedAt: now, UpdatedAt: now, Messages: []domain.AgentMessage{reply}}
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	if err := repo.MutateWorkspace(ctx, ws, "agent.session_created", session.ID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(slices.Clone(data.AgentSessions), session)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var deletes, cards atomic.Int32
	repo.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		switch event.Type {
		case "view.deleted":
			removed := deletes.Add(1)
			if removed != cards.Load() {
				t.Error("expected one card write before each removal")
			}
			read, err := repo.ReadAgentConversation(t.Context(), ws, session.UserID, session.ID, false)
			if err != nil {
				t.Error(err)
				return
			}
			defer read.Close()
			if len(read.Session.Messages) != 1 || len(read.Session.Messages[0].Parts) != len(reply.Parts) {
				t.Error("missing saved steps during Undo")
				return
			}
			parts := agentChangeParts(read.Session.Messages[0])
			current := len(reply.Parts) - int(removed)
			if len(parts) != len(reply.Parts) || current < 0 {
				t.Errorf("got %d cards after %d removals", len(parts), removed)
				return
			}
			for i, part := range parts {
				change := part.ToolCall.Change
				if i == current {
					if change.EntityID != event.AggregateID || change.Undoable || !strings.Contains(change.Note, "may already be undone") {
						t.Errorf("expected a saved warning for %q, got %+v", event.AggregateID, change)
					}
				} else if !change.Undoable || change.Note != "" || (change.State == "undone") != (i > current) {
					t.Errorf("unexpected card during removal of %q: %+v", event.AggregateID, change)
				}
			}
		case "agent.message_changes":
			var payload struct {
				MessageID string
				Undo      bool
			}
			if cards.Add(1) != deletes.Load()+1 || workspace != ws || event.AggregateID != session.ID || event.ActorID != session.UserID ||
				json.Unmarshal(event.Payload, &payload) != nil || payload.MessageID != reply.ID || !payload.Undo {
				t.Error("unexpected Undo card event")
			}
		}
	})
	path := "/api/agent/sessions/" + session.SlugID + "/messages/" + reply.ID + "/undo"
	r := scaleSmallReadRequest(f, path)
	r.Method = http.MethodPost
	var scans, inserts atomic.Int32
	r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
		if strings.HasPrefix(query, "INSERT INTO domain_events") {
			inserts.Add(1)
		}
		if strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") && strings.HasSuffix(query, "WHERE r.workspace_key=?") {
			scans.Add(1)
		}
	}))
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	var answer changeAnswer
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil || int(deletes.Load()) != len(reply.Parts) || cards.Load() != deletes.Load()+1 {
		t.Fatalf("Undo status %d, %d removals, %d card writes", w.Code, deletes.Load(), cards.Load())
	}
	saved := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, f.host.URL+"/api/agent/sessions/"+session.ID, nil, ws, http.StatusOK)
	if len(saved.Messages) != 1 || saved.Messages[0].ID != reply.ID {
		t.Fatal("missing saved reply")
	}
	parts := agentChangeParts(saved.Messages[0])
	if len(parts) != len(reply.Parts) {
		t.Fatalf("reloaded %d cards", len(parts))
	}
	for i, part := range parts {
		if part.ID != reply.Parts[i].ID || answer.Outcomes[part.ID] != "Undone" || part.ToolCall.Change.State != "undone" || !part.ToolCall.Change.Undoable || part.ToolCall.Change.Note != "" {
			t.Errorf("card %q: outcome %q, state %q", part.ID, answer.Outcomes[part.ID], part.ToolCall.Change.State)
		}
	}
	if inserts.Load() < cards.Load() || scans.Load() != 0 {
		t.Fatalf("Undo observed %d event inserts and %d workspace-wide metadata version scans", inserts.Load(), scans.Load())
	}
}

func TestAgentChangeSavedSteps(t *testing.T) {
	var onTargets atomic.Pointer[func()]
	agentChangeTargetsHook = func() {
		if run := onTargets.Swap(nil); run != nil {
			(*run)()
		}
	}
	t.Cleanup(func() { agentChangeTargetsHook = nil })
	repo, f := toolWaitDatabase(t)
	workspace := f.data.Workspace.URLKey
	view := authRequest[domain.SavedView](t, f.admin, http.MethodPost, f.host.URL+"/api/views", map[string]string{"name": "Planning", "scope": "workspace", "resource": "issues"}, workspace, http.StatusCreated)
	missing := authRequest[domain.SavedView](t, f.admin, http.MethodPost, f.host.URL+"/api/views", map[string]string{"name": "Archived", "scope": "workspace", "resource": "issues"}, workspace, http.StatusCreated)
	now := time.Now().UTC()
	part := func(id, entity string) domain.AgentMessagePart {
		change := &domain.AgentChange{Action: "created", EntityType: "view", EntityID: entity, Undoable: true}
		return domain.AgentMessagePart{ID: id, Type: "toolCall", ToolCall: &domain.AgentToolCall{ID: id, Name: "save_view", Status: "completed", Arguments: json.RawMessage(`{"name":"Planning"}`), Change: change}}
	}
	invalid := part("invalid", "absent")
	invalid.ToolCall.Change.Action = "updated" // No snapshots to apply.
	reply := domain.AgentMessage{ID: "reply", Role: "assistant", CreatedAt: now, Parts: []domain.AgentMessagePart{invalid, part("missing", missing.ID), part("saved", view.ID)}}
	session := domain.AgentSession{ID: "planning", SlugID: "planning", Title: "Planning", UserID: f.data.Viewer.ID, Location: "page", CreatedAt: now, UpdatedAt: now, Messages: []domain.AgentMessage{reply}}
	if err := repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer)), workspace, "agent.session_created", session.ID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(slices.Clone(data.AgentSessions), session)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/views/"+missing.ID, nil, workspace, http.StatusNoContent)
	chat := f.host.URL + "/api/agent/sessions/" + session.ID
	action := chat + "/messages/" + reply.ID
	renameChat := func() {
		if err := repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer)), workspace, "agent.session_updated", session.ID, nil, func(data *domain.Bootstrap) error {
			data.AgentSessions = slices.Clone(data.AgentSessions)
			for i := range data.AgentSessions {
				if data.AgentSessions[i].ID == session.ID {
					data.AgentSessions[i].Title = "New plan"
					return nil
				}
			}
			return errNotFound
		}); err != nil {
			t.Errorf("rename chat: %v", err)
		}
	}
	onTargets.Store(&renameChat)
	var writes, refusals atomic.Int32
	var refuse, permanent atomic.Bool
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "view.deleted" || event.Type == "view.created" {
			writes.Add(1)
			refuse.Store(true)
		}
	})
	repo.SetWriteCommitForTesting(t, false, func() error {
		if refuse.Load() && (permanent.Load() || refuse.CompareAndSwap(true, false)) {
			refusals.Add(1)
			return store.ErrWriteLockBusy
		}
		return nil
	}, nil, false)
	check := func(result domain.AgentSession, state string) string {
		t.Helper()
		if len(result.Messages) != 1 || result.Title != "New plan" {
			t.Fatal("missing saved reply or title")
		}
		parts := agentChangeParts(result.Messages[0])
		if len(parts) != 3 || parts[0].ToolCall.Change.State != "" || parts[1].ToolCall.Change.State != "" || parts[2].ToolCall.Change.State != state {
			t.Fatalf("want only the saved step in state %q: %v", state, parts)
		}
		return parts[2].ToolCall.Change.EntityID
	}
	for i, step := range []struct{ path, state string }{{"/undo", "undone"}, {"/restore", ""}} {
		refusals.Store(0)
		result := authRequest[changeAnswer](t, f.admin, http.MethodPost, action+step.path, map[string]any{}, workspace, http.StatusOK)
		refuse.Store(false)
		id := check(result.AgentSession, step.state)
		if i == 0 {
			if result.Outcomes["invalid"] != "Not saved" || result.Outcomes["saved"] != "Undone" || result.Outcomes["missing"] != "Conflict" {
				t.Fatalf("partial undo: %v", result.Outcomes)
			}
			if len(result.ConflictReasons) != 1 || result.ConflictReasons["missing"] != "The view no longer exists" {
				t.Fatalf("partial undo reasons: %v", result.ConflictReasons)
			}
			again := authRequest[changeRefusal](t, f.admin, http.MethodPost, action+step.path, map[string]any{}, workspace, http.StatusConflict)
			if !strings.Contains(again.Error, "no longer exists") || again.Current.Outcomes["invalid"] != "Not saved" || again.Current.Outcomes["missing"] != "Conflict" || again.Current.Outcomes["saved"] != "Undone" {
				t.Fatalf("repeat hid the conflict: %q %v", again.Error, again.Current.Outcomes)
			}
		} else if result.Outcomes["saved"] != "Restored" {
			t.Fatalf("restore: %v", result.Outcomes)
		}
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
	permanent.Store(true)
	refusals.Store(0)
	failed := authRequest[changeRefusal](t, f.admin, http.MethodPost, action+"/undo", map[string]any{}, workspace, http.StatusConflict)
	if writes.Load() != 3 || refusals.Load() < 2 || failed.Current.Outcomes["missing"] != "Not started" || failed.Current.Outcomes["saved"] != failed.Error || !strings.Contains(failed.Error, "may already be undone") {
		t.Fatalf("card save: %q %v writes %d refusals %d", failed.Error, failed.Current.Outcomes, writes.Load(), refusals.Load())
	}
	check(failed.Current.AgentSession, "")
	refuse.Store(false)
	reloaded := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, workspace, http.StatusOK)
	check(reloaded, "")
	parts := agentChangeParts(reloaded.Messages[0])
	saved := parts[2].ToolCall.Change
	if saved.Undoable || saved.Note != failed.Error || !parts[1].ToolCall.Change.Undoable || !parts[0].ToolCall.Change.Undoable {
		t.Errorf("expected only the interrupted step to show the warning: %+v", saved)
	}
	unexpected := func() { t.Error("selected the interrupted step again") }
	onTargets.Store(&unexpected)
	again := authRequest[changeRefusal](t, f.admin, http.MethodPost, action+"/undo", map[string]any{"partIds": []string{"saved"}}, workspace, http.StatusConflict)
	if again.Error != failed.Error || again.Current.Outcomes["saved"] != failed.Error || writes.Load() != 3 {
		t.Fatalf("repeat after reload: %q %v writes %d", again.Error, again.Current.Outcomes, writes.Load())
	}
}

func TestAgentChangeDefaultWorkspace(t *testing.T) {
	handler, repo := newAgentChangeTestServer(t, func() []scriptedAgentCall {
		return []scriptedAgentCall{{"save_view", map[string]any{"name": "Planning"}}}
	})
	session, reply := runAgentChangeChat(t, handler, "Create a view")
	view := findAgentChangePart(t, reply, "created", "view")
	original := repo.DefaultWorkspaceKey()
	viewer := repo.DefaultViewer()
	agentChangeTargetsHook = func() {
		_, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), viewer), "Other workspace", "other-agent-workspace", "us")
		if err != nil || repo.DefaultWorkspaceKey() == original {
			t.Errorf("switch default workspace: %v", err)
		}
	}
	t.Cleanup(func() { agentChangeTargetsHook = nil })
	path := "/api/agent/sessions/" + session.ID + "/messages/" + reply.ID + "/undo"
	result := requestJSON[domain.AgentSession](t, handler, http.MethodPost, path, map[string]any{}, http.StatusOK)
	data, ok := repo.WorkspaceMetadata(original)
	if !ok || slices.ContainsFunc(data.SavedViews, func(item domain.SavedView) bool { return item.ID == view.ToolCall.Change.EntityID }) {
		t.Fatal("view still present in the chat's workspace")
	}
	if result.ID != session.ID || len(result.Messages) == 0 || findAgentChangePart(t, result.Messages[len(result.Messages)-1], "created", "view").ToolCall.Change.State != "undone" {
		t.Fatal("missing saved card in original chat")
	}
}

func TestAgentChangeLostCommitAnswer(t *testing.T) {
	handler, repo := newAgentChangeTestServer(t, func() []scriptedAgentCall {
		return []scriptedAgentCall{{"save_view", map[string]any{"name": "Backlog"}}, {"save_view", map[string]any{"name": "Planning"}}}
	})
	session, reply := runAgentChangeChat(t, handler, "Create a view")
	parts := agentChangeParts(reply)
	if len(parts) != 2 {
		t.Fatal("expected two saved views")
	}
	view := parts[1]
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
	result := requestJSON[changeRefusal](t, handler, http.MethodPost, path, map[string]any{}, http.StatusConflict)
	const warning = "This change may already be undone. Check it first."
	if !lost.Load() || result.Error != warning || result.Current.Outcomes[view.ID] != warning || result.Current.Outcomes[parts[0].ID] != "Not started" {
		t.Fatalf("lost commit: %t %q %v", lost.Load(), result.Error, result.Current.Outcomes)
	}
	saved := requestJSON[domain.AgentSession](t, handler, http.MethodGet, "/api/agent/sessions/"+session.ID, nil, http.StatusOK)
	changes := agentChangeParts(saved.Messages[len(saved.Messages)-1])
	if changes[1].ToolCall.Change.State != "" || changes[1].ToolCall.Change.Undoable || changes[1].ToolCall.Change.Note != warning || changes[0].ToolCall.Change.State != "" {
		t.Fatal("expected only a warning on the last card")
	}
}

func TestAgentChangeSavedWarningOrder(t *testing.T) {
	for _, action := range []string{"undo", "restore"} {
		t.Run(action, func(t *testing.T) {
			handler, repo := newAgentChangeTestServer(t, func() []scriptedAgentCall {
				return []scriptedAgentCall{
					{"save_view", map[string]any{"name": "First"}},
					{"save_view", map[string]any{"name": "Middle"}},
					{"save_view", map[string]any{"name": "Last"}},
				}
			})
			session, reply := runAgentChangeChat(t, handler, "Create three views")
			parts := agentChangeParts(reply)
			if len(parts) != 3 {
				t.Fatalf("got %d changes", len(parts))
			}
			base := "/api/agent/sessions/" + session.ID + "/messages/" + reply.ID + "/"
			done := "Undone"
			if action == "restore" {
				requestJSON[domain.AgentSession](t, handler, http.MethodPost, base+"undo", map[string]any{}, http.StatusOK)
				done = "Restored"
			} else {
				slices.Reverse(parts)
			}
			first, middle, last := parts[0].ID, parts[1].ID, parts[2].ID
			warning := "This change may already be " + strings.ToLower(done) + ". Check it first."
			ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), repo.DefaultViewer()))
			if err := repo.MutateWorkspace(ctx, repo.DefaultWorkspaceKey(), "agent.message_changes", session.ID, nil, func(data *domain.Bootstrap) error {
				current, err := ownedAgentSession(data, session.ID)
				if err != nil {
					return err
				}
				for _, part := range current.Messages[len(current.Messages)-1].Parts {
					if part.ID == middle {
						change := *part.ToolCall.Change
						change.Undoable, change.Note = false, warning
						part.ToolCall.Change = &change
						return nil
					}
				}
				return errNotFound
			}); err != nil {
				t.Fatal(err)
			}
			result := requestJSON[changeAnswer](t, handler, http.MethodPost, base+action, map[string]any{}, http.StatusOK)
			if result.Outcomes[first] != done || result.Outcomes[middle] != warning || result.Outcomes[last] != "Not started" {
				t.Fatalf("execution order: %v", result.Outcomes)
			}
			for _, ids := range [][]string{nil, {first, last}} {
				refusal := requestJSON[changeRefusal](t, handler, http.MethodPost, base+action, map[string]any{"partIds": ids}, http.StatusConflict)
				if refusal.Error != warning || refusal.Current.Outcomes[last] != "Not started" {
					t.Fatalf("retry: %q %v", refusal.Error, refusal.Current.Outcomes)
				}
			}
			result = requestJSON[changeAnswer](t, handler, http.MethodPost, base+action, map[string]any{"partIds": []string{last}}, http.StatusOK)
			if result.Outcomes[last] != done || len(result.Outcomes) != 1 {
				t.Fatalf("named step: %v", result.Outcomes)
			}
		})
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

func TestAgentChangeExactID(t *testing.T) {
	_, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	ctx := mcpRouteContext(t.Context(), actor)
	create := func(title string) domain.Document {
		return authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
			map[string]string{"title": title, "content": "Draft"}, ws, http.StatusCreated)
	}
	original := create("Plan")
	result, err := f.service.callFlowTool(ctx, actor, "save_document", map[string]any{"id": original.Title, "content": "Published"})
	if err != nil || result.(map[string]any)["id"] != original.ID {
		t.Fatalf("edit by title: %v %v", result, err)
	}
	if _, err := f.service.callFlowTool(ctx, actor, "delete_document", map[string]any{"id": original.ID}); err != nil {
		t.Fatal(err)
	}
	other := create(original.ID)
	for _, undo := range []bool{false, true} {
		change := domain.AgentChange{Action: "updated", EntityType: "document", EntityID: original.ID, Fields: []string{"content"},
			Before: json.RawMessage(`{"content":"Draft"}`), After: json.RawMessage(`{"content":"Published"}`), Undoable: true}
		if !undo {
			change.State = "undone"
		} else if _, err := f.service.callFlowTool(ctx, actor, "save_document", map[string]any{"id": other.ID, "content": "Published"}); err != nil {
			t.Fatal(err)
		}
		_, err := f.service.applyAgentChange(ctx, actor, domain.AgentToolCall{Name: "save_document", Change: &change}, undo)
		if _, ok := err.(agentChangeConflict); !ok {
			t.Errorf("undo=%t: want missing document conflict, got %v", undo, err)
		}
		got, err := f.service.callFlowTool(ctx, actor, "get_document", map[string]any{"id": other.ID})
		want := "Draft"
		if undo {
			want = "Published"
		}
		if err != nil || strings.TrimSpace(got.(domain.Document).Content) != want {
			t.Fatalf("undo=%t: expected %q on the other document, got %v %v", undo, want, got, err)
		}
	}
}

func TestAgentChangePartialUndoRestore(t *testing.T) {
	_, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	ctx := mcpRouteContext(t.Context(), actor)
	url := f.host.URL + "/api/views"
	view := authRequest[domain.SavedView](t, f.admin, http.MethodPost, url, map[string]string{
		"name": "Planning", "description": "Agent notes", "scope": "workspace", "resource": "issues",
	}, ws, http.StatusCreated)
	call := domain.AgentToolCall{Name: "save_view", Change: &domain.AgentChange{
		Action: "updated", EntityType: "view", EntityID: view.ID, Undoable: true, Fields: []string{"description", "name"},
		Before: json.RawMessage(`{"name":"Draft","description":"Team notes"}`), After: json.RawMessage(`{"name":"Planning","description":"Agent notes"}`),
	}}
	authRequest[domain.SavedView](t, f.admin, http.MethodPatch, url+"/"+view.ID, map[string]string{"description": "Team notes"}, ws, http.StatusOK)
	for _, undo := range []bool{true, false} {
		change, err := f.service.applyAgentChange(ctx, actor, call, undo)
		if err != nil {
			t.Fatal(err)
		}
		call.Change = &change
		data := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, ws, http.StatusOK)
		got, err := savedViewByID(&data, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		want := "Planning"
		if undo {
			want = "Draft"
		}
		if got.Name != want || got.Description != "Team notes" {
			t.Fatalf("undo=%t: name %q, description %q", undo, got.Name, got.Description)
		}
	}
}

type agentViewEditContext struct {
	context.Context
	edit func()
}

func (c *agentViewEditContext) Value(key any) any {
	// The tool takes its slot after replay selects the fields and before the PATCH.
	if _, ok := key.(toolCallSlotKey); ok {
		c.edit()
	}
	return c.Context.Value(key)
}

func TestAgentChangeSavedViewRename(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	ctx := mcpRouteContext(t.Context(), actor)
	s := &server{store: repo, toolCallLimiter: newToolCallLimiter(1)}
	url := f.host.URL + "/api/views"
	view := authRequest[domain.SavedView](t, f.admin, http.MethodPost, url, map[string]string{"name": "Planning", "scope": "workspace", "resource": "issues"}, ws, http.StatusCreated)
	call := domain.AgentToolCall{Name: "save_view", Change: &domain.AgentChange{
		Action: "updated", EntityType: "view", EntityID: view.ID, Undoable: true, Fields: []string{"name"},
		Before: json.RawMessage(`{"name":"Draft"}`), After: json.RawMessage(`{"name":"Planning"}`),
	}}
	patch := func(field, value string) {
		authRequest[domain.SavedView](t, f.admin, http.MethodPatch, url+"/"+view.ID, map[string]string{field: value}, ws, http.StatusOK)
	}
	replay := func(undo bool, field, value, wantName string, conflict bool) {
		t.Helper()
		var edited atomic.Bool
		step := &agentViewEditContext{Context: ctx, edit: func() {
			if !edited.Swap(true) {
				patch(field, value)
			}
		}}
		change, err := s.applyAgentChange(step, actor, call, undo)
		if !edited.Load() {
			t.Fatalf("replay did not reach save_view: %v", err)
		}
		data := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, ws, http.StatusOK)
		got, readErr := savedViewByID(&data, view.ID)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if got.Name != wantName || field == "description" && got.Description != value {
			t.Fatalf("want name %q after editing %s, got name %q description %q, replay error %v", wantName, field, got.Name, got.Description, err)
		}
		if conflict {
			if _, ok := errors.AsType[agentChangeConflict](err); !ok && !errors.Is(err, errConflict) {
				t.Fatalf("want saved view conflict, got %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		} else {
			call.Change = &change
		}
	}
	replay(true, "name", "Team plan", "Team plan", true)
	patch("name", "Planning")
	replay(true, "description", "Team notes", "Draft", false)
	replay(false, "name", "Final plan", "Final plan", true)
}

type agentLabelEdits struct {
	scalePlatformFixture
	actor mcpActor
	path  string
	reply domain.AgentMessage
	save  func()
}

func newAgentLabelEdits(t *testing.T) *agentLabelEdits {
	t.Helper()
	f, r, session, reply := agentViewChangeReply(t)
	reply.Parts = nil
	e := &agentLabelEdits{scalePlatformFixture: f, reply: reply,
		actor: mcpActor{WorkspaceKey: f.data.Workspace.URLKey, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}},
		path:  f.host.URL + "/api/agent/sessions/" + session.ID + "/messages/" + reply.ID + "/"}
	e.save = func() {
		if _, err := f.service.persistAgentCompletion(r, session, e.reply); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *agentLabelEdits) label(t *testing.T, name, group string) string {
	t.Helper()
	return authRequest[domain.IssueLabel](t, e.admin, http.MethodPost, e.host.URL+"/api/labels",
		map[string]string{"name": name, "groupId": group, "resourceType": "issue"}, e.actor.WorkspaceKey, http.StatusCreated).ID
}

func (e *agentLabelEdits) edit(t *testing.T, before, after []string, rename bool) string {
	t.Helper()
	issue := authRequest[domain.Issue](t, e.admin, http.MethodPost, e.host.URL+"/api/issue-records",
		domain.IssueCreateInput{Title: "Original", TeamID: e.data.Teams[0].ID, LabelIDs: before}, e.actor.WorkspaceKey, http.StatusCreated)
	snapshot, _ := agentSnapshotOf(issue, "")
	labels := make([]any, len(after))
	for i, id := range after {
		labels[i] = id
	}
	args := map[string]any{"id": issue.ID, "labels": labels}
	if rename {
		args["title"] = "Edited"
	}
	capture := &agentChangeCapture{entity: "issue", action: "updated", before: &snapshot, args: args}
	ctx := context.WithValue(mcpRouteContext(t.Context(), e.actor), agentChangeCaptureKey{}, capture)
	if _, err := e.service.callFlowTool(ctx, e.actor, "save_issue", args); err != nil {
		t.Fatal(err)
	}
	change := finishAgentChange(e.actor.WorkspaceKey, capture, nil)
	if !change.Undoable || !slices.Contains(change.Fields, "labels") {
		t.Fatalf("missing label change: %+v", change)
	}
	call := &domain.AgentToolCall{ID: issue.ID, Name: "save_issue", Status: "completed", Arguments: mustJSON(t, args), Change: change}
	e.reply.Parts = append(e.reply.Parts, domain.AgentMessagePart{ID: issue.ID, Type: "toolCall", Status: "completed", ToolCall: call})
	return issue.ID
}

func (e *agentLabelEdits) add(t *testing.T, id, label string) {
	t.Helper()
	authRequest[domain.Issue](t, e.admin, http.MethodPatch, e.host.URL+"/api/issue-records/"+id,
		map[string][]string{"addedLabelIds": {label}}, e.actor.WorkspaceKey, http.StatusOK)
}

func (e *agentLabelEdits) check(t *testing.T, id string, want ...string) domain.Issue {
	t.Helper()
	got := authRequest[domain.Issue](t, e.admin, http.MethodGet, e.host.URL+"/api/issue-records/"+id, nil, e.actor.WorkspaceKey, http.StatusOK)
	if !sameStringSet(issueLabelIDs(got.Labels), want) {
		t.Fatalf("%s labels %v, want %v", id, issueLabelIDs(got.Labels), want)
	}
	return got
}

func (e *agentLabelEdits) replay(t *testing.T, step string) map[string]string {
	t.Helper()
	return authRequest[changeAnswer](t, e.admin, http.MethodPost, e.path+step, map[string]any{}, e.actor.WorkspaceKey, http.StatusOK).Outcomes
}

func TestAgentChangeLabelAddition(t *testing.T) {
	e := newAgentLabelEdits(t)
	a, b, c := e.label(t, "First", ""), e.label(t, "Second", ""), e.label(t, "Third", "")
	id := e.edit(t, []string{a}, []string{b}, false)
	e.save()
	e.add(t, id, c)
	if got := e.replay(t, "undo")[id]; got != "Undone" {
		t.Fatal(got)
	}
	e.check(t, id, a, c)
	e.replay(t, "restore")
	e.check(t, id, b, c)
}

func TestAgentChangeLabelBarrier(t *testing.T) {
	e := newAgentLabelEdits(t)
	a, b, c := e.label(t, "Agent pick", ""), e.label(t, "Later pick", ""), e.label(t, "Last pick", "")
	id := e.edit(t, nil, []string{a}, false)
	call := e.reply.Parts[0].ToolCall
	s := &server{store: e.repository, toolCallLimiter: newToolCallLimiter(1)}
	for _, step := range []struct {
		undo bool
		add  string
		want []string
	}{{true, b, []string{b}}, {false, c, []string{a, b, c}}} {
		var edited atomic.Bool
		ctx := &agentViewEditContext{Context: mcpRouteContext(t.Context(), e.actor), edit: func() {
			if !edited.Swap(true) {
				e.add(t, id, step.add)
			}
		}}
		change, err := s.applyAgentChange(ctx, e.actor, *call, step.undo)
		if err != nil || !edited.Load() {
			t.Fatalf("undo=%v reached barrier=%v: %v", step.undo, edited.Load(), err)
		}
		call.Change = &change
		e.check(t, id, step.want...)
	}
}

func TestAgentChangeLabelDeleted(t *testing.T) {
	e := newAgentLabelEdits(t)
	gone, added := e.label(t, "Former", ""), e.label(t, "Current", "")
	id := e.edit(t, []string{gone}, []string{added}, true)
	e.save()
	authRequest[any](t, e.admin, http.MethodDelete, e.host.URL+"/api/labels/"+gone, nil, e.actor.WorkspaceKey, http.StatusNoContent)
	var event atomic.Pointer[domain.DomainEvent]
	e.repository.SetWebhookSink(func(_ string, update domain.DomainEvent) {
		if update.Type == "issue.updated" && update.AggregateID == id {
			event.Store(&update)
		}
	})
	for _, step := range []struct {
		action, title string
		labels        []string
	}{{"undo", "Original", nil}, {"restore", "Edited", []string{added}}} {
		got := e.replay(t, step.action)[id]
		if !strings.HasPrefix(got, "Partially ") || !strings.Contains(got, gone) || !strings.Contains(got, "deleted") {
			t.Fatalf("%s outcome %q", step.action, got)
		}
		if issue := e.check(t, id, step.labels...); issue.Title != step.title {
			t.Fatal(issue.Title)
		}
		var input domain.IssueUpdateInput
		if update := event.Swap(nil); update == nil || json.Unmarshal(update.Payload, &input) != nil || derefString(input.Title) != step.title ||
			input.EditsLabels() || input.LabelIDs == nil || !sameStringSet(*input.LabelIDs, step.labels) {
			t.Fatalf("%s event must include the title and saved labels", step.action)
		}
	}
}

func TestAgentChangeLabelGroup(t *testing.T) {
	e := newAgentLabelEdits(t)
	group := authRequest[domain.LabelGroup](t, e.admin, http.MethodPost, e.host.URL+"/api/label-groups",
		map[string]string{"name": "Stage", "resourceType": "issue"}, e.actor.WorkspaceKey, http.StatusCreated)
	a, b, c := e.label(t, "Early", group.ID), e.label(t, "Middle", group.ID), e.label(t, "Late", group.ID)
	other := e.label(t, "Unrelated", "")
	id := e.edit(t, []string{a}, []string{b, other}, false)
	only := e.edit(t, []string{a}, []string{b}, false)
	e.save()
	e.add(t, id, c)
	e.add(t, only, c)
	version := e.check(t, only, c).Version
	answer := authRequest[changeAnswer](t, e.admin, http.MethodPost, e.path+"undo", map[string]any{}, e.actor.WorkspaceKey, http.StatusOK)
	if got := answer.Outcomes[id]; !strings.Contains(got, "group") || !strings.Contains(got, "differs") {
		t.Fatal(got)
	}
	if answer.Outcomes[only] != "Conflict" || !strings.Contains(answer.ConflictReasons[only], "differs") || e.check(t, only, c).Version != version {
		t.Fatalf("group-only outcome %v, reasons %v", answer.Outcomes, answer.ConflictReasons)
	}
	e.check(t, id, c)
	e.add(t, id, a)
	e.replay(t, "restore")
	e.check(t, id, a, other)
}

func TestAgentChangeLabelGroupMode(t *testing.T) {
	e := newAgentLabelEdits(t)
	groups := e.host.URL + "/api/label-groups"
	group := authRequest[domain.LabelGroup](t, e.admin, http.MethodPost, groups,
		map[string]any{"name": "Stage", "multiSelect": true}, e.actor.WorkspaceKey, http.StatusCreated)
	a, b, c := e.label(t, "Early", group.ID), e.label(t, "Middle", group.ID), e.label(t, "Late", group.ID)
	pair, single := []string{a, b}, []string{c}
	first := e.edit(t, pair, single, true)
	second := e.edit(t, single, pair, true)
	only := e.edit(t, pair, single, false)
	e.save()
	authRequest[domain.LabelGroup](t, e.admin, http.MethodPatch, groups+"/"+group.ID,
		map[string]bool{"multiSelect": false}, e.actor.WorkspaceKey, http.StatusOK)
	version := e.check(t, only, c).Version
	for _, step := range []struct{ action, title string }{{"undo", "Original"}, {"restore", "Edited"}, {"undo", "Original"}} {
		answer := authRequest[changeAnswer](t, e.admin, http.MethodPost, e.path+step.action, map[string]any{}, e.actor.WorkspaceKey, http.StatusOK)
		if step.action == "undo" && (answer.Outcomes[only] != "Conflict" || !strings.Contains(answer.ConflictReasons[only], "group differs")) {
			t.Fatalf("group-only outcome %v, reasons %v", answer.Outcomes, answer.ConflictReasons)
		}
		if e.check(t, only, c).Version != version {
			t.Fatal("group-only issue changed")
		}
		if len(answer.Messages) != 1 {
			t.Fatal("missing reply")
		}
		for id, want := range map[string][]string{first: single, second: pair} {
			if got := answer.Outcomes[id]; !strings.HasPrefix(got, "Partially ") || !strings.Contains(got, "group differs") {
				t.Fatalf("%s outcome %q", step.action, got)
			}
			part := toolPart(answer.Messages[0].Parts, id)
			if part == nil || part.ToolCall.Change == nil || !slices.Equal(part.ToolCall.Change.Fields, []string{"title"}) {
				t.Fatalf("%s should keep only the title for the next action", step.action)
			}
			if got := e.check(t, id, want...); got.Title != step.title {
				t.Fatalf("%s title %q", step.action, got.Title)
			}
		}
	}
}

func TestAgentChangeLabelBatch(t *testing.T) {
	e := newAgentLabelEdits(t)
	a, b, c := e.label(t, "Initial", ""), e.label(t, "Replacement", ""), e.label(t, "Personal", "")
	for _, pair := range [][2][]string{{{a}, {b}}, {nil, {a}}, {{b}, nil}} {
		id := e.edit(t, pair[0], pair[1], false)
		call := e.reply.Parts[len(e.reply.Parts)-1].ToolCall
		call.Change = &domain.AgentChange{EntityType: "issue", Action: "updated", EntityID: id, Undoable: true,
			Fields: []string{"labels"}, Before: call.Change.Before, After: call.Change.After}
		e.add(t, id, c)
	}
	e.save()
	for _, step := range []struct {
		action, outcome string
		want            [][]string
	}{
		{"undo", "Undone", [][]string{{a, c}, {c}, {b, c}}},
		{"restore", "Restored", [][]string{{b, c}, {a, c}, {c}}},
	} {
		versions := map[string]int64{}
		for attempt := range 2 {
			outcomes := e.replay(t, step.action)
			for i, part := range e.reply.Parts {
				got := e.check(t, part.ID, step.want[i]...)
				if outcomes[part.ID] != step.outcome || attempt == 1 && versions[part.ID] != got.Version {
					t.Fatalf("%s attempt %d: %v, version %d", step.action, attempt, outcomes, got.Version)
				}
				versions[part.ID] = got.Version
			}
		}
	}
}

func TestAgentChangeKeepSubIssues(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	ctx := mcpRouteContext(t.Context(), actor)
	create := func(title string, parent *string) domain.Issue {
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			domain.IssueCreateInput{Title: title, ParentID: parent, TeamID: f.data.Teams[0].ID}, ws, http.StatusCreated)
	}
	parent := create("Parent", nil)
	child := create("Later child", &parent.ID)
	grandchild := create("Later grandchild", &child.ID)
	change := domain.AgentChange{Action: "created", EntityType: "issue", EntityID: parent.ID, Undoable: true}
	if _, err := f.service.applyAgentChange(ctx, actor, domain.AgentToolCall{Name: "save_issue", Change: &change}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.IssueRecord(t.Context(), ws, parent.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected parent in trash, got %v", err)
	}
	if got, err := repo.IssueRecord(t.Context(), ws, child.ID); err != nil || got.ParentID != nil || got.Title != child.Title {
		t.Fatalf("expected detached child, got parent %v, title %q, err %v", got.ParentID, got.Title, err)
	}
	if got, err := repo.IssueRecord(t.Context(), ws, grandchild.ID); err != nil || derefString(got.ParentID) != child.ID {
		t.Fatalf("expected grandchild under child, got parent %v, err %v", got.ParentID, err)
	}
}

func TestAgentChangeRestorePending(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	change := &domain.AgentChange{Action: "created", EntityType: "view", EntityID: "old-view", State: "undone", Undoable: true, UpdatedAt: &now}
	call := &domain.AgentToolCall{ID: "call", Name: "save_view", Status: "completed", Arguments: json.RawMessage(`{"name":"Planning"}`), Change: change}
	reply := domain.AgentMessage{ID: "reply", Role: "assistant", CreatedAt: now, Parts: []domain.AgentMessagePart{{ID: "part", Type: "toolCall", ToolCall: call}}}
	session := domain.AgentSession{ID: "planning", SlugID: "planning", Title: "Planning", UserID: f.data.Viewer.ID, Location: "page", CreatedAt: now, UpdatedAt: now, Messages: []domain.AgentMessage{reply}}
	if err := repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer)), ws, "agent.session_created", session.ID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(slices.Clone(data.AgentSessions), session)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var creates, refused atomic.Int32
	var block atomic.Bool
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "view.created" {
			creates.Add(1)
		}
	})
	block.Store(true)
	repo.SetWriteCommitForTesting(t, false, func() error {
		if block.Load() && creates.Load() > 0 {
			refused.Add(1)
			return store.ErrWriteLockBusy
		}
		return nil
	}, nil, false)
	chat := f.host.URL + "/api/agent/sessions/" + session.ID
	restore := chat + "/messages/" + reply.ID + "/restore"
	input := map[string]any{"partIds": []string{"part"}}
	first := authRequest[changeRefusal](t, f.admin, http.MethodPost, restore, input, ws, http.StatusConflict)
	block.Store(false)
	if creates.Load() != 1 || refused.Load() < 2 || !strings.Contains(first.Error, "may already be restored") {
		t.Fatalf("creates %d refused %d error %q", creates.Load(), refused.Load(), first.Error)
	}
	reloaded := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, ws, http.StatusOK)
	status, raw := personalDataRequest(t, f.admin, http.MethodPost, restore, input, ws)
	var again changeRefusal
	if err := json.Unmarshal(raw, &again); err != nil {
		t.Fatal(err)
	}
	saved := findAgentChangePart(t, reloaded.Messages[0], "created", "view").ToolCall.Change
	if creates.Load() != 1 || status != http.StatusConflict || saved.Undoable || saved.Note != first.Error || again.Error != first.Error {
		t.Fatalf("creates %d reloaded %+v retry %q", creates.Load(), saved, again.Error)
	}
}

func agentViewChangeReply(t *testing.T) (scalePlatformFixture, *http.Request, domain.AgentSession, domain.AgentMessage) {
	t.Helper()
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	view := authRequest[domain.SavedView](t, f.admin, http.MethodPost, f.host.URL+"/api/views", map[string]string{"name": "Planning", "scope": "workspace", "resource": "issues"}, ws, http.StatusCreated)
	now := time.Now().UTC()
	session := domain.AgentSession{ID: "planning", SlugID: "planning", UserID: f.data.Viewer.ID, Title: "Planning", Location: "page", CreatedAt: now, UpdatedAt: now}
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer}
	ctx := workspaceFixtureContext(mcpRouteContext(t.Context(), actor))
	if err := repo.MutateWorkspace(ctx, ws, "agent.session_created", session.ID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(slices.Clone(data.AgentSessions), session)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	part := func(id, entity, state string) domain.AgentMessagePart {
		change := &domain.AgentChange{Action: "created", EntityType: "view", EntityID: entity, State: state, Undoable: true}
		call := &domain.AgentToolCall{ID: id, Name: "save_view", Status: "completed", Arguments: json.RawMessage(`{"name":"Planning"}`), Change: change}
		return domain.AgentMessagePart{ID: id, Type: "toolCall", Status: "completed", ToolCall: call}
	}
	reply := domain.AgentMessage{ID: "reply", Role: "assistant", CreatedAt: now, Parts: []domain.AgentMessagePart{part("saved", view.ID, ""), part("removed", "former-view", "undone")}}
	return f, (&http.Request{}).WithContext(withAgentReplyFields(ctx)), session, reply
}

func TestAgentChangeWorkspaceBusy(t *testing.T) {
	f, r, session, reply := agentViewChangeReply(t)
	change := reply.Parts[0].ToolCall.Change
	change.Action, change.Fields = "updated", []string{"name"}
	change.Before, change.After = json.RawMessage(`{"name":"Draft"}`), json.RawMessage(`{"name":"Planning"}`)
	if _, err := f.service.persistAgentCompletion(r, session, reply); err != nil {
		t.Fatal(err)
	}
	f.repository.SetLegacyViewQueueForTesting(0, time.Minute)
	var release func()
	agentChangeTargetsHook = func() { release = f.repository.HoldLegacyViewLaneForTesting() }
	ctx, refused, end := store.WithLegacyViewBusyRecorder(r.Context())
	defer end()
	url := f.host.URL + "/api/agent/sessions/" + session.ID + "/messages/" + reply.ID + "/undo"
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	f.service.applyAgentMessageChangesLocked(w, req, agentChangeActionInput{}, session.ID, reply.ID, true)
	agentChangeTargetsHook = nil
	if release != nil {
		release()
	}
	var failed changeRefusal
	if !refused() || w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &failed) != nil ||
		failed.Current.Outcomes["saved"] != "Not saved" || len(failed.Current.ConflictReasons) != 0 {
		t.Fatalf("busy undo: %d %v %v", w.Code, failed.Current.Outcomes, failed.Current.ConflictReasons)
	}
	retry := authRequest[changeAnswer](t, f.admin, http.MethodPost, url, map[string]any{}, f.data.Workspace.URLKey, http.StatusOK)
	if retry.Outcomes["saved"] != "Undone" {
		t.Fatalf("retry: %v", retry.Outcomes)
	}
}

func TestAgentChangeStreamingReply(t *testing.T) {
	f, r, session, reply := agentViewChangeReply(t)
	ws := f.data.Workspace.URLKey
	live := f.service.startAgentLiveReply(r, session.ID, session.UserID, reply.ID, reply.CreatedAt)
	defer live.release()
	snapshot := reply
	snapshot.Status, snapshot.UpdatedAt = agentMessageStreaming, &reply.CreatedAt
	live.write(snapshot)
	chat := f.host.URL + "/api/agent/sessions/" + session.ID
	stored := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, ws, http.StatusOK)
	if len(stored.Messages) != 1 || stored.Messages[0].Status != agentMessageStreaming || len(agentChangeParts(stored.Messages[0])) != 2 {
		t.Fatal("expected two saved changes on a streaming reply")
	}
	var writes atomic.Int32
	f.service.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "view.deleted" || event.Type == "view.created" || event.Type == "agent.message_changes" {
			writes.Add(1)
		}
	})
	base := chat + "/messages/" + reply.ID + "/"
	for _, step := range []struct{ action, part string }{{"undo", "saved"}, {"restore", "removed"}} {
		status, raw := personalDataRequest(t, f.admin, http.MethodPost, base+step.action, map[string]any{"partIds": []string{step.part}}, ws)
		var refusal changeRefusal
		if json.Unmarshal(raw, &refusal) != nil || status != http.StatusConflict || refusal.Error != "Wait for the reply to finish before using Undo or Restore." || writes.Load() != 0 {
			t.Errorf("%s during reply: status %d, message %q, writes %d", step.action, status, refusal.Error, writes.Load())
		}
	}
	if _, err := f.service.persistAgentCompletion(r, session, reply); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ action, want string }{{"undo", "Undone"}, {"restore", "Restored"}} {
		result := authRequest[changeAnswer](t, f.admin, http.MethodPost, base+step.action, map[string]any{"partIds": []string{"saved"}}, ws, http.StatusOK)
		if result.Outcomes["saved"] != step.want {
			t.Fatalf("%s after completion: %v", step.action, result.Outcomes)
		}
	}
}

func TestAgentChangeRequestedSteps(t *testing.T) {
	f, r, session, reply := agentViewChangeReply(t)
	ws := f.data.Workspace.URLKey
	disabled := &domain.AgentChange{Action: "deleted", EntityType: "customer", EntityID: "customer", Undoable: false}
	reply.Parts = append(reply.Parts,
		domain.AgentMessagePart{ID: "fixed", Type: "toolCall", ToolCall: &domain.AgentToolCall{ID: "fixed", Name: "delete_customer", Status: "completed", Change: disabled}},
		domain.AgentMessagePart{ID: "text", Type: "text", Text: "Done."})
	if _, err := f.service.persistAgentCompletion(r, session, reply); err != nil {
		t.Fatal(err)
	}
	base := f.host.URL + "/api/agent/sessions/" + session.ID + "/messages/" + reply.ID + "/"
	unavailable := []string{"missing", "fixed", "text"}
	for _, step := range []struct{ action, want string }{{"undo", "Undone"}, {"restore", "Restored"}} {
		refused := authRequest[changeRefusal](t, f.admin, http.MethodPost, base+step.action, map[string]any{"partIds": unavailable}, ws, http.StatusConflict)
		if refused.Error != "There is nothing to "+step.action+" in this reply" || len(refused.Current.Outcomes) != len(unavailable) {
			t.Errorf("%s refusal: %q %v", step.action, refused.Error, refused.Current.Outcomes)
		}
		ids := append(slices.Clone(unavailable), "saved")
		mixed := authRequest[changeAnswer](t, f.admin, http.MethodPost, base+step.action, map[string]any{"partIds": ids}, ws, http.StatusOK)
		if mixed.Outcomes["saved"] != step.want || len(mixed.Outcomes) != len(ids) {
			t.Errorf("%s mixed outcomes: %v", step.action, mixed.Outcomes)
		}
		for _, id := range unavailable {
			if refused.Current.Outcomes[id] != "Not saved" || mixed.Outcomes[id] != "Not saved" {
				t.Errorf("%s step %q: refusal %q, mixed %q", step.action, id, refused.Current.Outcomes[id], mixed.Outcomes[id])
			}
		}
	}
}

func TestAgentChangeIssueReplayTargets(t *testing.T) {
	for _, field := range []string{"estimate", "cycle"} {
		t.Run(field, func(t *testing.T) {
			f, r, session, reply := agentViewChangeReply(t)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			path := f.host.URL + "/api/teams/" + team
			create := map[string]any{"title": "Original", "teamId": team}
			args := map[string]any{}
			var changeRules func()
			if field == "estimate" {
				child := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams", map[string]string{"name": "Child", "key": "CHD"}, ws, http.StatusCreated)
				settings := func(zero bool) {
					authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, path+"/settings", map[string]any{"estimateType": "flow", "estimateAllowZero": zero}, ws, http.StatusOK)
				}
				settings(true)
				childPath := f.host.URL + "/api/teams/" + child.ID + "/settings"
				authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, childPath, map[string]any{"estimateAllowZero": true}, ws, http.StatusOK)
				authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, childPath, map[string]any{"parentTeamId": team}, ws, http.StatusOK)
				create["teamId"], create["estimate"], args[field] = child.ID, 0, 3.0
				changeRules = func() { settings(false) }
			} else {
				settings := func(auto bool) {
					authRequest[domain.CycleSettings](t, f.admin, http.MethodPatch, path+"/cycle-settings", map[string]any{"enabled": true, "autoCreate": true, "autoAddDueDate": auto}, ws, http.StatusOK)
				}
				settings(false)
				data := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, ws, http.StatusOK)
				cycle := currentCycle(&data, team)
				if cycle == nil {
					next := earliestUpcomingCycle(&data, team)
					if next == nil {
						t.Fatal("missing upcoming cycle")
					}
					started := authRequest[domain.Cycle](t, f.admin, http.MethodPost, f.host.URL+"/api/cycles/"+next.ID+"/start", nil, ws, http.StatusOK)
					cycle = &started
				}
				create["dueDate"], args[field] = cycle.EndsAt.Format("2006-01-02"), cycle.ID
				changeRules = func() { settings(true) }
			}
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", create, ws, http.StatusCreated)
			args["id"] = issue.ID
			before, _ := agentSnapshotOf(issue, "")
			capture := &agentChangeCapture{entity: "issue", action: "updated", before: &before, args: args}
			actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
			ctx := context.WithValue(mcpRouteContext(t.Context(), actor), agentChangeCaptureKey{}, capture)
			if _, err := f.service.callFlowTool(ctx, actor, "save_issue", args); err != nil {
				t.Fatal(err)
			}
			change := finishAgentChange(ws, capture, nil)
			if !change.Undoable || !slices.Contains(change.Fields, field) || field == "estimate" && !sameEstimate(issue.Estimate, 0) {
				t.Fatalf("unexpected change: %+v", change)
			}
			raw, _ := json.Marshal(args)
			call := &domain.AgentToolCall{ID: field, Name: "save_issue", Status: "completed", Arguments: raw, Change: change}
			reply.Parts = append(reply.Parts[:1], domain.AgentMessagePart{ID: field, Type: "toolCall", ToolCall: call})
			if _, err := f.service.persistAgentCompletion(r, session, reply); err != nil {
				t.Fatal(err)
			}
			changeRules()
			read := func() domain.Issue {
				return authRequest[domain.Issue](t, f.admin, http.MethodGet, f.host.URL+"/api/issue-records/"+issue.ID, nil, ws, http.StatusOK)
			}
			saved := read()
			undo := f.host.URL + "/api/agent/sessions/" + session.ID + "/messages/" + reply.ID + "/undo"
			answer := authRequest[changeAnswer](t, f.admin, http.MethodPost, undo, map[string]any{}, ws, http.StatusOK)
			want := agentChangeName(*change) + " changed after the agent's edit (" + strings.Join(change.Fields, ", ") + "), so nothing was changed"
			if answer.Outcomes["saved"] != "Undone" || answer.Outcomes[field] != "Conflict" || answer.ConflictReasons[field] != want {
				t.Errorf("outcomes %v, reasons %v", answer.Outcomes, answer.ConflictReasons)
			}
			if got := read(); got.Version != saved.Version || got.State.ID != saved.State.ID || optionalID(got.CycleID) != optionalID(saved.CycleID) || field == "estimate" && !sameEstimate(got.Estimate, 3) {
				t.Error("refused undo changed the issue")
			}
			refused := authRequest[changeRefusal](t, f.admin, http.MethodPost, undo, map[string]any{"partIds": []string{field}}, ws, http.StatusConflict)
			if refused.Error != want {
				t.Error(refused.Error)
			}
		})
	}
}

func TestAgentTeamMoveLeftAlone(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	ctx := mcpRouteContext(t.Context(), actor)
	createTeam := func(key string) string {
		return authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams", map[string]any{"name": key, "key": key}, ws, http.StatusCreated).ID
	}
	source, parent, child := createTeam("ESTA"), createTeam("ESTB"), createTeam("ESTC")
	settings := func(id string, body map[string]any) {
		authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+id+"/settings", body, ws, http.StatusOK)
	}
	settings(source, map[string]any{"estimateType": "flow"})
	settings(parent, map[string]any{"estimateType": "notUsed"})
	settings(child, map[string]any{"estimateType": "flow"})
	settings(child, map[string]any{"parentTeamId": parent})
	path := f.host.URL + "/api/issue-records"
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, path, map[string]any{"title": "Move", "teamId": source, "estimate": 3}, ws, http.StatusCreated)
	before, _ := agentSnapshotOf(issue, "")
	capture := &agentChangeCapture{entity: "issue", action: "updated", before: &before, args: map[string]any{"id": issue.ID, "team": child}}
	if _, err := f.service.callFlowTool(context.WithValue(ctx, agentChangeCaptureKey{}, capture), actor, "save_issue", capture.args); err != nil {
		t.Fatal(err)
	}
	call := domain.AgentToolCall{Name: "save_issue", Change: finishAgentChange(ws, capture, nil)}
	if call.Change.Undoable || !strings.Contains(call.Change.Note, "so the move was left alone") || len(call.Change.Before)+len(call.Change.After)+len(call.Change.Fields) != 0 {
		t.Fatalf("move card: %+v", call.Change)
	}
	moved, err := repo.IssueRecord(t.Context(), ws, issue.ID)
	if err != nil || moved.Team.ID != child || moved.Estimate != nil {
		t.Fatal(moved.Team.ID, err)
	}
	// Older cards kept the team argument but recorded only the estimate change.
	call.Arguments, _ = json.Marshal(capture.args)
	call.Change = &domain.AgentChange{Action: "updated", EntityType: "issue", EntityID: issue.ID, Undoable: true, Fields: []string{"estimate"}, Before: json.RawMessage(`{"estimate":3}`), After: json.RawMessage(`{"estimate":null}`)}
	for _, undo := range []bool{true, false} {
		if _, err := f.service.applyAgentChange(ctx, actor, call, undo); err == nil || !strings.Contains(err.Error(), "so the move was left alone") {
			t.Fatalf("undo=%v: %v", undo, err)
		}
		got, err := repo.IssueRecord(t.Context(), ws, issue.ID)
		if err != nil || got.Version != moved.Version || got.Team.ID != child || got.Estimate != nil {
			t.Fatal("move changed", err)
		}
	}
}

func TestAgentTeamArgumentUndoRestore(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	ctx := mcpRouteContext(t.Context(), actor)
	create := func(key, name, source, parent string) domain.Team {
		return authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams", map[string]any{
			"name": name, "key": key, "copyFromTeamId": source, "parentTeamId": parent,
		}, ws, http.StatusCreated)
	}
	a := create("TMA", "Same name", f.data.Teams[0].ID, "")
	b := create("TMB", a.Name, f.data.Teams[0].ID, "")
	named, err := f.service.callFlowTool(ctx, actor, "get_team", map[string]any{"query": a.Name})
	if err != nil {
		t.Fatal(err)
	}
	if named.(domain.Team).ID == b.ID {
		a, b = b, a
	}
	child := create("TMC", "Shared workflow", "", a.ID)
	for _, tc := range []struct {
		name         string
		from         domain.Team
		arg          string
		byIdentifier bool
	}{
		{"id", a, a.ID, false}, {"key", a, a.Key, false}, {"name", a, a.Name, true},
		{"different workflow", b, a.Name, false}, {"shared workflow", child, a.Key, true},
		{"shared workflow without old identifier", child, a.ID, false},
		{"same team with inherited status edit", child, child.Key, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Before", "teamId": tc.from.ID}, ws, http.StatusCreated)
			before, _ := agentSnapshotOf(issue, "")
			args := map[string]any{"id": issue.ID, "team": tc.arg, "title": "After"}
			target := a.ID
			if tc.arg == child.Key {
				target = child.ID
				states, err := f.service.issueWorkflow(store.WithColdTool(ctx), ws, child.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, state := range states {
					if !state.Reserved && state.Type == "started" && state.ID != issue.State.ID {
						args["state"] = state.ID
						break
					}
				}
			}
			if tc.byIdentifier {
				args["id"] = issue.Identifier
			}
			capture := &agentChangeCapture{entity: "issue", action: "updated", before: &before, args: args}
			raw, _ := json.Marshal(args)
			if _, err := f.service.callFlowTool(context.WithValue(ctx, agentChangeCaptureKey{}, capture), actor, "save_issue", args); err != nil {
				t.Fatal(err)
			}
			saved, err := repo.IssueRecord(t.Context(), ws, issue.ID)
			if err != nil || saved.Team.ID != target || saved.Title != "After" || (saved.State.ID != issue.State.ID) != (tc.from.ID == b.ID || target == child.ID) {
				t.Fatalf("saved team=%s state=%s original=%s err=%v", saved.Team.ID, saved.State.ID, issue.State.ID, err)
			}
			moved := tc.from.ID != saved.Team.ID
			card := finishAgentChange(ws, capture, nil)
			if card.Undoable == moved || moved && !strings.Contains(card.Note, "so the move was left alone") {
				t.Fatalf("unexpected move decision: %+v", card)
			}
			// The earlier card stored the new identifier and only changed issue fields.
			old := &domain.AgentChange{Action: "updated", EntityType: "issue", EntityID: issue.ID, Label: saved.Identifier, Undoable: true, Fields: []string{"title"}}
			left, right := map[string]string{"title": issue.Title}, map[string]string{"title": saved.Title}
			if issue.State.ID != saved.State.ID {
				old.Fields = []string{"state", "title"}
				left["state"], right["state"] = issue.State.ID, saved.State.ID
			}
			old.Before, _ = json.Marshal(left)
			old.After, _ = json.Marshal(right)
			if !moved && (!slices.Equal(card.Fields, old.Fields) || string(card.Before) != string(old.Before) || string(card.After) != string(old.After)) {
				t.Fatal("same-team card format changed")
			}
			for _, record := range []*domain.AgentChange{card, old} {
				call := domain.AgentToolCall{Name: "save_issue", Arguments: raw, Change: record}
				block := moved && (record == card || tc.byIdentifier || saved.State.ID != issue.State.ID)
				for _, undo := range []bool{true, false} {
					change, err := f.service.applyAgentChange(ctx, actor, call, undo)
					if block {
						if err == nil || !strings.Contains(err.Error(), "so the move was left alone") {
							t.Fatalf("undo=%v move: %v", undo, err)
						}
					} else if err != nil || (change.State == "undone") != undo {
						t.Fatalf("undo=%v state=%q err=%v", undo, change.State, err)
					}
					call.Change = &change
					want, state := "After", saved.State.ID
					if undo && !block {
						want, state = "Before", issue.State.ID
					}
					got, err := repo.IssueRecord(t.Context(), ws, issue.ID)
					if err != nil || got.Title != want || got.Team.ID != saved.Team.ID || got.State.ID != state || block && got.Version != saved.Version {
						t.Fatalf("undo=%v title=%q team=%s state=%s version=%d err=%v", undo, got.Title, got.Team.ID, got.State.ID, got.Version, err)
					}
				}
			}
		})
	}
}

func TestAgentTeamFormerIdentifierUndoRestore(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	ctx := mcpRouteContext(t.Context(), actor)
	create := func(key string) domain.Team {
		return authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams", map[string]any{"key": key, "name": key}, ws, http.StatusCreated)
	}
	from, to := create("SRC"), create("DST")
	path := f.host.URL + "/api/issue-records"
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, path, map[string]any{"teamId": from.ID, "title": "Before"}, ws, http.StatusCreated)
	moved := authRequest[domain.Issue](t, f.admin, http.MethodPatch, path+"/"+issue.ID, map[string]any{"teamId": to.ID}, ws, http.StatusOK)
	if moved.Identifier == issue.Identifier || !slices.Contains(moved.PreviousIdentifiers, issue.Identifier) {
		t.Fatal("move did not keep the former identifier")
	}

	args := map[string]any{"id": issue.Identifier, "team": to.Key, "title": "After"}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	call := domain.AgentToolCall{Name: "save_issue", Arguments: raw}
	capture := f.service.captureAgentToolChange(httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil), f.data, call)
	if capture == nil || capture.before == nil || capture.before.teamID != to.ID {
		t.Fatal("former identifier did not resolve to the current team")
	}
	if _, err := f.service.callFlowTool(context.WithValue(ctx, agentChangeCaptureKey{}, capture), actor, call.Name, args); err != nil {
		t.Fatal(err)
	}
	call.Change = finishAgentChange(ws, capture, nil)
	if !call.Change.Undoable || call.Change.Label != moved.Identifier || !slices.Equal(call.Change.Fields, []string{"title"}) {
		t.Fatalf("same-team edit: %+v", call.Change)
	}

	legacy := call
	legacy.Change = &domain.AgentChange{Action: "updated", EntityType: "issue", EntityID: issue.ID, Label: moved.Identifier,
		Undoable: true, Fields: call.Change.Fields, Before: call.Change.Before, After: call.Change.After}
	if _, err := f.service.applyAgentChange(ctx, actor, legacy, true); err == nil || !strings.Contains(err.Error(), agentMoveNote) {
		t.Fatalf("legacy card move check: %v", err)
	}
	for _, step := range []struct {
		undo  bool
		title string
	}{{true, "Before"}, {false, "After"}} {
		var stored domain.AgentToolCall
		if err := jsonClone(call, &stored); err != nil {
			t.Fatal(err)
		}
		change, err := f.service.applyAgentChange(ctx, actor, stored, step.undo)
		if err != nil || (change.State == "undone") != step.undo {
			t.Fatalf("undo=%v state=%q err=%v", step.undo, change.State, err)
		}
		call.Change = &change
		got, err := repo.IssueRecord(ctx, ws, issue.ID)
		if err != nil || got.Title != step.title || got.Team.ID != to.ID || got.Identifier != moved.Identifier {
			t.Fatalf("undo=%v title=%q team=%s identifier=%s err=%v", step.undo, got.Title, got.Team.ID, got.Identifier, err)
		}
	}
}

// Drop only the answer to the first commit containing this event.
func loseCardEventAnswer(t *testing.T, f scalePlatformFixture, kind, id string, rollback bool) *atomic.Bool {
	t.Helper()
	lost := new(atomic.Bool)
	q := pinnedRequestRebind(platformDatabaseFixtureScaleDatabaseConfig(t).Driver, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?")
	f.repository.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
		if !lost.Load() {
			var n int
			if err := tx.QueryRow(q, f.data.Workspace.ID, kind, id).Scan(&n); err != nil {
				_ = tx.Rollback()
				return err
			}
			if n > 0 && lost.CompareAndSwap(false, true) {
				if rollback {
					if err := tx.Rollback(); err != nil {
						return err
					}
					return sql.ErrConnDone
				}
				return loseUploadReply(tx)
			}
		}
		return tx.Commit()
	}, false)
	return lost
}

func TestAgentLateReplayKeepsUndoWarning(t *testing.T) {
	t.Run("batch", func(t *testing.T) {
		part := func(id, entity string) domain.AgentMessagePart {
			return domain.AgentMessagePart{ID: id, Type: "change", ToolCall: &domain.AgentToolCall{
				ID: "batch", Name: "delete_issue", Status: "completed", Change: &domain.AgentChange{EntityType: "issue", EntityID: entity, Action: "deleted", Undoable: true},
			}}
		}
		saved := part("saved", "second")
		saved.ToolCall.Change.State = "undone"
		chat := domain.AgentSession{Messages: []domain.AgentMessage{{Role: "assistant", Parts: []domain.AgentMessagePart{saved}}}}
		reply := domain.AgentMessage{ID: "old", Parts: []domain.AgentMessagePart{part("one", "first"), part("two", "second"), part("three", "third")}}
		if !keepLateAgentChanges(&chat, domain.AgentMessage{}, reply) || len(chat.Messages) != 2 {
			t.Fatal("expected missing batch members")
		}
		got := agentChangeParts(chat.Messages[0])
		if len(got) != 2 || got[0].ID != "one" || got[1].ID != "three" {
			t.Fatalf("unexpected batch parts %+v", got)
		}
	})

	f, r, session, reply := agentViewChangeReply(t)
	s, ws := f.service, f.data.Workspace.URLKey
	chat := f.host.URL + "/api/agent/sessions/" + session.ID
	if err := s.appendAgentSessionMessage(r, session.ID, agentMessageInput{Message: "Plan"}); err != nil {
		t.Fatal(err)
	}
	question := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, ws, http.StatusOK).Messages[0]
	live := s.startAgentLiveReply(r, session.ID, session.UserID, reply.ID, reply.CreatedAt)
	defer live.release()
	snapshot := reply
	snapshot.Parts, snapshot.Status, snapshot.UpdatedAt = nil, agentMessageStreaming, &reply.CreatedAt
	live.write(snapshot)
	if live.written == nil {
		t.Fatal("missing snapshot")
	}
	if err := s.replaceAgentSessionMessage(r, session.ID, question.ID, agentMessageEdit{Message: "Revised"}); err != nil {
		t.Fatal(err)
	}
	// The first call saved the fixture view. The new reply gets its completed result before the old reply finishes.
	reply.Parts = reply.Parts[:1]
	original := reply.Parts[0].ToolCall
	original.Result = mustJSON(t, map[string]string{"id": original.Change.EntityID})
	entry, first := s.agentToolCalls.begin(ws+"\x00"+session.ID+"\x00"+agentToolCallKey(*original), time.Now())
	if !first {
		t.Fatal("unexpected prior call")
	}
	entry.result, entry.change = original.Result, original.Change
	close(entry.done)
	replay := *original
	replay.Change, replay.Result = nil, nil
	result, err := s.executeAgentToolCallOnce(r, f.data, session, &replay)
	if err != nil || replay.Change == nil || replay.Change.EntityID != original.Change.EntityID {
		t.Fatalf("replay failed: %v", err)
	}
	replay.Result = result
	next := domain.AgentMessage{ID: "new-reply", Role: "assistant", CreatedAt: time.Now().UTC(), Parts: []domain.AgentMessagePart{{ID: "new-part", Type: "toolCall", Status: "completed", ToolCall: &replay}}}
	if _, err := s.persistAgentCompletion(r, session, next); err != nil {
		t.Fatal(err)
	}
	lost := loseCardEventAnswer(t, f, "view.deleted", original.Change.EntityID, false)
	refusal := authRequest[changeRefusal](t, f.admin, http.MethodPost, chat+"/messages/"+next.ID+"/undo", map[string]any{}, ws, http.StatusConflict)
	if !lost.Load() || refusal.Current.Outcomes["new-part"] != "This change may already be undone. Check it first." {
		t.Fatal("expected an uncertain Undo")
	}
	if _, err := s.persistAgentCompletion(r, session, reply); err != nil {
		t.Fatal(err)
	}
	saved := authRequest[domain.AgentSession](t, f.admin, http.MethodGet, chat, nil, ws, http.StatusOK)
	cards, warnings := 0, 0
	for _, m := range saved.Messages {
		for _, p := range agentChangeParts(m) {
			if p.ToolCall.Change.EntityID != original.Change.EntityID {
				continue
			}
			cards++
			if p.ToolCall.Change.Undoable {
				t.Errorf("message %s offers the uncertain change again", m.ID)
			}
			if p.ToolCall.Change.Note == refusal.Error {
				warnings++
			}
		}
	}
	if cards != 1 || warnings != 1 {
		t.Fatalf("got %d cards with %d saved warnings", cards, warnings)
	}
}

func TestAgentUndoFirstWarningLostAnswer(t *testing.T) {
	for _, outcome := range []string{"committed", "rolled back"} {
		t.Run(outcome, func(t *testing.T) {
			rollback := outcome == "rolled back"
			f, r, session, reply := agentViewChangeReply(t)
			ws := f.data.Workspace.URLKey
			reply.Parts = reply.Parts[:1]
			if _, err := f.service.persistAgentCompletion(r, session, reply); err != nil {
				t.Fatal(err)
			}
			lost := loseCardEventAnswer(t, f, "agent.message_changes", session.ID, rollback)
			url := f.host.URL + "/api/agent/sessions/" + session.ID + "/messages/" + reply.ID + "/undo"
			var deleted atomic.Int32
			f.repository.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "view.deleted" && e.AggregateID == reply.Parts[0].ToolCall.Change.EntityID {
					deleted.Add(1)
				}
			})
			defer f.repository.SetRealtimeSink(nil)
			status, _ := personalDataRequest(t, f.admin, http.MethodPost, url, map[string]any{}, ws)
			if !lost.Load() {
				t.Fatal("missing lost marker answer")
			}
			read, err := f.repository.ReadAgentConversation(t.Context(), ws, session.UserID, session.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			change := lastAgentMessage(read.Session).Parts[0].ToolCall.Change
			if rollback {
				if status != http.StatusConflict || deleted.Load() != 0 || !change.Undoable || change.Note != "" || change.State != "" {
					t.Fatalf("status %d, deletes %d, change %+v", status, deleted.Load(), change)
				}
				return
			}
			if status != http.StatusOK || deleted.Load() != 1 || change.State != "undone" {
				t.Fatalf("status %d, deletes %d, state %q, note %q", status, deleted.Load(), change.State, change.Note)
			}
		})
	}
}
