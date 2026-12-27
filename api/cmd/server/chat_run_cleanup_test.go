package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestChatRunCleanupResumesAfterInterruption(t *testing.T) {
	repo := selectedFixtureStore(t)
	ctx := t.Context()
	data := repo.Bootstrap()
	key := data.Workspace.URLKey
	principal, err := json.Marshal(agentRunPrincipal{Mode: agentRunModeUser, UserID: data.Viewer.ID})
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := repo.EnqueueAgentRun(ctx, store.AgentRunInput{WorkspaceKey: key, SessionID: "chat", Kind: store.AgentRunKindChat, Principal: principal})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendAgentRunActivity(ctx, run, 1, []byte("reply")); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendAgentRunChange(ctx, run, "save_issue", nil, domain.AgentChange{Action: "updated"}); err != nil {
		t.Fatal(err)
	}

	var starts atomic.Int64
	counted := store.WithSQLTransactionCountForTesting(ctx, &starts)
	interrupted, cancel := context.WithCancel(counted)
	defer cancel()
	interrupted = store.WithSQLStatementObserver(interrupted, func(query string) {
		if strings.HasPrefix(query, "DELETE FROM agent_run_changes ") {
			cancel()
		}
	})
	if err := repo.DeleteAgentSessionRuns(interrupted, key, []string{run.SessionID}); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted cleanup: %v", err)
	}
	if activities, err := repo.AgentRunActivities(ctx, run.ID, 1, 0); err != nil || len(activities) != 0 {
		t.Fatalf("first delete did not commit: %d activities, %v", len(activities), err)
	}
	if changes, err := repo.AgentRunChanges(ctx, run.ID); err != nil || len(changes) != 1 {
		t.Fatalf("expected one pending change, got %d, %v", len(changes), err)
	}
	if _, err := repo.AgentRun(ctx, run.ID); err != nil {
		t.Fatalf("run missing before retry: %v", err)
	}

	// Erasure can finish without the purged session ID.
	if err := repo.DeleteUserChatRuns(counted, key, data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if changes, err := repo.AgentRunChanges(ctx, run.ID); err != nil || len(changes) != 0 {
		t.Errorf("after retry: %d changes, %v", len(changes), err)
	}
	if _, err := repo.AgentRun(ctx, run.ID); !errors.Is(err, store.ErrAgentRunNotFound) {
		t.Errorf("run after retry: %v", err)
	}
	if n := starts.Load(); n != 0 {
		t.Errorf("expected standalone deletes, got %d explicit transactions", n)
	}
}

func TestChatPurgeDrainsExpiredSessions(t *testing.T) {
	s := &server{store: selectedFixtureStore(t), uploadPath: t.TempDir()}
	key := s.store.Bootstrap().Workspace.URLKey
	now := time.Now().UTC()
	old := now.Add(-trashRetention - time.Hour)
	if err := s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "agent.session_created", "chat", nil, func(data *domain.Bootstrap) error {
		for i := range trashPurgeBatch + 1 {
			data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: fmt.Sprintf("expired_%d", i), UserID: data.Viewer.ID, DeletedAt: &old, CreatedAt: old, UpdatedAt: old})
		}
		data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: "recent", UserID: data.Viewer.ID, DeletedAt: &now, CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.maintainStorage(t.Context(), now, 0, false)
	data, ok := s.store.WorkspaceMetadataFields(key, "agentSessions")
	if !ok || !slices.ContainsFunc(data.AgentSessions, func(chat domain.AgentSession) bool { return chat.ID == "recent" }) {
		t.Fatal("missing recent chat")
	}
	for _, chat := range data.AgentSessions {
		if strings.HasPrefix(chat.ID, "expired_") {
			t.Errorf("expired chat %s remains after maintenance", chat.ID)
		}
	}
}
