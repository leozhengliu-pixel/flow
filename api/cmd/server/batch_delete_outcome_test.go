package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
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
		grant := batchDeleteGrant(t, s, actor)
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

// A request keeps its reads until it has answered. Each item of a batch must
// give its own back earlier, or fifty deletes hold fifty shares at once.
func TestMCPBatchDeleteReleasesEachItem(t *testing.T) {
	for _, test := range []struct {
		name, tool string
		agent      bool
	}{{"issues", "delete_issue", false}, {"documents", "delete_document", false}, {"agent run", "delete_issue", true}} {
		t.Run(test.name, func(t *testing.T) {
			s, actor, ids := batchDeleteFixture(t, test.tool, 3)
			if !s.store.BoundedMetadataEnabled() {
				t.Fatal("fixture has no work budget")
			}
			grant := &agentRunGrant{}
			if test.agent {
				grant = batchDeleteGrant(t, s, actor)
			}
			ctx, finish := beginMetadataOutputReads(mcpRouteContext(t.Context(), actor))
			defer finish()
			request := ctx.Value(requestResourceReadsKey{}).(*requestResourceReads)
			before := s.store.MetadataWorkUsedForTesting()
			var result any
			var refs []agentRunChangeRef
			var err error
			args := map[string]any{"ids": ids}
			if test.agent {
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
				result, refs, err = s.callAgentRunTool(r, grant, test.tool, args)
			} else {
				result, err = s.callFlowTool(ctx, actor, test.tool, args)
			}
			if err != nil {
				t.Fatal(err)
			}
			// Work that follows a commit may still be giving its share back.
			used := s.store.MetadataWorkUsedForTesting()
			for deadline := time.Now().Add(3 * time.Second); used > before && time.Now().Before(deadline); used = s.store.MetadataWorkUsedForTesting() {
				time.Sleep(10 * time.Millisecond)
			}
			request.mu.Lock()
			kept := len(request.reads) + len(request.closers)
			request.mu.Unlock()
			if kept != 0 || used > before {
				t.Errorf("finished deletes left %d reads and %d bytes of work with the request", kept, used-before)
			}
			// The receipt must not depend on what was given back.
			receipt := result.(map[string]any)
			items := receipt["items"].([]any)
			if receipt["deleted"] != len(ids) || receipt["errors"] != nil || len(items) != len(ids) || test.agent && len(refs) != len(ids) {
				t.Fatalf("changes=%d receipt=%v", len(refs), receipt)
			}
			for i, title := range []string{"First", "Second", "Third"} {
				if item := items[i].(map[string]any); item["id"] != ids[i] || item["title"] != title {
					t.Errorf("item %d: %v", i, item)
				}
				if test.agent && (refs[i].EntityID != ids[i] || !refs[i].Undoable) {
					t.Errorf("change %d: %+v", i, refs[i])
				}
			}
		})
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

func batchDeleteGrant(t *testing.T, s *server, actor mcpActor) *agentRunGrant {
	t.Helper()
	s.agent.ToolsEnabled, s.agent.WriteTools = true, true
	run, _, runErr := s.store.EnqueueAgentRun(t.Context(), store.AgentRunInput{WorkspaceKey: actor.WorkspaceKey, Kind: store.AgentRunKindChat, SessionID: "batch-delete"})
	if runErr != nil {
		t.Fatal(runErr)
	}
	claimed, err := s.store.ClaimAgentRuns(t.Context(), store.AgentRunClaim{Owner: "batch", Free: map[int]int{run.Priority: 1}})
	if err != nil || len(claimed) != 1 || claimed[0].ID != run.ID {
		t.Fatalf("claim batch run: %v", err)
	}
	return &agentRunGrant{run: claimed[0], principal: agentRunPrincipal{Mode: agentRunModeUser, UserID: actor.User.ID}}
}

func checkBatchRetry(t *testing.T, request, batch context.Context) {
	t.Helper()
	w := &writeAdmissionWriter{ResponseWriter: httptest.NewRecorder(), ctx: request, admission: store.WriteAdmissionFrom(request)}
	if !writeStoreBusy(w, store.ErrWriteLockBusy) || w.Header().Get("Retry-After") == "" || store.WriteMayHaveCommitted(batch) || store.WriteMayHaveCommitted(request) {
		t.Error("a refusal before the delete must keep Retry-After")
	}
}

// Each batch item marshals its arguments before starting its write.
type batchPanicAfter int

func (remaining *batchPanicAfter) MarshalJSON() ([]byte, error) {
	if *remaining == 0 {
		panic("batch interrupted")
	}
	*remaining--
	return []byte("null"), nil
}

func TestAgentRunBatchDeletePanic(t *testing.T) {
	checkAgentRunBatchDeletePanic(t, false)
}

func TestAgentRunBatchDeletePanicAfterParent(t *testing.T) {
	checkAgentRunBatchDeletePanic(t, true)
}

func checkAgentRunBatchDeletePanic(t *testing.T, parentFirst bool) {
	t.Helper()
	repo, f := toolWaitDatabase(t)
	ws := f.data.Workspace.URLKey
	create := func(title string, parent *string) domain.Issue {
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			domain.IssueCreateInput{Title: title, ParentID: parent, TeamID: f.data.Teams[0].ID}, ws, http.StatusCreated)
	}
	parent := create("Parent", nil)
	child := create("Child", &parent.ID)
	other := create("Other", nil)
	s := &server{store: repo, uploadPath: t.TempDir()}
	actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	grant := batchDeleteGrant(t, s, actor)
	ids := []any{child.Identifier, other.Identifier, parent.Identifier, "last"}
	refusals := 2
	want := map[string]string{child.Identifier: agentWriteSucceeded, other.Identifier: agentWriteFailed, parent.Identifier: agentWriteSucceeded}
	if parentFirst {
		ids = []any{parent.Identifier, other.Identifier, child.Identifier, child.ID}
		refusals = 0
		delete(want, other.Identifier)
	}
	attempts := 0
	repo.SetWriteCommitForTesting(t, true, func() error {
		attempts++
		if attempts <= refusals {
			return errors.New("refused before commit")
		}
		return nil
	}, nil, false)
	r := httptest.NewRequestWithContext(mcpRouteContext(t.Context(), actor), http.MethodPost, "/mcp", nil)
	remaining := batchPanicAfter(refusals + 1)
	func() {
		defer func() {
			if got := recover(); got != "batch interrupted" {
				t.Fatalf("expected batch interruption, got %v", got)
			}
		}()
		_, _, _ = s.callAgentRunTool(r, grant, "delete_issue", map[string]any{
			"ids": ids, "__interrupt": &remaining,
		})
	}()
	ledger, err := s.readAgentRunLedger(t.Context(), grant.run)
	if err != nil || attempts != refusals+1 || len(ledger.outcomes) != len(want) {
		t.Fatalf("attempts=%d ledger=%v err=%v", attempts, ledger, err)
	}
	entries, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{ResourceID: grant.run.ID})
	if err != nil || len(entries) != len(want) {
		t.Fatalf("audit count=%d err=%v", len(entries), err)
	}
	for _, outcome := range ledger.outcomes {
		if outcome.Status != want[outcome.Target] {
			t.Errorf("unexpected outcome: %+v", outcome)
		}
		if parentFirst && !slices.ContainsFunc(entries, func(entry domain.AuditLogEntry) bool {
			return entry.Metadata["target"] == outcome.Target && entry.Result == store.AuditResultSuccess
		}) {
			t.Errorf("missing successful audit for %s", outcome.Target)
		}
		delete(want, outcome.Target)
	}
}

