package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func publicToolLimitFixture(t *testing.T) (*server, mcpActor) {
	t.Helper()
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "tool.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	data := repo.Bootstrap()
	view, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	actor := mcpActor{WorkspaceKey: data.Workspace.URLKey, User: data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	return &server{store: view, uploadPath: t.TempDir()}, actor
}

func publicLimitCall(t *testing.T, ctx context.Context, s *server, actor mcpActor, name string, args map[string]any) map[string]any {
	t.Helper()
	ctx = mcpRouteContext(ctx, actor)
	tool, ok := flowToolByName(name)
	if !ok {
		t.Fatal(name)
	}
	w := httptest.NewRecorder()
	s.callMCPPublicTool(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil), 1, ctx, actor, tool, args)
	var response map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil {
		t.Fatalf("tool response status %d", w.Code)
	}
	return response
}

func TestPublicMCPReadDeadline(t *testing.T) {
	s, actor := publicToolLimitFixture(t)
	logs := captureServerLogs(t)
	synctest.Test(t, func(t *testing.T) {
		s.toolCallLimiter = newToolCallLimiter(1)
		// The body and authentication took longer than the read allowance.
		start := time.Now()
		ctx := context.WithValue(t.Context(), requestStartedKey{}, start.Add(-2*time.Minute))
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer time.AfterFunc(61*time.Second, cancel).Stop()
		release := s.store.HoldLegacyViewLaneForTesting()
		defer release()
		reply := publicLimitCall(t, ctx, s, actor, "list_issues", map[string]any{})
		if got := mcpToolErrorText(t, reply); got != "The tool timed out. Please retry." || time.Since(start) != time.Minute {
			t.Fatalf("read returned %q after %v", got, time.Since(start))
		}
		if len(s.toolCalls().slots) != 0 || s.store.LegacyViewWaitingForTesting() != 0 || ctx.Err() != nil {
			t.Fatal("read retained its slot or waiter, or cancelled the caller")
		}
		if !strings.Contains(logs.String(), "tool=list_issues") || !strings.Contains(logs.String(), "cause=timeout") {
			t.Fatal(logs.String())
		}
	})
}

func TestPublicMCPSlotDeadline(t *testing.T) {
	s, actor := publicToolLimitFixture(t)
	logs := captureServerLogs(t)
	synctest.Test(t, func(t *testing.T) {
		s.toolCallLimiter = newToolCallLimiter(1)
		s.toolCalls().slots <- struct{}{}
		create := func(ctx context.Context) map[string]any {
			return publicLimitCall(t, ctx, s, actor, "save_document", map[string]any{"title": "Slot retry", "idempotencyKey": "slot-retry"})
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		defer time.AfterFunc(61*time.Second, cancel).Stop()
		start := time.Now()
		got := mcpToolErrorText(t, create(ctx))
		if time.Since(start) != time.Minute || len(s.toolCalls().slots) != 1 || got != writeLockBusyMessage || !strings.Contains(logs.String(), "cause=tool_slot_busy") {
			t.Fatalf("slot refusal after %v: %q, %s", time.Since(start), got, logs.String())
		}
		<-s.toolCalls().slots
		writes := 0
		s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, _ string, apply func() error) error {
			writes++
			time.Sleep(61 * time.Second)
			if _, bounded := ctx.Deadline(); bounded || ctx.Err() != nil {
				t.Fatal("slot wait limited the admitted write")
			}
			return apply()
		}))
		defer s.store.SetWorkspaceCoordinator(nil)
		saved := mcpSuccessfulReceipt(t, create(t.Context()))
		if saved["id"] == nil || writes != 1 || len(s.toolCalls().slots) != 0 {
			t.Fatalf("same-key retry: writes=%d slots=%d", writes, len(s.toolCalls().slots))
		}
	})
}
