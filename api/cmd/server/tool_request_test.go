package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func toolWaitFixture(t *testing.T) (*server, mcpActor) {
	t.Helper()
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	view, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	actor := mcpActor{WorkspaceKey: f.data.Workspace.URLKey, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	return &server{store: view, uploadPath: t.TempDir()}, actor
}

func TestToolRequestViewWait(t *testing.T) {
	s, actor := toolWaitFixture(t)
	view := s.store
	for _, tc := range []struct {
		name, tool string
		limit      int
		wait       time.Duration
	}{
		{"cancel", "list_issues", 1, time.Minute},
		{"timeout", "list_issues", 1, 30 * time.Millisecond},
		{"full", "list_issues", 0, time.Minute},
		{"compatibility", "list_views", 0, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view.SetLegacyViewQueueForTesting(tc.limit, tc.wait)
			ctx, refused, end := store.WithLegacyViewBusyRecorder(t.Context())
			defer end()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			release := sync.OnceFunc(view.HoldLegacyViewLaneForTesting())
			defer release()
			done := make(chan error, 1)
			go func() { _, err := s.callFlowTool(ctx, actor, tc.tool, map[string]any{}); done <- err }()
			if tc.name == "cancel" {
				scaleWait(t, func() bool { return view.LegacyViewWaitingForTesting() == 1 })
				cancel()
			}
			select {
			case err := <-done:
				release()
				if tc.name == "cancel" {
					if !errors.Is(err, context.Canceled) || refused() {
						t.Fatalf("cancel: %v, refused=%v", err, refused())
					}
				} else if !errors.Is(err, store.ErrColdMetadataBusy) || !refused() || !strings.Contains(err.Error(), "retry") {
					t.Fatalf("wait: %v, refused=%v", err, refused())
				}
			case <-time.After(time.Second):
				release()
				<-done
				t.Fatal("tool still waiting for a held view lane")
			}
		})
	}
	if _, err := s.callFlowTool(t.Context(), actor, "list_views", map[string]any{}); err != nil {
		t.Fatal(err)
	}
}

func TestToolRequestSlotWait(t *testing.T) {
	l := newToolCallLimiter(1)
	ctx, _ := store.WithInteractiveWrite(t.Context(), time.Now().Add(30*time.Millisecond))
	held, release, err := l.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	guard, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	nested, stop := context.WithTimeout(held, time.Second)
	defer stop()
	_, drop, err := l.acquire(nested)
	if err != nil {
		t.Fatal(err)
	}
	drop()
	left, leave := context.WithCancel(ctx)
	leave()
	if _, _, err := l.acquire(left); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller left: %v", err)
	}
	if _, _, err := l.acquire(guard); err == nil || guard.Err() != nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("slot wait did not refuse before caller deadline: %v", err)
	}
	if held.Err() != nil || len(l.slots) != 1 {
		t.Fatal("slot wait affected the running call")
	}
}

func TestToolRequestBusyOrDenied(t *testing.T) {
	ctx, _ := store.WithInteractiveWrite(t.Context(), time.Time{})
	for _, err := range []error{store.ErrColdMetadataBusy, store.ErrMetadataWorkBudget, store.ErrDatabaseUnavailable} {
		got := publicToolError(ctx, "list_views", workspaceProjectionError{cause: err})
		if !errors.Is(got, err) || !strings.Contains(got.Error(), "busy") || !strings.Contains(got.Error(), "retry") {
			t.Errorf("read refusal: %v", got)
		}
	}
	if got := publicToolError(ctx, "list_views", workspaceProjectionError{cause: store.ErrAuthForbidden}); got.Error() != "workspace access denied" {
		t.Fatal(got)
	}
}

func TestToolRequestCredentialCheck(t *testing.T) {
	s, actor := toolWaitFixture(t)
	actor.APIKey.ID = "missing"
	actor.APIKey.SecretHash = "missing"
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, readErr := s.runFlowTool(ctx, actor, "list_issues", map[string]any{})
	if err := publicToolError(ctx, "list_issues", readErr); err == nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("credential read: %v", err)
	}
	if _, err := s.callFlowTool(t.Context(), actor, "list_issues", map[string]any{}); err == nil || err.Error() != "credential access was revoked" {
		t.Fatalf("missing credential: %v", err)
	}
}

