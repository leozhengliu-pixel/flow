package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A coding session that reuses a delegation task its agent already ended:
// the approval request reaches the thread, approving through the API answers
// with the approved session (also when its notice cannot be posted), and
// retried or concurrent approvals record one decision.
func TestCodingApprovalOnEndedDelegationAnchor(t *testing.T) {
	s, handler := codingTestServer(t, "")
	requestJSON[codingSettingsView](t, handler, http.MethodPatch, "/api/coding/settings", map[string]any{"enabled": true}, http.StatusOK)
	ctx := t.Context()
	metadata, _ := s.store.WorkspaceSettingsMetadata("")
	workspace := metadata.Workspace.URLKey
	data, _ := s.store.WorkspaceMetadata(workspace)
	viewer := data.Viewer.ID
	agent := s.builtinAgentUserID(ctx, workspace)
	if viewer == "" || agent == "" {
		t.Fatalf("fixture: viewer=%q agent=%q", viewer, agent)
	}
	notifier := &codingTriggerNotifier{s: s}
	activities := func(t *testing.T, anchorID, key string) int {
		t.Helper()
		items, err := s.store.AgentActivities(ctx, workspace, anchorID, "")
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, item := range items {
			if item.Metadata["codingKey"] == key {
				count++
			}
		}
		return count
	}
	// endedDelegation creates a delegation task and ends it the way its agent would.
	endedDelegation := func(t *testing.T, id string, ending domain.AgentActivity) {
		t.Helper()
		task, err := s.store.CreateAgentInitiatedTask(ctx, domain.AgentTask{ID: id, WorkspaceKey: workspace, IssueID: "issue_" + id, AppUserID: agent, CreatorID: viewer})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.AppendAgentActivity(ctx, workspace, id, task.Version, ending); err != nil {
			t.Fatal(err)
		}
	}
	start := func(t *testing.T, anchorID string) domain.CodingSession {
		t.Helper()
		session, created, err := s.coding.service.Start(ctx, coding.StartInput{
			WorkspaceKey: workspace, Source: domain.CodingSourceAgentChat, AnchorID: anchorID, Prompt: "Fix the export",
			CreatorID: viewer, RequireApproval: true, IdempotencyKey: "delegation:" + anchorID,
		})
		if err != nil || !created || session.Phase != domain.CodingPhaseAwaitingApproval || session.AgentSessionID != anchorID {
			t.Fatalf("start: %+v created=%v err=%v", session, created, err)
		}
		request := coding.TriggerStartRequest{Title: "Export", Prompt: "Fix the export", ExternalSource: "integration:email"}
		if err := notifier.ApprovalRequested(ctx, session, request); err != nil {
			t.Fatalf("approval request on the reused anchor: %v", err)
		}
		// Notifications are keyed: repeating one posts nothing new.
		if err := notifier.ApprovalRequested(ctx, session, request); err != nil || activities(t, anchorID, "approval") != 1 {
			t.Fatalf("repeated approval request: %v (%d)", err, activities(t, anchorID, "approval"))
		}
		if task, _ := s.store.AgentTask(ctx, workspace, anchorID); task.Status != "awaitingInput" {
			t.Fatalf("anchor waiting for the approval: %+v", task)
		}
		return session
	}
	// approve answers POST /approve; it is safe to call from goroutines.
	approve := func(id string) (int, domain.CodingSession, string) {
		request := httptest.NewRequest(http.MethodPost, "/api/coding/sessions/"+id+"/approve", strings.NewReader(`{}`))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		var session domain.CodingSession
		_ = json.Unmarshal(recorder.Body.Bytes(), &session)
		return recorder.Code, session, recorder.Body.String()
	}

	t.Run("completed delegation, concurrent and retried approvals", func(t *testing.T) {
		endedDelegation(t, "task_complete", domain.AgentActivity{ActorID: agent, Type: "response", Body: "I started a coding session."})
		session := start(t, "task_complete")
		var wg sync.WaitGroup
		codes, results, bodies := make([]int, 4), make([]domain.CodingSession, 4), make([]string, 4)
		for i := range codes {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				codes[i], results[i], bodies[i] = approve(session.ID)
			}(i)
		}
		wg.Wait()
		for i := range codes {
			if codes[i] != http.StatusOK || results[i].ApprovalState != coding.ApprovalApproved || results[i].Phase == domain.CodingPhaseAwaitingApproval {
				t.Fatalf("approval %d answered %d: %s", i, codes[i], bodies[i])
			}
		}
		if code, again, body := approve(session.ID); code != http.StatusOK || again.ApprovalState != coding.ApprovalApproved {
			t.Fatalf("retried approval answered %d: %s", code, body)
		}
		if got := activities(t, "task_complete", "approval:approved"); got != 1 {
			t.Fatalf("approval decisions on the anchor = %d", got)
		}
		if task, _ := s.store.AgentTask(ctx, workspace, "task_complete"); task.Status != "active" {
			t.Fatalf("anchor after the approval: %+v", task)
		}
	})

	t.Run("errored delegation, decision notice refused after a stop", func(t *testing.T) {
		endedDelegation(t, "task_error", domain.AgentActivity{ActorID: agent, Type: "error", Body: "Execution was interrupted."})
		session := start(t, "task_error")
		// Someone stops the thread outside the session (no session stop):
		// the decision notice cannot be posted, yet the approval committed.
		task, _ := s.store.AgentTask(ctx, workspace, "task_error")
		if _, err := s.store.AppendAgentActivity(ctx, workspace, "task_error", task.Version, domain.AgentActivity{ActorID: viewer, Type: "prompt", Signal: "stop"}); err != nil {
			t.Fatal(err)
		}
		before, _ := s.store.AgentTask(ctx, workspace, "task_error")
		if code, approved, body := approve(session.ID); code != http.StatusOK || approved.ApprovalState != coding.ApprovalApproved {
			t.Fatalf("approval answered %d: %s", code, body)
		}
		after, _ := s.store.AgentTask(ctx, workspace, "task_error")
		if after.Status != "canceled" || after.Version != before.Version {
			t.Fatalf("a stopped anchor was reopened: %+v", after)
		}
		if err := notifier.ApprovalResolved(ctx, session, coding.ApprovalApproved, viewer); !errors.Is(err, errCodingAnchorRefused) {
			t.Fatalf("decision on a stopped anchor: %v", err)
		}
	})

	t.Run("revoked delegation", func(t *testing.T) {
		endedDelegation(t, "task_revoked", domain.AgentActivity{Type: "canceled", Body: "Application access was revoked."})
		_, _, err := s.coding.service.Start(ctx, coding.StartInput{
			WorkspaceKey: workspace, Source: domain.CodingSourceAgentChat, AnchorID: "task_revoked", Prompt: "Fix the export",
			CreatorID: viewer, IdempotencyKey: "delegation:task_revoked",
		})
		if !errors.Is(err, domain.ErrCodingAnchorRevoked) {
			t.Fatalf("start on a revoked delegation: %v", err)
		}
		if status, code := codingErrorStatus(err); status != http.StatusForbidden || code != string(domain.CodingErrPermissionDenied) {
			t.Fatalf("revoked delegation answers %d %s", status, code)
		}
		if _, err := s.coding.service.GetByAnchor(ctx, workspace, "task_revoked"); err == nil {
			t.Fatal("a session was created on a revoked delegation")
		}
	})
}

