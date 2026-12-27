package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

func toolWaitDatabase(t *testing.T) (*store.SQLiteStore, scalePlatformFixture) {
	t.Helper()
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo, resourceAccessScaleFixture(t, repo)
}

func toolWaitFixture(t *testing.T) (*server, mcpActor) {
	t.Helper()
	repo, f := toolWaitDatabase(t)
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
			args := map[string]any{}
			if tc.tool == "list_issues" {
				// Exercise the catalog lane with a filter that needs it.
				args["assignee"] = "Alex"
			}
			go func() { _, err := s.callFlowTool(ctx, actor, tc.tool, args); done <- err }()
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

func TestToolRequestSlotAfterArrival(t *testing.T) {
	ctx, _ := store.WithInteractiveWrite(t.Context(), time.Now().Add(-time.Minute))
	l := newToolCallLimiter(1)
	_, release, err := l.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(30*time.Millisecond, release)
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, drop, err := l.acquire(wait)
	if err != nil {
		t.Fatalf("slot freed during this call: %v", err)
	}
	drop()
}

func TestToolRequestSlotWait(t *testing.T) {
	defer store.SetInteractiveWriteAdmissionBudgetForTesting(30 * time.Millisecond)()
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
	grant := &agentRunGrant{run: store.AgentRun{WorkspaceKey: actor.WorkspaceKey}, principal: agentRunPrincipal{Mode: agentRunModeUser, UserID: actor.User.ID}}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
	_, _, err := s.callAgentRunToolOnce(r, grant, "list_issues", nil)
	if err = publicToolError(ctx, "list_issues", err); err == nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("run credential read: %v", err)
	}
	grant.principal.UserID = "missing"
	_, _, err = s.callAgentRunToolOnce(r.WithContext(t.Context()), grant, "list_issues", nil)
	if err == nil || err.Error() != "the run's user or application no longer has access" {
		t.Fatalf("missing run user: %v", err)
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
	return toolDocumentCallIn(t, t.Context(), s, actor, key)
}

func toolDocumentCallIn(t *testing.T, parent context.Context, s *server, actor mcpActor, key string) map[string]any {
	t.Helper()
	ctx := mcpRouteContext(parent, actor)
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

func TestToolRequestDatabaseUnavailable(t *testing.T) {
	logs := captureServerLogs(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		respondMutation(w, store.ErrDatabaseUnavailable, http.StatusCreated, nil)
	})
	w := httptest.NewRecorder()
	capture := &createResponseWriter{ResponseWriter: w}
	apiErrorEnvelope(handler).ServeHTTP(capture, httptest.NewRequest(http.MethodPost, "/api/documents", nil))
	if w.Code != 503 || w.Header().Get("Retry-After") != "2" || !strings.Contains(w.Body.String(), databaseUnavailableMessage) ||
		!strings.Contains(logs.String(), "database unavailable") || !capture.refused {
		t.Errorf("database refusal: %d %s, release=%t", w.Code, w.Body.String(), capture.refused)
	}
	_, err := invokeJSONHandler(t.Context(), http.MethodPost, nil, nil, handler)
	for _, cause := range []error{err, store.ErrDatabaseUnavailable} {
		got := publicToolError(t.Context(), "save_document", cause)
		if !errors.Is(got, store.ErrDatabaseUnavailable) || got.Error() != databaseUnavailableMessage {
			t.Errorf("tool outage: %v", got)
		}
	}
}

func TestToolRequestWriteLog(t *testing.T) {
	t.Run("database unavailable", func(t *testing.T) {
		s, actor := toolWaitFixture(t)
		s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(context.Context, string, func() error) error {
			return store.ErrDatabaseUnavailable
		}))
		defer s.store.SetWorkspaceCoordinator(nil)
		logs := captureServerLogs(t)
		message := mcpToolErrorText(t, toolDocumentCall(t, s, actor, "outage"))
		if message != databaseUnavailableMessage || !strings.Contains(logs.String(), "database unavailable") ||
			!strings.Contains(logs.String(), "cause=database_unavailable") || !strings.Contains(logs.String(), "tool=save_document") {
			t.Errorf("tool database refusal: %s", message)
		}
		s.store.SetWorkspaceCoordinator(nil)
		mcpSuccessfulReceipt(t, toolDocumentCall(t, s, actor, "outage"))

		// A lost connection by itself cannot confirm a refusal.
		s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(context.Context, string, func() error) error {
			return driver.ErrBadConn
		}))
		if message := mcpToolErrorText(t, toolDocumentCall(t, s, actor, "unknown")); message != databaseUnavailableMessage {
			t.Fatal(message)
		}
		s.store.SetWorkspaceCoordinator(nil)
		if message := mcpToolErrorText(t, toolDocumentCall(t, s, actor, "unknown")); message != createPendingMessage {
			t.Fatal(message)
		}
	})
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
	ctx, _ := store.WithInteractiveWrite(t.Context(), time.Time{})
	mcpSuccessfulReceipt(t, toolDocumentCallIn(t, ctx, s, actor, "first"))
	refuseToolWrite(s)
	defer s.store.SetWorkspaceCoordinator(nil)
	first := toolDocumentCallIn(t, ctx, s, actor, "retry")
	if message := mcpToolErrorText(t, first); !strings.Contains(message, "busy") || !strings.Contains(message, "not saved") {
		t.Errorf("expected a busy refusal: %s", message)
	}
	s.store.SetWorkspaceCoordinator(nil)
	second := toolDocumentCallIn(t, ctx, s, actor, "retry")
	if result := mcpSuccessfulReceipt(t, second); result["id"] == nil {
		t.Fatal("retry did not create a document")
	}
}

