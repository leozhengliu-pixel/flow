package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The store closes outside the bubble. After the last release, even an
// image touched just before its idle callback has a full interval to expire.
func expirePublicToolImages() {
	synctest.Wait()
	idle := envDuration("FLOW_COLD_DECODE_CACHE_IDLE", 5*time.Minute)
	time.Sleep(max(idle, 5*time.Minute) + time.Second)
	synctest.Wait()
}

func publicToolLimitFixture(t *testing.T) (*server, mcpActor) {
	t.Helper()
	repo, actor, _ := newMCPToolTestContext(t)
	view, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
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
		defer expirePublicToolImages()
		s.toolCallLimiter = newToolCallLimiter(1)
		// The body and authentication took longer than the read allowance.
		start := time.Now()
		ctx := context.WithValue(t.Context(), requestStartedKey{}, start.Add(-2*time.Minute))
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer time.AfterFunc(61*time.Second, cancel).Stop()
		release := s.store.HoldLegacyViewLaneForTesting()
		defer release()
		reply := publicLimitCall(t, ctx, s, actor, "list_issues", map[string]any{"assignee": "Alex"})
		if got := mcpToolErrorText(t, reply); got != "The tool timed out. Please retry." || time.Since(start) != time.Minute {
			t.Fatalf("read returned %q after %v", got, time.Since(start))
		}
		if len(s.toolCalls().slots) != 0 || s.store.LegacyViewWaitingForTesting() != 0 || ctx.Err() != nil {
			t.Fatal("read retained its slot or waiter, or cancelled the caller")
		}
		if strings.Count(logs.String(), "tool=list_issues") != 1 || !strings.Contains(logs.String(), "cause=timeout") {
			t.Fatal(logs.String())
		}
	})
}

func TestPublicMCPSlotDeadline(t *testing.T) {
	s, actor := publicToolLimitFixture(t)
	logs := captureServerLogs(t)
	synctest.Test(t, func(t *testing.T) {
		defer expirePublicToolImages()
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
		if time.Since(start) != time.Minute || len(s.toolCalls().slots) != 1 || got != writeLockBusyMessage || strings.Count(logs.String(), "tool=save_document") != 1 || !strings.Contains(logs.String(), "cause=tool_slot_busy") {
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

func TestPublicMCPDeadlineScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, name := range []string{
			"get_document", "list_document_history", "get_document_permissions", "list_documents", "search_documents",
			"count_issues", "search_documentation", "extract_images", "list_agent_sessions", "get_agent_session", "save_document",
			transcribeMediaTool, webSearchToolName, fetchURLToolName, readFileTool, attachSessionFileTool,
			chatGroupRequestTool, loopQuestionTool, "external_search", "list_future_tool",
		} {
			// Read access alone never puts a tool on the list.
			ctx, cancel := publicMCPToolContext(t.Context(), nil, flowMCPTool{Name: name, Access: "read"})
			if _, ok := ctx.Deadline(); ok {
				t.Errorf("%s received a read deadline", name)
			}
			cancel()
		}
		for _, name := range []string{"list_issues", "get_issue", "search_issues", "get_project"} {
			tool, ok := flowToolByName(name)
			if !ok {
				t.Fatal(name)
			}
			ctx, cancel := publicMCPToolContext(t.Context(), nil, tool)
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != time.Minute {
				t.Errorf("%s missing one-minute deadline", name)
			}
			limiter := newToolCallLimiter(1)
			limiter.slots <- struct{}{}
			if _, _, err := limiter.acquire(ctx); err != errToolSlotBusy || len(limiter.slots) != 1 {
				t.Fatalf("full slot for %s: %v", name, err)
			}
			cancel()
			ctx, cancel = publicMCPToolContext(t.Context(), &agentRunGrant{}, tool)
			if _, ok := ctx.Deadline(); ok || ctx.Value(publicToolSlotKey{}) != nil {
				t.Errorf("agent run received a public limit for %s", name)
			}
			cancel()
			tool.Access = "write"
			ctx, cancel = publicMCPToolContext(t.Context(), nil, tool)
			if _, ok := ctx.Deadline(); ok {
				t.Errorf("write received a deadline for %s", name)
			}
			cancel()
		}
	})
}

func TestPublicMCPWorkflowDeadline(t *testing.T) {
	s, actor := publicToolLimitFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer expirePublicToolImages()
		s.toolCallLimiter = newToolCallLimiter(1)
		release := s.store.HoldLegacyViewLaneForTesting()
		timer := time.AfterFunc(61*time.Second, release)
		defer func() {
			if timer.Stop() {
				release()
			}
		}()
		start := time.Now()
		reply := publicLimitCall(t, t.Context(), s, actor, "list_issues", map[string]any{"state": "Todo"})
		if elapsed := time.Since(start); elapsed != time.Minute || len(s.toolCalls().slots) != 0 || s.store.LegacyViewWaitingForTesting() != 0 {
			t.Fatalf("workflow lookup released its slot after %v", elapsed)
		}
		if got := mcpToolErrorText(t, reply); got != "The tool timed out. Please retry." {
			t.Fatal(got)
		}
	})
}