func TestAgentRunBatchDeleteAudit(t *testing.T) {
	s, actor, ids := batchDeleteFixture(t, "delete_issue", 1)
	grant := batchDeleteGrant(t, s, actor)
	request, _ := store.WithInteractiveWrite(mcpRouteContext(t.Context(), actor), time.Time{})
	ctx := store.WithToolWriteOutcome(request)
	s.toolCallLimiter = newToolCallLimiter(1)
	s.toolCallLimiter.slots <- struct{}{}
	defer store.SetInteractiveWriteAdmissionBudgetForTesting(time.Millisecond)()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
	_, _, err := s.callAgentRunTool(r, grant, "delete_issue", map[string]any{"ids": ids})
	if err == nil || !strings.Contains(err.Error(), writeLockBusyMessage) {
		t.Fatalf("expected a tool slot refusal, got %v", err)
	}
	workspaceID, err := s.store.WorkspaceIDForKey(t.Context(), actor.WorkspaceKey)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := s.store.ListAuditEntries(t.Context(), workspaceID, store.AuditQuery{ResourceID: grant.run.ID})
	if err != nil || len(entries) != 1 || entries[0].Result != store.AuditResultFailure {
		t.Fatalf("failure audit count=%d err=%v", len(entries), err)
	}
	checkBatchRetry(t, request, ctx)
}

