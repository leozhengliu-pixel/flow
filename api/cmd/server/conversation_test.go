package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleAIConversationGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	db := newScaleDatabase(t)
	owner := db.users[0]
	requestContext := func(user domain.User) context.Context {
		ctx := store.ContextWithActor(t.Context(), user)
		ctx = context.WithValue(ctx, authUserContextKey{}, user)
		return context.WithValue(ctx, workspaceKeyContextKey{}, db.key)
	}
	long := strings.Repeat("x", 3<<20)
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(requestContext(owner)), db.key, "scale_p18.seeded", "", nil, func(data *domain.Bootstrap) error {
		data.AIConversations = []domain.AIConversation{
			{ID: "p18-large", UserID: owner.ID, Context: map[string]any{"history": long}},
			{ID: "p18-small", UserID: owner.ID, Context: map[string]any{"keep": true}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var large, small domain.AIConversation
	for _, spec := range []struct {
		user   domain.User
		id     string
		status int
		result *domain.AIConversation
	}{
		{owner, "p18-large", http.StatusOK, &large},
		{owner, "p18-small", http.StatusOK, &small},
		{db.users[1], "p18-large", http.StatusNotFound, nil},
		{db.users[1], "p18-small", http.StatusNotFound, nil},
		{owner, "p18-missing", http.StatusNotFound, nil},
	} {
		r := httptest.NewRequest(http.MethodPatch, "/api/ai/conversations/"+spec.id, strings.NewReader(`{"title":"Edited by owner"}`)).WithContext(requestContext(spec.user))
		r.SetPathValue("id", spec.id)
		w := httptest.NewRecorder()
		(&server{store: db.repo}).updateAIConversation(w, r)
		if w.Code != spec.status || spec.result != nil && json.Unmarshal(w.Body.Bytes(), spec.result) != nil {
			t.Fatalf("%s update: status=%d want=%d response_bytes=%d", spec.id, w.Code, spec.status, w.Body.Len())
		}
	}
	if large.Context["history"] != long || small.Context["keep"] != true {
		t.Fatal("editing the title lost conversation context")
	}
	db.reopen(t)
	for _, edited := range []domain.AIConversation{large, small} {
		rows := db.query(t, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='aiConversations' ORDER BY record_key`, db.key)
		var raw []byte
		var saved domain.AIConversation
		for rows.Next() {
			if rows.Scan(&raw) != nil || json.Unmarshal(raw, &saved) != nil {
				t.Fatal("invalid stored conversation")
			}
			if saved.ID == edited.ID {
				break
			}
		}
		rows.Close()
		if saved.ID != edited.ID || saved.Title != "Edited by owner" || saved.UserID != owner.ID || !saved.UpdatedAt.Equal(edited.UpdatedAt) || saved.UpdatedAt.IsZero() {
			t.Fatalf("%s reopened conversation has wrong owner, title or update time", edited.ID)
		}
	}
}

func TestScaleConversationIdentityGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	repo, actor, ctx := costScaleFixture(t)
	service := &server{store: repo}
	deleted := time.Now().UTC()
	file := domain.AgentMessageAttachment{Name: "context.txt", ContentType: "text/plain", Size: 20, URL: "/uploads/context.txt"}
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), actor.WorkspaceKey, "scale_p18.seeded", "", nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = []domain.AgentSession{
			{ID: "p18-deleted", SlugID: "p18-live", UserID: actor.User.ID, DeletedAt: &deleted, Messages: []domain.AgentMessage{{ID: "p18-old-message", Content: "Deleted reply", Attachments: []domain.AgentMessageAttachment{file}}}},
			{ID: "p18-live", SlugID: "p18-shared", UserID: actor.User.ID, Messages: []domain.AgentMessage{{ID: "p18-message", Content: "Complete reply", Status: agentMessageStreaming}}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"p18-live", "p18-shared"} {
		r := httptest.NewRequest(http.MethodGet, "/api/agent/sessions/"+ref, nil).WithContext(ctx)
		r.SetPathValue("id", ref)
		w := httptest.NewRecorder()
		service.getAgentSession(w, r)
		var session domain.AgentSession
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &session) != nil || session.ID != "p18-live" {
			t.Fatalf("ref=%s resolved a deleted alias: status=%d", ref, w.Code)
		}
	}
	reply, streaming := service.workerChatStoredReply(ctx, actor.WorkspaceKey, "p18-live", actor.User.ID, "p18-message")
	if !streaming || reply.Content != "Complete reply" {
		t.Fatal("worker ID was shadowed by another session's slug")
	}
	if reply, streaming := service.workerChatStoredReply(ctx, actor.WorkspaceKey, "p18-deleted", actor.User.ID, "p18-old-message"); reply.Content != "Deleted reply" || streaming {
		t.Fatal("worker recovery lost a deleted session")
	}
	probe, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, actor.WorkspaceKey)
	if err != nil {
		t.Fatal(err)
	}
	service.store = probe
	service.agent.ToolsEnabled, service.agent.WriteTools = true, true
	principal, err := json.Marshal(agentRunPrincipal{Mode: agentRunModeApp, UserID: actor.User.ID, AppUserID: "p18-app"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"chat": workerChatRunInfo{MessageID: workerChatMessagePrefix + "p18"}})
	if err != nil {
		t.Fatal(err)
	}
	run := store.AgentRun{WorkspaceKey: actor.WorkspaceKey, Kind: store.AgentRunKindChat, Principal: principal, Payload: payload}
	for _, spec := range []struct {
		ref   string
		files []domain.AgentMessageAttachment
	}{{"p18-deleted", []domain.AgentMessageAttachment{file}}, {"p18-live", nil}, {"p18-shared", nil}} {
		run.SessionID = spec.ref
		toolCtx, closeRead := service.agentRunSessionToolContext(ctx, run)
		matches := slices.Equal(agentSessionFiles(toolCtx), spec.files)
		attachOffered := service.canOfferAgentDocumentAttachment(toolCtx)
		closeRead()
		if !matches {
			t.Fatalf("worker file inputs for %s changed", spec.ref)
		}
		if attachOffered != (spec.ref == "p18-live") {
			t.Fatalf("document attachment tool eligibility for %s: %t", spec.ref, attachOffered)
		}
	}
	if probe.WorkspaceMetadataDecodes() != 0 || probe.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("session file tools decoded workspace metadata or retained work after close")
	}
}
