package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestChatRunLockOrder(t *testing.T) {
	repo := selectedFixtureStore(t)
	key := repo.Bootstrap().Workspace.URLKey
	run, _, err := repo.EnqueueAgentRun(t.Context(), store.AgentRunInput{WorkspaceKey: key, SessionID: "chat", Kind: store.AgentRunKindChat})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := repo.ClaimAgentRuns(t.Context(), store.AgentRunClaim{Owner: "worker", Free: map[int]int{0: 1}})
	if err != nil || len(claimed) != 1 || claimed[0].ID != run.ID {
		t.Fatalf("claim: %d runs, %v", len(claimed), err)
	}
	run = claimed[0]
	// Match the child order in the workspace rename and purge catalog.
	tables := []string{"agent_run_activities", "agent_run_changes", "agent_run_keys", "agent_run_states", "agent_run_tokens", "agent_run_tool_calls", "agent_session_states", "agent_runs"}
	var statements []string
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		statements = append(statements, query)
	})
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, q := range statements {
			for _, table := range tables {
				if strings.Contains(q, " "+table) && !slices.Contains(got, table) {
					if table == "agent_runs" && strings.Contains(q, "id>?") {
						continue // Unlocked page selection.
					}
					got = append(got, table)
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("first table accesses %v, want %v", got, want)
		}
		statements = nil
	}
	for i := range 2 {
		seq, err := repo.AppendAgentRunChange(ctx, run, "save_issue", nil, domain.AgentChange{Action: "updated"})
		if err != nil || seq != int64(i+1) {
			t.Fatalf("change %d: seq=%d, %v", i, seq, err)
		}
		check("agent_run_changes", "agent_runs")
		if err := repo.UpdateAgentSessionStateForRun(ctx, run, &store.AgentSessionState{Data: []byte("reply")}); err != nil {
			t.Fatal(err)
		}
		check("agent_session_states", "agent_runs")
	}
	if err := repo.CreateAgentRunToken(t.Context(), run, "fixture-hash", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.FinishAgentRun(ctx, run.ID, "other", store.AgentRunResult{Status: store.AgentRunDone}, time.Now()); !errors.Is(err, store.ErrAgentRunLeaseLost) {
		t.Fatalf("wrong owner finish: %v", err)
	}
	check("agent_run_tokens", "agent_runs")
	if _, err := repo.AgentRunForToken(t.Context(), "fixture-hash", time.Now()); err != nil {
		t.Fatalf("token after refused finish: %v", err)
	}
	if _, err := repo.FinishAgentRun(ctx, run.ID, run.LeaseOwner, store.AgentRunResult{Status: store.AgentRunDone}, time.Now()); err != nil {
		t.Fatal(err)
	}
	check("agent_run_tokens", "agent_runs")
	if err := repo.DeleteAgentSessionRuns(ctx, key, []string{run.SessionID}); err != nil {
		t.Fatal(err)
	}
	check(tables...)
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