func TestToolRequestCreateAfterCommit(t *testing.T) {
	t.Run("concurrent calls", func(t *testing.T) {
		s, actor := toolWaitFixture(t)
		s.toolCallLimiter = newToolCallLimiter(1)
		ctx, _ := store.WithInteractiveWrite(mcpRouteContext(t.Context(), actor), time.Time{})
		committed, finish := make(chan struct{}), make(chan struct{})
		s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
			if err := apply(); err != nil {
				return err
			}
			close(committed)
			<-finish
			return nil
		}))
		defer s.store.SetWorkspaceCoordinator(nil)
		done := make(chan error, 1)
		go func() {
			_, err := s.callFlowTool(ctx, actor, "save_document", map[string]any{"title": "first"})
			done <- err
		}()
		select {
		case <-committed:
		case err := <-done:
			t.Fatalf("first call returned before commit: %v", err)
		}
		defer store.SetInteractiveWriteAdmissionBudgetForTesting(30 * time.Millisecond)()
		_, err := s.callFlowTool(ctx, actor, "save_document", map[string]any{"title": "second"})
		close(finish)
		if first := <-done; first != nil {
			t.Fatal(first)
		}
		if !errors.Is(err, errToolSlotBusy) || !strings.Contains(err.Error(), "not saved") {
			t.Fatalf("concurrent refusal: %v", err)
		}
	})
	t.Run("nested read", func(t *testing.T) {
		s, actor := toolWaitFixture(t)
		ctx, _, end := store.WithLegacyViewBusyRecorder(t.Context())
		defer end()
		s.store.SetLegacyViewQueueForTesting(0, time.Minute)
		s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, _ string, apply func() error) error {
			if err := apply(); err != nil {
				return err
			}
			release := sync.OnceFunc(s.store.HoldLegacyViewLaneForTesting())
			defer release()
			defer time.AfterFunc(2*time.Second, release).Stop()
			_, err := s.callFlowTool(ctx, actor, "list_issues", map[string]any{"assignee": "Alex"})
			if !errors.Is(err, store.ErrColdMetadataBusy) {
				t.Fatalf("nested read: %v", err)
			}
			return err
		}))
		defer s.store.SetWorkspaceCoordinator(nil)
		if message := mcpToolErrorText(t, toolDocumentCallIn(t, ctx, s, actor, "nested")); strings.Contains(message, "not saved") {
			t.Fatal(message)
		}
		s.store.SetWorkspaceCoordinator(nil)
		if message := mcpToolErrorText(t, toolDocumentCallIn(t, ctx, s, actor, "nested")); message != createPendingMessage {
			t.Fatal(message)
		}
	})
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