func TestBatchDeleteUsage(t *testing.T) {
	repo, f := toolWaitDatabase(t)
	request, _ := store.WithInteractiveWrite(t.Context(), time.Time{}, repo)
	ctx := store.WithToolWriteOutcome(request)
	item := store.WithBatchItemWriteOutcome(ctx)
	record := domain.CodingUsageRecord{ID: f.data.Workspace.ID, WorkspaceKey: f.data.Workspace.URLKey, Kind: "llm"}
	if err := repo.RecordCodingUsage(item, record); err != nil {
		t.Fatal(err)
	}
	if store.WriteMayHaveCommitted(item) {
		t.Error("usage marked the delete")
	}
	checkBatchRetry(t, request, ctx)
	user := f.data.Viewer
	entry := newAuditEntry(user, "sign_in", "account", user.ID, nil)
	if err := repo.RecordAccountAudit(request, user.ID, "", entry); err != nil {
		t.Fatal(err)
	}
	checkBatchRetry(t, request, ctx)
}

func TestMCPBatchDeleteCheckpoint(t *testing.T) {
	t.Run("refused refresh", func(t *testing.T) { checkBatchDeleteCheckpoint(t, false) })
	t.Run("unconfirmed fold", func(t *testing.T) { checkBatchDeleteCheckpoint(t, true) })
}