func TestMCPLongCall(t *testing.T) {
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	if config.Driver == "sqlite" {
		config.MaxOpenConns = 1
	}
	withSessionServer(t, config, func(t *testing.T, s *server, handler http.Handler) {
		f := mcpContractFixture{repository: s.store, data: s.store.Bootstrap()}
		key := f.addMCPKey(t, "long-call", f.data.Viewer.ID, []string{"read", "write"}, nil)
		s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WriteTools, s.agent.WorkerSecret = true, true, true, testWorkerSecret
		_, token := startWorkerTestRun(t, s, handler, store.AgentRunInput{WorkspaceKey: f.data.Workspace.URLKey, SessionID: "long-call", Kind: store.AgentRunKindChat}, agentRunPrincipal{Mode: agentRunModeUser, UserID: f.data.Viewer.ID})
		for _, tc := range []struct{ auth, cause string }{{token, "none"}, {key, "canceled"}} {
			logs := captureServerLogs(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := len(s.store.Bootstrap().Documents)
			s.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				if event.Type != "document.created" {
					return
				}
				time.Sleep(29 * time.Second)
				if strings.Contains(logs.String(), "tool=save_document") {
					t.Error("early tool warning")
				}
				time.Sleep(2 * time.Second)
				got := logs.String()
				if strings.Count(got, "tool=save_document") != 1 || !strings.Contains(got, "level=WARN") ||
					!strings.Contains(got, "stage=mcp.run") || !strings.Contains(got, "elapsed_ms=30000") {
					t.Error("expected one warning during the write at 30 seconds")
				}
				if tc.cause == "canceled" {
					cancel()
					synctest.Wait()
					if !strings.Contains(logs.String(), "cause=canceled") {
						t.Error("caller departure was not reported while the write was still active")
					}
				}
			})
			call := func(ctx context.Context) map[string]any {
				args := map[string]any{"title": "private_title_" + tc.cause, "idempotencyKey": "private_key"}
				return mcpSuccessfulReceipt(t, callMCPReceipt(t, ctx, handler, tc.auth, "private_key", "save_document", args))
			}
			first := call(ctx)
			got := logs.String()
			if strings.Count(got, "tool=save_document") != 2 || !strings.Contains(got, "cause="+tc.cause) ||
				strings.Contains(got, "private_") || strings.Contains(got, f.data.Viewer.ID) {
				t.Errorf("expected one safe follow-up with cause %s", tc.cause)
			}
			if retry := call(t.Context()); first["id"] == nil || !reflect.DeepEqual(first, retry) || len(s.store.Bootstrap().Documents) != before+1 {
				t.Fatal("expected the same receipt and a single committed document")
			}
			time.Sleep(31 * time.Second)
			if strings.Count(logs.String(), "tool=save_document") != 2 {
				t.Error("duplicate warning or fast replay logged")
			}
		}
		// A different submission with the same key ends during the receipt check.
		logs := captureServerLogs(t)
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "SELECT result,created_at FROM agent_run_keys") {
				time.Sleep(61 * time.Second)
			}
		})
		args := map[string]any{"title": "private_other", "idempotencyKey": "private_key"}
		mcpToolErrorText(t, callMCPReceipt(t, ctx, handler, key, "", "save_document", args))
		if got := logs.String(); strings.Count(got, "tool=save_document") != 2 || !strings.Contains(got, "stage=mcp.claim") ||
			!strings.Contains(got, "cause=tool") || strings.Contains(got, "private_") {
			t.Error("expected one warning for the slow receipt check and one for its result")
		}

		// The slot waiter and the caller observer both see the cancellation.
		logs = captureServerLogs(t)
		s.toolCallLimiter = newToolCallLimiter(1)
		s.toolCalls().slots <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		defer time.AfterFunc(31*time.Second, cancel).Stop()
		mcpToolErrorText(t, callMCPReceipt(t, ctx, s.mcpHTTP(false), key, "", "get_workspace", nil))
		if got := logs.String(); strings.Count(got, "tool=get_workspace") != 2 || !strings.Contains(got, "stage=mcp.slot_wait") ||
			strings.Count(got, "cause=canceled") != 1 {
			t.Error("expected a single cancellation report for the slot wait")
		}
	})
}

func TestMCPLongBatchAfterItemFailure(t *testing.T) {
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	withSessionServer(t, config, func(t *testing.T, s *server, handler http.Handler) {
		f := mcpContractFixture{repository: s.store, data: s.store.Bootstrap()}
		key := f.addMCPKey(t, "long-batch", f.data.Viewer.ID, []string{"read", "write"}, nil)
		for _, outcome := range []string{"mcp tool finished", "mcp caller gone"} {
			doc := mcpSuccessfulReceipt(t, callMCPReceipt(t, t.Context(), handler, key, "", "save_document", map[string]any{"title": outcome}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			logs := captureServerLogs(t)
			s.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				if event.Type == "document.deleted" {
					if !strings.Contains(logs.String(), "tool=delete_document") {
						t.Error("expected the first item failure before the second delete")
					}
					time.Sleep(31 * time.Second)
					if outcome == "mcp caller gone" {
						cancel()
						synctest.Wait()
					}
				}
			})
			callMCPReceipt(t, ctx, handler, key, "", "delete_document", map[string]any{"ids": []string{"missing-document", doc["id"].(string)}})
			got := logs.String()
			if strings.Count(got, "mcp tool still running") != 1 || strings.Count(got, outcome) != 1 {
				t.Errorf("expected one long batch warning and one %q", outcome)
			}
		}
	})
}