func TestToolRequestSecondaryViews(t *testing.T) {
	s, actor := toolWaitFixture(t)
	s.store.SetLegacyViewQueueForTesting(0, time.Minute)
	data := domain.Bootstrap{Workspace: domain.Workspace{URLKey: actor.WorkspaceKey}}
	for name, call := range map[string]func(context.Context) error{
		"customers": func(ctx context.Context) error {
			_, _, err := s.visibleMCPCustomerRequests(ctx, actor, data)
			return err
		},
		"coding": func(ctx context.Context) error {
			_, err := s.startCodingSessionFromTool(ctx, actor, nil)
			return err
		},
		"handler": func(ctx context.Context) error {
			_, err := invokeJSONHandler(ctx, http.MethodGet, nil, nil, func(w http.ResponseWriter, r *http.Request) {
				if _, found := s.store.WorkspaceMetadataForRead(r.Context(), actor.WorkspaceKey); !found {
					writeError(w, http.StatusNotFound, "workspace not found")
				}
			})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, _, end := store.WithLegacyViewBusyRecorder(t.Context())
			defer end()
			release := s.store.HoldLegacyViewLaneForTesting()
			done := make(chan error, 1)
			go func() { done <- call(ctx) }()
			select {
			case err := <-done:
				release()
				if !errors.Is(err, store.ErrColdMetadataBusy) {
					t.Fatalf("view refusal: %v", err)
				}
			case <-time.After(time.Second):
				release()
				<-done
				t.Fatal("secondary view still waiting")
			}
		})
	}
}

func TestToolRequestHTTP(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	token := scaleKey(t, f, []string{"read"}, nil)
	view, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view, uploadPath: t.TempDir(), toolCallLimiter: newToolCallLimiter(1)}
	handler := newTestHandler(t, s)
	call := func(t *testing.T, ran bool) string {
		t.Helper()
		output := captureServerLogs(t)
		log := newSlowRequestLog(t, time.Nanosecond, "/mcp")
		var message string
		log.request(t.Context(), "/mcp", http.MethodPost, func(ctx context.Context) {
			message = mcpToolErrorText(t, callMCPReceipt(t, ctx, handler, token, "", "list_issues", map[string]any{"assignee": "Alex"}))
		})
		values := mcpSlowValues(t, log)
		if !strings.Contains(output.String(), "flow tool failed") || strings.Contains(output.String(), "mcp request failed") {
			t.Error("the tool refusal must be reported without a second request warning")
		}
		if values["flow.kind"].GetStringValue() != "list_issues" || values["flow.mcp.error"].GetStringValue() != "busy" {
			t.Error("missing busy tool attribution")
		}
		if values["flow.stage.mcp.slot_wait_us"] == nil || (values["flow.stage.mcp.run_us"] != nil) != ran ||
			(values["flow.stage.cold.view_wait_us"] != nil) != ran {
			t.Error("slot wait, workspace view wait and execution must be distinct")
		}
		return message
	}
	t.Run("view", func(t *testing.T) {
		view.SetLegacyViewQueueForTesting(0, time.Minute)
		release := sync.OnceFunc(view.HoldLegacyViewLaneForTesting())
		defer release()
		defer time.AfterFunc(2*time.Second, release).Stop()
		if message := call(t, true); !strings.Contains(message, "busy") || !strings.Contains(message, "retry") {
			t.Fatal(message)
		}
	})
	t.Run("slot", func(t *testing.T) {
		defer store.SetInteractiveWriteAdmissionBudgetForTesting(30 * time.Millisecond)()
		_, release, err := s.toolCalls().acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		drop := sync.OnceFunc(release)
		defer drop()
		defer time.AfterFunc(2*time.Second, drop).Stop()
		if message := call(t, false); !strings.Contains(message, "busy") || !strings.Contains(message, "retry") {
			t.Fatal(message)
		}
	})
}