func TestCodingCleanupReadRetry(t *testing.T) {
	repo := selectedFixtureStore(t)
	ctx := workspaceFixtureContext(t.Context())
	key := repo.DefaultWorkspaceKey()
	if _, err := repo.EnsureBuiltinApplication(ctx, key, true); err != nil {
		t.Fatal(err)
	}
	agent, err := repo.BuiltinAgentUserID(ctx, key)
	if err != nil || agent == "" {
		t.Fatalf("built-in application: %q %v", agent, err)
	}
	data := repo.Bootstrap()
	session := domain.CodingSession{ID: "coding_cleanup", WorkspaceKey: key, IssueID: data.Issues[0].ID, AgentSessionID: "task_cleanup"}
	n := &codingTriggerNotifier{s: &server{store: repo}}
	if _, err := repo.CreateAgentInitiatedTask(ctx, domain.AgentTask{ID: session.AgentSessionID, WorkspaceKey: key, IssueID: session.IssueID, AppUserID: agent, CreatorID: data.Viewer.ID}); err != nil {
		t.Fatal(err)
	}
	t.Run("anchor", func(t *testing.T) {
		activity := domain.AgentActivity{Type: "action", Body: "Checks finished"}
		if err := n.appendAnchorActivity(refusedHookRead(t, "AgentTask"), session, "checks", activity); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("task refusal: %v", err)
		}
		for range 2 {
			if err := n.appendAnchorActivity(ctx, session, "checks", activity); err != nil {
				t.Fatal(err)
			}
		}
		entries, err := repo.AgentActivities(ctx, key, session.AgentSessionID, "")
		if err != nil || len(entries) != 1 || entries[0].Metadata["codingKey"] != "checks" {
			t.Fatalf("activities=%d err=%v", len(entries), err)
		}
	})
	t.Run("delegate", func(t *testing.T) {
		if err := repo.MutateWorkspace(ctx, key, "test.delegate", session.IssueID, nil, func(data *domain.Bootstrap) error {
			issue, err := issueByID(data, session.IssueID)
			if err != nil {
				return err
			}
			issue.Delegate = userByID(data, agent)
			if issue.Delegate == nil {
				return errNotFound
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		refusal := &webhookInsertRefusal{Context: refusedHookRead(t, "ListApplications"), read: ".BuiltinAgentUserID", done: make(chan struct{}), err: context.DeadlineExceeded}
		close(refusal.done)
		refusal.active.Store(true)
		observed := workspaceFixtureContext(refusal)
		for i, attempt := range []context.Context{observed, ctx, ctx} {
			err := n.SessionArchived(attempt, session, domain.CodeHostGitHub)
			if i == 0 && !errors.Is(err, context.DeadlineExceeded) || i > 0 && err != nil {
				t.Fatalf("attempt %d: %v", i, err)
			}
			got := repo.Bootstrap()
			issue, err := issueByID(&got, session.IssueID)
			count := 0
			for _, entry := range got.Activities[session.IssueID] {
				if entry.Type == activityCodingSessionArchived && entry.Metadata["sessionId"] == session.ID {
					count++
				}
			}
			if err != nil || (issue.Delegate != nil) != (i == 0) || count != min(i, 1) {
				t.Fatalf("attempt %d: markers=%d err=%v", i, count, err)
			}
		}
	})
}

func TestCodingDecisionFindsKeyAcrossActivityPages(t *testing.T) {
	config := selectedFixtureConfig(t)
	writer := openScaleServerTestStore(t, config)
	peer := openScaleServerTestStore(t, config)
	ctx := t.Context()
	for _, size := range []int{0, 101} {
		task, err := writer.CreateAgentInitiatedTask(ctx, domain.AgentTask{
			ID: fmt.Sprintf("decision-%d", size), WorkspaceKey: "test-workspace", IssueID: "issue", AppUserID: "agent", CreatorID: "viewer",
		})
		if err != nil {
			t.Fatal(err)
		}
		for range size {
			task, err = writer.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, task.Version, domain.AgentActivity{Type: "thought", ActorID: task.AppUserID, Body: "Working"})
			if err != nil {
				t.Fatal(err)
			}
		}
		session := domain.CodingSession{ID: "session-" + task.ID, WorkspaceKey: task.WorkspaceKey, AgentSessionID: task.ID}
		for i, repo := range []*store.SQLiteStore{writer, peer} {
			statements, pages := 0, 0
			read := store.WithSQLStatementObserver(ctx, func(q string) {
				statements++
				if strings.Contains(q, "FROM application_agent_activities") {
					pages++
				}
			})
			notifier := codingTriggerNotifier{s: &server{store: repo}}
			if err := notifier.ApprovalResolved(read, session, coding.ApprovalApproved, ""); err != nil {
				t.Fatal(err)
			}
			// Both attempts read the task twice and one page. Only the first
			// also reads the stored task, updates it and inserts the activity.
			if size == 0 && (pages != 1 || statements != [2]int{6, 3}[i]) {
				t.Fatalf("short thread attempt %d: statements=%d pages=%d", i+1, statements, pages)
			}
			got, err := peer.AgentTask(ctx, task.WorkspaceKey, task.ID)
			if err != nil || got.Version != task.Version+1 {
				t.Fatalf("after %d activities and %d decisions: version=%d want=%d err=%v", size, i+1, got.Version, task.Version+1, err)
			}
		}
		tail, err := peer.AgentActivities(ctx, task.WorkspaceKey, task.ID, fmt.Sprintf("%020d", task.Version))
		if err != nil || len(tail) != 1 || tail[0].Metadata["codingKey"] != "approval:approved" {
			t.Fatalf("after %d activities: decisions=%d err=%v", size, len(tail), err)
		}
	}
}
