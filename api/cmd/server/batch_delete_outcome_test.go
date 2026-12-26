package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func batchDeleteFixture(t *testing.T, tool string, count int) (*server, mcpActor, []any) {
	t.Helper()
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	ids := make([]any, count)
	for i := range ids {
		title := []string{"First", "Second", "Third"}[i]
		if tool == "delete_issue" {
			ids[i] = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				domain.IssueCreateInput{Title: title, TeamID: f.data.Teams[0].ID}, ws, http.StatusCreated).ID
		} else {
			ids[i] = authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
				map[string]string{"title": title}, ws, http.StatusCreated).ID
		}
	}
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	return &server{store: repo, uploadPath: t.TempDir()}, actor, ids
}

func TestMCPBatchDeleteOutcomes(t *testing.T) {
	for _, tool := range []string{"delete_issue", "delete_document"} {
		t.Run(tool, func(t *testing.T) { checkBatchDeleteOutcomes(t, tool, false) })
	}
}

func TestAgentRunBatchDeleteOutcomes(t *testing.T) {
	checkBatchDeleteOutcomes(t, "delete_issue", true)
}

func checkBatchDeleteOutcomes(t *testing.T, tool string, agent bool) {
	t.Helper()
	s, actor, ids := batchDeleteFixture(t, tool, 3)
	request, _ := store.WithInteractiveWrite(mcpRouteContext(t.Context(), actor), time.Time{}, s.store)
	ctx := store.WithToolWriteOutcome(request)
	if tool == "delete_issue" && !agent {
		s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(item context.Context, _ string, apply func() error) error {
			if store.WriteAdmissionFrom(item) != store.WriteAdmissionFrom(ctx) {
				t.Error("delete received a new admission")
			}
			if store.WriteMayHaveCommitted(item) {
				t.Error("delete started with a commit mark")
			}
			return apply()
		}))
		defer s.store.SetWorkspaceCoordinator(nil)
	}
	commits := 0
	s.store.SetWriteCommitForTesting(t, true, nil, func(tx *sql.Tx) error {
		commits++
		if commits != 2 {
			return tx.Commit()
		}
		// The second delete loses its reply. The third cannot get a
		// tool slot, so it never starts the delete's SQL.
		s.toolCallLimiter = newToolCallLimiter(1)
		s.toolCallLimiter.slots <- struct{}{}
		t.Cleanup(store.SetInteractiveWriteAdmissionBudgetForTesting(time.Millisecond))
		return loseUploadReply(tx)
	}, tool == "delete_document")
	args := map[string]any{"ids": ids}
	var result any
	var err error
	if agent {
		s.agent.ToolsEnabled, s.agent.WriteTools = true, true
		run, _, runErr := s.store.EnqueueAgentRun(t.Context(), store.AgentRunInput{WorkspaceKey: actor.WorkspaceKey, Kind: store.AgentRunKindChat, SessionID: "batch-delete"})
		if runErr != nil {
			t.Fatal(runErr)
		}
		grant := &agentRunGrant{run: run, principal: agentRunPrincipal{Mode: agentRunModeUser, UserID: actor.User.ID}}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
		result, _, err = s.callAgentRunTool(r, grant, tool, args)
	} else {
		result, err = s.callFlowTool(ctx, actor, tool, args)
	}
	if err != nil || commits != 2 {
		t.Fatalf("delete commits=%d err=%v", commits, err)
	}
	receipt := result.(map[string]any)
	items := receipt["items"].([]any)
	if receipt["deleted"] != 1 || len(items) != 1 || items[0].(map[string]any)["id"] != ids[0] {
		t.Fatalf("confirmed deletes: %v", receipt)
	}
	failures := receipt["errors"].([]map[string]string)
	if len(failures) != 2 || failures[1]["id"] != ids[2] || failures[1]["error"] != writeLockBusyMessage {
		t.Errorf("expected a definite refusal for the third delete: %v", failures)
	}
	if len(failures) != 2 || failures[0]["id"] != ids[1] || failures[0]["error"] != writeUnconfirmedMessage {
		t.Errorf("expected an unconfirmed second delete: %v", failures)
	}
	if !store.WriteMayHaveCommitted(ctx) || !store.WriteMayHaveCommitted(request) {
		t.Error("the batch and its request must retain the commit mark")
	}
}

func TestMCPBatchDeleteUnconfirmed(t *testing.T) {
	s, actor, ids := batchDeleteFixture(t, "delete_issue", 1)
	request, admission := store.WithInteractiveWrite(mcpRouteContext(t.Context(), actor), time.Time{}, s.store)
	ctx := store.WithToolWriteOutcome(request)
	s.store.SetWriteCommitForTesting(t, true, nil, loseUploadReply, false)
	_, err := s.callFlowTool(ctx, actor, "delete_issue", map[string]any{"ids": ids})
	if err == nil || !strings.Contains(err.Error(), writeUnconfirmedMessage) || strings.Contains(err.Error(), "nothing was deleted") || strings.Contains(err.Error(), "retry") {
		t.Errorf("unconfirmed batch: %v", err)
	}
	w := &writeAdmissionWriter{ResponseWriter: httptest.NewRecorder(), ctx: request, admission: admission}
	if !store.WriteMayHaveCommitted(ctx) || !writeStoreBusy(w, store.ErrWriteLockBusy) || w.Header().Get("Retry-After") != "" {
		t.Fatal("the enclosing request must not invite a repeat")
	}
}

func TestMCPBatchDeleteIssueMissedInstall(t *testing.T) {
	s, actor, ids := batchDeleteFixture(t, "delete_issue", 1)
	s.store.SetWriteCommitForTesting(t, true, nil, nil, true)
	result, err := s.callFlowTool(mcpRouteContext(t.Context(), actor), actor, "delete_issue", map[string]any{"ids": ids})
	if err != nil || result.(map[string]any)["deleted"] != 1 {
		t.Fatalf("confirmed delete: %v, %v", result, err)
	}
	if _, err := s.store.IssueRecord(t.Context(), actor.WorkspaceKey, ids[0].(string)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("read after confirmed delete: %v", err)
	}
}