func TestToolRequestHandlerCause(t *testing.T) {
	logs := captureServerLogs(t)
	ctx := t.Context()
	_, err := invokeJSONHandler(ctx, http.MethodPost, nil, nil, func(w http.ResponseWriter, r *http.Request) {
		writeUnexpectedError(w, r, errors.Join(errors.New("private-document-title"), store.ErrBoundedMetadataCoverage))
	})
	got := publicToolError(ctx, "save_document", err)
	if got == nil || strings.Contains(got.Error(), "private-document-title") ||
		!strings.Contains(logs.String(), "tool=save_document") || !strings.Contains(logs.String(), "cause=metadata_coverage") ||
		strings.Contains(logs.String(), "private-document-title") {
		t.Fatal("internal handler failure must log the tool and a safe code only")
	}
}

func TestSQLiteToolSlotBudget(t *testing.T) {
	repo, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tools.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	synctest.Test(t, func(t *testing.T) {
		request, parent := store.WithInteractiveWrite(t.Context(), time.Time{}, repo)
		request, _, end := store.WithLegacyViewBusyRecorder(request)
		defer end()
		parent.NoteQueueWait(time.Now().Add(-time.Minute))
		call := store.WithToolWriteOutcome(request)
		l := newToolCallLimiter(1)
		l.slots <- struct{}{}
		time.AfterFunc(2*time.Second, func() { <-l.slots })
		held, release, err := l.acquire(call)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		time.Sleep(time.Minute)
		nested := store.WithColdTool(store.WithToolWriteOutcome(held))
		if got := time.Until(store.WriteAdmissionFrom(nested).Deadline()); got != store.InteractiveWriteAdmissionBudget()-2*time.Second {
			t.Fatalf("remaining inside tool: %v", got)
		}
		next := store.WithToolWriteOutcome(request)
		if got := time.Until(store.WriteAdmissionFrom(next).Deadline()); got != store.InteractiveWriteAdmissionBudget() {
			t.Fatalf("next tool: %v", got)
		}
		started := time.Now()
		if _, _, err := l.acquire(call); !errors.Is(err, errToolSlotBusy) || time.Since(started) != store.InteractiveWriteAdmissionBudget()-2*time.Second {
			t.Fatalf("second wait: %v, %v", time.Since(started), err)
		}
	})
}

func mcpSlowValues(t *testing.T, log *slowRequestLog) map[string]*common.AnyValue {
	t.Helper()
	log.export(t)
	var batch logs.ExportLogsServiceRequest
	if err := proto.Unmarshal(log.body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.ResourceLogs) != 1 || len(batch.ResourceLogs[0].ScopeLogs) != 1 {
		t.Fatalf("expected one batch of slow events, got %d resource logs in %d bytes", len(batch.ResourceLogs), log.body.Len())
	}
	records := batch.ResourceLogs[0].ScopeLogs[0].LogRecords
	if len(records) != 1 || records[0].EventName != "flow.request.slow" {
		t.Fatal("expected one slow event")
	}
	values := map[string]*common.AnyValue{}
	for _, attr := range records[0].Attributes {
		values[attr.Key] = attr.Value
	}
	return values
}

func TestToolRequestSlowEvent(t *testing.T) {
	f := admissionScaleFixture(t)
	handler := f.host.Config.Handler
	for _, tc := range []struct {
		name, kind, category string
		args                 map[string]any
	}{
		{"get_workspace", "get_workspace", "none", nil},
		{"get_issue", "get_issue", "tool", map[string]any{"id": "private_missing"}},
		{"save_document", "save_document", "tool", map[string]any{"content": "private_content", "idempotencyKey": "private_key"}},
		{"save_issue", "save_issue", "invalid", map[string]any{"title": "private_title", "priority": 1.5}},
		{"private_tool", "other", "invalid", map[string]any{"query": "private_query"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := newSlowRequestLog(t, time.Nanosecond, "/mcp")
			log.request(t.Context(), "/mcp", http.MethodPost, func(ctx context.Context) {
				response := callMCPReceipt(t, ctx, handler, f.secret, "", tc.name, tc.args)
				if tc.category == "none" {
					mcpSuccessfulReceipt(t, response)
				} else if tc.kind == "other" {
					if response["error"] == nil {
						t.Fatal("expected an unknown tool error")
					}
				} else {
					mcpToolErrorText(t, response)
				}
			})
			values := mcpSlowValues(t, log)
			if values["flow.kind"].GetStringValue() != tc.kind || values["flow.mcp.error"].GetStringValue() != tc.category ||
				values["flow.mcp.calls"].GetIntValue() != 1 {
				t.Error("incorrect tool name, error or call count")
			}
			if log.has(t, "private_") || log.has(t, f.data.Viewer.ID) || log.has(t, f.data.Workspace.URLKey) {
				t.Fatal("expected one slow event without request, person or workspace data")
			}
		})
	}
}