func checkBatchDeleteCheckpoint(t *testing.T, loseFoldReply bool) {
	t.Helper()
	f := newCheckpointHTTPFixture(t)
	doc, _ := f.seed(t, "Pending edit before delete")
	s := &server{store: f.db.repo}
	actor := mcpActor{WorkspaceKey: f.db.key, User: f.db.users[0], APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	request, _ := store.WithInteractiveWrite(mcpRouteContext(t.Context(), actor), time.Time{}, s.store)
	ctx, refused, end := store.WithLegacyViewBusyRecorder(store.WithToolWriteOutcome(request))
	defer end()
	args := map[string]any{"ids": []any{doc.ID}}
	if loseFoldReply {
		s.store.SetWriteCommitForTesting(t, true, nil, loseUploadReply, false)
		_, err := s.callFlowTool(ctx, actor, "delete_document", args)
		if err == nil || !strings.Contains(err.Error(), "delete did not run") || strings.Contains(err.Error(), writeUnconfirmedMessage) {
			t.Errorf("expected a checkpoint error before deletion, got %v", err)
		}
		checkBatchRetry(t, request, ctx)
		return
	}
	// Refuse the refreshed projection after the pending edit has been folded.
	s.store.SetLegacyViewQueueForTesting(0, time.Second)
	reads := 0
	s.store.SetSkeletalReadObserverForTesting(func(accessor string) {
		if accessor == "PagedWorkspaceMetadata" {
			reads++
			if reads == 2 {
				t.Cleanup(s.store.HoldLegacyViewLaneForTesting())
			}
		}
	})
	defer s.store.SetSkeletalReadObserverForTesting(nil)
	_, err := s.callFlowTool(ctx, actor, "delete_document", args)
	head, readErr := s.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
	if readErr != nil || head.Receipt != "" || !refused() || reads != 2 {
		t.Fatalf("checkpoint read=%v projections=%d refused=%t delete=%v", readErr, reads, refused(), err)
	}
	if err == nil || !strings.Contains(err.Error(), writeLockBusyMessage) || strings.Contains(err.Error(), writeUnconfirmedMessage) {
		t.Errorf("expected a definite refusal after the fold, got %v", err)
	}
	checkBatchRetry(t, request, ctx)
}

func TestAgentRunBatchDeleteUnconfirmed(t *testing.T) {
	s, actor, ids := batchDeleteFixture(t, "delete_issue", 1)
	grant := batchDeleteGrant(t, s, actor)
	request, _ := store.WithInteractiveWrite(mcpRouteContext(t.Context(), actor), time.Time{}, s.store)
	ctx := store.WithToolWriteOutcome(request)
	s.store.SetWriteCommitForTesting(t, true, nil, loseUploadReply, false)
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
	_, _, err := s.callAgentRunTool(r, grant, "delete_issue", map[string]any{"ids": ids})
	if err == nil || !strings.Contains(err.Error(), writeUnconfirmedMessage) || !store.WriteMayHaveCommitted(request) {
		t.Fatalf("expected an unconfirmed delete, got %v", err)
	}
	ledger, err := s.readAgentRunLedger(t.Context(), grant.run)
	if err != nil || len(ledger.outcomes) != 1 {
		t.Fatalf("ledger read: %v, %v", ledger, err)
	}
	item := ledger.outcomes[0]
	if item.Status != "unconfirmed" || !strings.Contains(strings.ToLower(item.Reason), "check") {
		t.Errorf("unexpected ledger entry: %+v", item)
	}
	answer, _, err := s.workerChatCheckedAnswer(t.Context(), grant.run, workerChatRunInfo{}, "All deletions failed.", true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(answer, "failed.") || strings.Contains(answer, "Failed:") || !strings.Contains(answer, "Not confirmed") ||
		!strings.Contains(answer, ids[0].(string)) || !strings.Contains(strings.ToLower(answer), "check") {
		t.Errorf("final answer: %s", answer)
	}
	if zh := ledger.report("全部删除失败。", true); strings.Contains(zh, "失败：") || !strings.Contains(zh, "未确认") || !strings.Contains(zh, "核实") {
		t.Errorf("final answer: %s", zh)
	}
	ledger.outcomes = append(ledger.outcomes, agentWriteOutcome{Tool: "delete_issue", Target: "DEV-3", Status: agentWriteFailed, Reason: writeLockBusyMessage})
	mixed := ledger.report(item.Target+" failed. DEV-3 failed because the server was busy.", false)
	if strings.Contains(mixed, item.Target+" failed") || !strings.Contains(mixed, "DEV-3 failed because") ||
		!strings.Contains(mixed, "Not confirmed: "+item.Target) || !strings.Contains(mixed, "Failed: DEV-3") {
		t.Errorf("mixed final answer: %s", mixed)
	}
}

func TestBatchDeleteIssueFamily(t *testing.T) {
	t.Run("mixed confirmations", func(t *testing.T) {
		var batch batchDeleteResult
		batch.withIssueReceipts(t.Context(), "delete_issue", []string{"refused", "uncertain", "parent"})
		batch.add("refused", nil, errors.New("refused before commit"))
		batch.add("uncertain", nil, store.ErrCommitOutcomeUnknown)
		for _, id := range batch.requested {
			batch.confirmed[id] = deletedIssueReceipt(domain.Issue{ID: id})
		}
		batch.add("parent", batch.confirmed["parent"], nil)
		result, err := batch.receipt()
		if err != nil {
			t.Fatal(err)
		}
		failures, _ := result.(map[string]any)["errors"].([]map[string]string)
		if len(failures) != 1 || failures[0]["id"] != "uncertain" || failures[0]["error"] != writeUnconfirmedMessage {
			t.Fatalf("expected only the unconfirmed warning: %v", result)
		}
	})
	for _, mode := range []string{"tool", "agent", "child first", "tool child refused", "agent child refused"} {
		t.Run(mode, func(t *testing.T) {
			repo, f := toolWaitDatabase(t)
			ws := f.data.Workspace.URLKey
			create := func(title string, parent *string) domain.Issue {
				return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
					domain.IssueCreateInput{Title: title, ParentID: parent, TeamID: f.data.Teams[0].ID}, ws, http.StatusCreated)
			}
			parent := create("Parent", nil)
			child := create("Child", &parent.ID)
			grandchild := create("Grandchild", &child.ID)
			ids := []any{parent.ID, child.Identifier, child.ID}
			wantCommits := 1
			if mode == "child first" {
				ids = []any{child.ID, parent.ID}
				wantCommits = 2
			}
			s := &server{store: repo, uploadPath: t.TempDir()}
			actor := mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
			ctx := mcpRouteContext(t.Context(), actor)
			commits := 0
			var before func() error
			attempts := 0
			if strings.HasSuffix(mode, "child refused") {
				ids = []any{child.Identifier, parent.ID}
				before = func() error {
					attempts++
					if attempts == 1 {
						return errors.New("child refused before commit")
					}
					return nil
				}
			}
			repo.SetWriteCommitForTesting(t, true, before, func(tx *sql.Tx) error {
				commits++
				return tx.Commit()
			}, false)
			args := map[string]any{"ids": ids}
			var result any
			var err error
			if strings.HasPrefix(mode, "agent") {
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
				var refs []agentRunChangeRef
				grant := batchDeleteGrant(t, s, actor)
				result, refs, err = s.callAgentRunTool(r, grant, "delete_issue", args)
				ledger, readErr := s.readAgentRunLedger(ctx, grant.run)
				if readErr != nil {
					t.Fatal(readErr)
				}
				var targets []string
				for _, outcome := range ledger.outcomes {
					if outcome.Tool != "delete_issue" || outcome.Status != agentWriteSucceeded || outcome.Reason != "" {
						t.Errorf("unexpected batch outcome: %+v", outcome)
					}
					targets = append(targets, outcome.Target)
				}
				if len(targets) != 2 || !slices.Contains(targets, child.Identifier) || !slices.Contains(targets, parent.Identifier) {
					t.Errorf("ledger targets %v, want %s and %s", targets, child.Identifier, parent.Identifier)
				}
				if mode == "agent child refused" {
					entries, readErr := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{ResourceID: grant.run.ID})
					if readErr != nil || len(entries) != 2 || entries[0].Result != store.AuditResultSuccess || entries[1].Result != store.AuditResultSuccess {
						t.Errorf("expected two successful audit entries, got %v, %v", entries, readErr)
					}
				}
				if len(refs) != 1 {
					t.Errorf("got %d changes for one deletion", len(refs))
				}
			} else {
				result, err = s.callFlowTool(ctx, actor, "delete_issue", args)
			}
			if err != nil {
				t.Fatal(err)
			}
			if before != nil && attempts != 2 {
				t.Fatalf("expected a refused child and a committed parent, got %d attempts", attempts)
			}
			receipt := result.(map[string]any)
			items := receipt["items"].([]any)
			if receipt["deleted"] != 2 || receipt["errors"] != nil || len(items) != 2 || commits != wantCommits {
				t.Fatalf("commits=%d receipt=%v", commits, receipt)
			}
			seen := map[string]int{}
			for _, raw := range items {
				item := raw.(map[string]any)
				seen[item["id"].(string)]++
				if item["deleted"] != true || item["restorable"] != true {
					t.Errorf("incomplete receipt: %v", item)
				}
			}
			if seen[parent.ID] != 1 || seen[child.ID] != 1 {
				t.Errorf("requested issues: %v", seen)
			}
			for _, id := range []string{parent.ID, child.ID, grandchild.ID} {
				if _, err := repo.IssueRecord(t.Context(), ws, id); !errors.Is(err, sql.ErrNoRows) {
					t.Errorf("read deleted issue %s: %v", id, err)
				}
			}
		})
	}
}
