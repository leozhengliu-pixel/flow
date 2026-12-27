package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestAgentHistoryPages(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	key, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
	now := time.Now().UTC().Truncate(time.Second)
	chats := make([]domain.AgentSession, 60)
	for i := range chats {
		at := now.Add(-time.Duration(i) * time.Hour)
		id := fmt.Sprintf("history-%02d", i)
		chats[i] = domain.AgentSession{ID: id, SlugID: id, UserID: owner, Title: "Chat " + id, Location: "page", CreatedAt: at, UpdatedAt: at}
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.chat", "", nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append([]domain.AgentSession{
			{ID: "removed", UserID: owner, DeletedAt: &now, CreatedAt: now, UpdatedAt: now},
			{ID: "other", UserID: "another-user", CreatedAt: now, UpdatedAt: now},
		}, chats...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := authRequest[[]domain.AgentSession](t, f.admin, http.MethodGet, f.host.URL+"/api/agent/sessions", nil, key, http.StatusOK)
	if len(got) != len(chats) {
		t.Fatalf("history without a cursor returned %d chats, want %d", len(got), len(chats))
	}
	for i, want := range chats {
		if got[i].ID != want.ID || got[i].Title != want.Title || got[i].UserID != owner {
			t.Fatalf("chat %d: got %q, want %q for the viewer", i, got[i].ID, want.ID)
		}
	}
}