func TestToolRequestEarlyAttribution(t *testing.T) {
	f := admissionScaleFixture(t)
	const missingID = `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"list_issues","arguments":{"query":"private_query"}}}`
	for _, tc := range []struct {
		name, body, kind, category string
		status                     int
		calls                      int64
	}{
		{"unauthenticated", missingID, "other", "denied", 401, 0},
		{"parse", "{", "other", "invalid", 400, 0},
		{"missing ID", missingID, "list_issues", "invalid", 200, 1},
		{"unknown", `{"jsonrpc":"2.0","id":"private_id","method":"tools/call","params":{"name":"private_tool"}}`, "other", "invalid", 200, 1},
		{"ping", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "other", "none", 200, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureServerLogs(t)
			log := newSlowRequestLog(t, time.Nanosecond, "/mcp")
			ctx := log.rec.BeginRequest(t.Context(), "/mcp", http.MethodPost)
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			if tc.status != 401 {
				r.Header.Set("Authorization", "Bearer "+f.secret)
			}
			w := httptest.NewRecorder()
			f.service.mcpHTTP(false).ServeHTTP(w, r)
			log.rec.EndRequest(ctx, w.Code, false, 0)
			values := mcpSlowValues(t, log)
			if w.Code != tc.status || values["flow.kind"].GetStringValue() != tc.kind ||
				values["flow.mcp.error"].GetStringValue() != tc.category || values["flow.mcp.calls"] == nil ||
				values["flow.mcp.calls"].GetIntValue() != tc.calls {
				t.Errorf("incorrect attribution for status %d", w.Code)
			}
			if strings.Contains(output.String(), "mcp request failed") {
				t.Error("unexpected request warning for a protocol response")
			}
			if strings.Contains(output.String(), "private_") || log.has(t, "private_") {
				t.Error("request data in logs")
			}
		})
	}
}

func TestToolRequestLoopHandlerFailure(t *testing.T) {
	output := captureServerLogs(t)
	ctx := context.WithValue(t.Context(), loopRunRequestKey{}, true)
	_, err := invokeJSONHandler(ctx, http.MethodPost, nil, nil, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusInternalServerError, "private_detail")
	})
	if err == nil {
		t.Fatal("expected a handler failure")
	}
	logToolFailure(ctx, "list_issues", time.Now(), err)
	publicToolError(ctx, "list_issues", err)
	if strings.Count(output.String(), "tool=list_issues") != 2 || strings.Count(output.String(), "cause=internal_handler") != 2 || strings.Contains(output.String(), "private_detail") {
		t.Error("both loop failure logs must identify the tool and the handler category")
	}
}

func TestToolRequestUnauthorizedBurst(t *testing.T) {
	output := captureServerLogs(t)
	handler := (&server{}).mcpHTTP(false)
	for range 32 {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d", w.Code)
		}
	}
	if strings.Contains(output.String(), "level=WARN") {
		t.Fatal("unexpected warning for unauthenticated requests")
	}
}

func TestToolRequestStatusFallback(t *testing.T) {
	for _, tc := range []struct {
		status int
		err    error
		want   string
	}{
		{503, context.DeadlineExceeded, "deadline"},
		{503, context.Canceled, "canceled"},
		{503, nil, "busy"},
		{504, nil, "deadline"},
		{502, nil, "internal"},
		{599, nil, "internal"},
		{403, nil, "denied"},
		{429, nil, "busy"},
	} {
		call := &mcpCallWriter{category: "none"}
		noteMCPResult(call, nil, tc.err)
		if got := telemetry.MCPError(tc.status, call.category); got != tc.want {
			t.Errorf("HTTP %d with %v: got %s, want %s", tc.status, tc.err, got, tc.want)
		}
	}
}