func TestToolRequestWriteRefusal(t *testing.T) {
	for _, tc := range []struct {
		err          error
		delay, cause string
	}{
		{coordination.ErrWorkspaceLockBusy, "1", "workspace_lock_busy"},
		{store.ErrRecordSpoolContended, "2", "scratch_busy"},
		{store.ErrDatabaseWriteBusy, "2", "database_busy"},
		{store.ErrColdMetadataBusy, "5", "cold_slot_busy"},
		{store.ErrWriteLockBusy, "2", "write_lock_busy"},
		{store.ErrMetadataWorkBudget, "2", "work_budget"},
	} {
		handler := func(w http.ResponseWriter, _ *http.Request) { respondMutation(w, tc.err, http.StatusCreated, nil) }
		w := httptest.NewRecorder()
		handler(w, nil)
		if w.Code != 503 || w.Header().Get("Retry-After") != tc.delay || !strings.Contains(w.Body.String(), "not saved") {
			t.Errorf("REST %s: %d %s", tc.cause, w.Code, w.Body.String())
		}
		_, err := invokeJSONHandler(t.Context(), http.MethodPost, nil, nil, handler)
		if err == nil || !strings.Contains(err.Error(), "not saved") || requestErrorCode(err) != tc.cause {
			t.Errorf("tool %s: %v (%s)", tc.cause, err, requestErrorCode(err))
		}
	}
}

func toolDocumentCall(t *testing.T, s *server, actor mcpActor, key string) map[string]any {
	t.Helper()
	ctx := mcpRouteContext(t.Context(), actor)
	ctx, _ = store.WithInteractiveWrite(ctx, time.Time{})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
	w := httptest.NewRecorder()
	tool, _ := flowToolByName("save_document")
	s.callMCPPublicTool(w, r, 1, ctx, actor, tool, map[string]any{"title": "private-document-title", "idempotencyKey": key})
	var response map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil {
		t.Fatalf("tool response status %d", w.Code)
	}
	return response
}

func refuseToolWrite(s *server) {
	s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(context.Context, string, func() error) error { return coordination.ErrWorkspaceLockBusy }))
}

func TestToolRequestWriteLog(t *testing.T) {
	s, actor := toolWaitFixture(t)
	refuseToolWrite(s)
	defer s.store.SetWorkspaceCoordinator(nil)
	logs := captureServerLogs(t)
	message := mcpToolErrorText(t, toolDocumentCall(t, s, actor, ""))
	if !strings.Contains(message, "not saved") {
		t.Errorf("write refusal: %s", message)
	}
	if !strings.Contains(logs.String(), "write refused") || !strings.Contains(logs.String(), "tool=save_document") || !strings.Contains(logs.String(), "cause=workspace_lock_busy") || strings.Contains(logs.String(), "private-document-title") {
		t.Error("tool log must contain only the tool and safe refusal cause")
	}
}

func TestToolRequestSlowLog(t *testing.T) {
	log := newSlowRequestLog(t, time.Nanosecond, "/mcp")
	log.request(t.Context(), "/mcp", http.MethodPost, func(ctx context.Context) {
		defer telemetry.BeginOperation(ctx, telemetry.MCP, "list_issues").End()
		time.Sleep(time.Millisecond)
	})
	if !log.has(t, "flow.request.slow") || !log.has(t, "flow.kind") || !log.has(t, "list_issues") {
		t.Fatal("slow request did not name the tool")
	}
}

func TestToolRequestCreateRetry(t *testing.T) {
	s, actor := toolWaitFixture(t)
	refuseToolWrite(s)
	defer s.store.SetWorkspaceCoordinator(nil)
	first := toolDocumentCall(t, s, actor, "retry")
	if message := mcpToolErrorText(t, first); !strings.Contains(message, "busy") {
		t.Fatalf("expected a busy refusal: %s", message)
	}
	s.store.SetWorkspaceCoordinator(nil)
	second := toolDocumentCall(t, s, actor, "retry")
	if result := mcpSuccessfulReceipt(t, second); result["id"] == nil {
		t.Fatal("retry did not create a document")
	}
}

func TestToolRequestCreateAfterCommit(t *testing.T) {
	s, actor := toolWaitFixture(t)
	// A second step can be refused after the create has already committed.
	committed := false
	s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		if err := apply(); err != nil {
			return err
		}
		committed = true
		return coordination.ErrWorkspaceLockBusy
	}))
	defer s.store.SetWorkspaceCoordinator(nil)
	first := toolDocumentCall(t, s, actor, "partial")
	if message := mcpToolErrorText(t, first); !committed || strings.Contains(message, "not saved") {
		t.Fatalf("committed=%t, response %s", committed, message)
	}
	s.store.SetWorkspaceCoordinator(nil)
	if message := mcpToolErrorText(t, toolDocumentCall(t, s, actor, "partial")); message != createPendingMessage {
		t.Fatal(message)
	}
}
