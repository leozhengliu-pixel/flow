package main

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coding"
	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func newCreateReceiptFixture(t *testing.T) *mcpContractFixture {
	t.Helper()
	if driver := os.Getenv("FLOW_MCP_TEST_DATABASE_DRIVER"); driver != "" {
		return scaleExternalFixture(t, driver, os.Getenv("FLOW_MCP_TEST_DATABASE_URL"))
	}
	return newMCPContractFixture(t)
}

func createReceiptWorkspace(t *testing.T, f *mcpContractFixture) domain.Bootstrap {
	t.Helper()
	data, ok := f.repository.BootstrapFor(f.data.Workspace.URLKey)
	if !ok {
		t.Fatal("receipt fixture workspace not found")
	}
	return data
}

func TestMCPCreateRetryAfterCommit(t *testing.T) {
	f := newCreateReceiptFixture(t)
	handler := newHandler(f.service)
	post := func(ctx context.Context, session string, payload any) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", bytes.NewReader(mustJSON(t, payload)))
		r.Header.Set("Authorization", "Bearer "+f.secret)
		r.Header.Set("Content-Type", "application/json")
		if session != "" {
			r.Header.Set(mcpSessionHeader, session)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	initialize := func() string {
		w := post(t.Context(), "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
		if session := w.Header().Get(mcpSessionHeader); w.Code == http.StatusOK && session != "" {
			return session
		}
		t.Fatal("initialize did not supply a session ID")
		return ""
	}
	for _, explicit := range []bool{false, true} {
		name := "session"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			before := len(createReceiptWorkspace(t, f).Documents)
			args := map[string]any{"title": "MCP create retry"}
			if explicit {
				args["idempotencyKey"] = strings.Repeat("\u754c", createKeyLimit)
			}
			payload := func(id any) map[string]any {
				return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "save_document", "arguments": args}}
			}
			session := initialize()
			ctx := receiptCancelAfterCommit(t, f.repository, "document.created")
			_ = post(ctx, session, payload(2)) // The disconnected client never reads this response.
			if ctx.Err() == nil {
				t.Fatal("create did not reach the commit event")
			}
			committed := createReceiptWorkspace(t, f).Documents
			if len(committed) != before+1 {
				t.Fatalf("first call persisted %d documents, want one", len(committed)-before)
			}
			id := committed[0].ID
			requestID := 2
			if explicit {
				session, requestID = initialize(), 3
			}
			w := post(t.Context(), session, payload(requestID))
			var receipt map[string]any
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt["id"] != float64(requestID) {
				t.Fatalf("retry did not return a current RPC response: %d %s", w.Code, w.Body.String())
			}
			if result := mcpSuccessfulReceipt(t, receipt); result["id"] != id || len(createReceiptWorkspace(t, f).Documents) != before+1 {
				t.Fatalf("retry returned %v, want the only created document %s", result["id"], id)
			}
			args["title"] = "Different submission"
			w = post(t.Context(), session, payload(requestID))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "belongs to a different submission") {
				t.Fatalf("reusing a key with different arguments did not fail: %d %s", w.Code, w.Body.String())
			}
			args["title"] = "MCP create retry"
			nextID := any("2") // The string ID is distinct from 2 within the same session.
			if explicit {
				args["idempotencyKey"] = "new-create-document"
				nextID = requestID
			}
			w = post(t.Context(), session, payload(nextID))
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &receipt) != nil {
				t.Fatalf("second submission failed: %d %s", w.Code, w.Body.String())
			}
			if result := mcpSuccessfulReceipt(t, receipt); result["id"] == id || len(createReceiptWorkspace(t, f).Documents) != before+2 {
				t.Fatal("a distinct submission with identical arguments did not create a second document")
			}
		})
	}
}

func TestHTTPAgentSessionRetryAfterCommit(t *testing.T) {
	for _, stream := range []bool{false, true} {
		path := "/api/agent/sessions"
		if stream {
			path += "/stream"
		}
		t.Run(path, func(t *testing.T) {
			f := newCreateReceiptFixture(t)
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer provider.Close()
			f.service.agent = appconfig.AgentConfig{Enabled: true, BaseURL: provider.URL, Model: "test"}
			f.service.agentClient = provider.Client()
			handler := newHandler(f.service)
			post := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"message":"Retry this submission"}`))
				r.Header.Set("Authorization", "Bearer "+f.secret)
				r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Idempotency-Key", "agent-session-submit")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}
			sessionIDs := func() []string {
				t.Helper()
				var ids []string
				if err := f.repository.ReadAgentHistory(t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID, nil, func(sessions []domain.AgentSession, _ bool, _ func()) {
					for _, session := range sessions {
						ids = append(ids, session.ID)
					}
				}); err != nil {
					t.Fatal(err)
				}
				return ids
			}
			_ = post()
			ids := sessionIDs()
			firstCalls := calls.Load()
			if len(ids) != 1 || firstCalls == 0 {
				t.Fatalf("first request stored %d sessions and made %d provider calls", len(ids), firstCalls)
			}
			w := post()
			var replayed domain.AgentSession
			if stream {
				_, payload, _ := strings.Cut(w.Body.String(), "\ndata: ")
				var event agentStreamEvent
				if w.Code != http.StatusOK || json.Unmarshal([]byte(payload), &event) != nil || event.Type != "session.completed" || event.Session == nil {
					t.Fatalf("expected a session replay event: %d %s", w.Code, w.Body)
				}
				replayed = *event.Session
			} else if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &replayed) != nil {
				t.Fatalf("expected a session replay: %d %s", w.Code, w.Body)
			}
			if replayed.ID != ids[0] || len(sessionIDs()) != 1 || calls.Load() != firstCalls {
				t.Fatal("retry created another session or ran the model again")
			}
		})
	}
}

func TestHTTPCreateManifestWarningReplay(t *testing.T) {
	s := &server{store: selectedFixtureStore(t), authDisabled: true}
	const path = "/api/oauth-applications/manifest"
	const warning = `199 Flow "Manifest saved. Retry the update to confirm webhook signing."`
	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Warning", warning)
		writeJSON(w, http.StatusCreated, map[string]string{"id": "app"})
	})
	handler := s.withHTTPCreateReceipts(mux, mux)
	for attempt := 1; attempt <= 2; attempt++ {
		r := oauthClientLookupRequest(s, http.MethodPost, path, strings.NewReader("{}"), "test-workspace", s.store.DefaultViewer())
		r.Header.Set("Idempotency-Key", "manifest-warning")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusCreated || w.Header().Get("Warning") != warning || calls != 1 {
			t.Fatalf("attempt %d: status %d, warning %q, calls %d", attempt, w.Code, w.Header().Get("Warning"), calls)
		}
	}
}

func TestHTTPCreateRetryAfter503(t *testing.T) {
	f := newCreateReceiptFixture(t)
	for _, tc := range []struct {
		name        string
		writeError  func(http.ResponseWriter)
		retryStatus int
	}{
		{"ambiguous", func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "Outcome unavailable")
		}, http.StatusServiceUnavailable},
		{"refused", func(w http.ResponseWriter) { writeStoreBusy(w, store.ErrWriteLockBusy) }, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			calls := 0
			mux.HandleFunc("POST /api/documents", func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if calls == 1 {
					tc.writeError(w)
					return
				}
				writeJSON(w, http.StatusCreated, map[string]string{"id": "document"})
			})
			handler := f.service.authenticate(f.service.withHTTPCreateReceipts(mux, mux))
			for _, status := range []int{http.StatusServiceUnavailable, tc.retryStatus} {
				r := httptest.NewRequest(http.MethodPost, "/api/documents", strings.NewReader(`{"title":"Retry this submission"}`))
				r.Header.Set("Authorization", "Bearer "+f.secret)
				r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Idempotency-Key", tc.name)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("got status %d, want %d after %d handler calls", w.Code, status, calls)
				}
			}
		})
	}
}

func TestHTTPCreateRetryAfterCommit(t *testing.T) {
	t.Run("document", testHTTPDocumentCreateRetry)
	t.Run("issue links", testHTTPIssueLinkCreateRetry)
}

func testHTTPDocumentCreateRetry(t *testing.T) {
	f := newCreateReceiptFixture(t)
	handler := newHandler(f.service)
	post := func(ctx context.Context, key string, input map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/documents", bytes.NewReader(mustJSON(t, input)))
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		r.Header.Set("Authorization", "Bearer "+f.secret)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	before := len(createReceiptWorkspace(t, f).Documents)
	input := map[string]string{"title": "HTTP create retry"}
	ctx := receiptCancelAfterCommit(t, f.repository, "document.created")
	_ = post(ctx, "first-document-submit", input)
	if ctx.Err() == nil {
		t.Fatal("create did not reach the commit event")
	}
	committed := createReceiptWorkspace(t, f).Documents
	if len(committed) != before+1 {
		t.Fatalf("first POST persisted %d documents, want one", len(committed)-before)
	}
	readID := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		var result struct{ ID string }
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == "" {
			t.Fatalf("create did not return a document: %d %s", w.Code, w.Body.String())
		}
		header := w.Result().Header
		if header.Get("Content-Type") != "application/json; charset=utf-8" || header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("create result has incorrect response headers: %v", header)
		}
		return result.ID
	}
	id := readID(post(t.Context(), "first-document-submit", input))
	if id != committed[0].ID || len(createReceiptWorkspace(t, f).Documents) != before+1 {
		t.Fatalf("retry returned %s, want the only created document %s", id, committed[0].ID)
	}
	if other := readID(post(t.Context(), "second-document-submit", input)); other == id || len(createReceiptWorkspace(t, f).Documents) != before+2 {
		t.Fatal("a distinct submission with identical data did not create a second document")
	}
	remove := httptest.NewRequest(http.MethodDelete, "/api/documents/"+id, nil)
	remove.Header.Set("Authorization", "Bearer "+f.secret)
	remove.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, remove)
	if w.Code < 200 || w.Code >= 300 {
		t.Fatalf("delete returned %d: %s", w.Code, w.Body)
	}
	if replay := post(t.Context(), "first-document-submit", input); replay.Code != http.StatusForbidden || strings.Contains(replay.Body.String(), input["title"]) {
		t.Fatalf("replay disclosed a deleted document: %d %s", replay.Code, replay.Body)
	}
	if stored := createReceiptWorkspace(t, f).Documents; len(stored) != before+1 {
		t.Fatal("retry recreated a deleted document")
	}
}

func testHTTPIssueLinkCreateRetry(t *testing.T) {
	f := newCreateReceiptFixture(t)
	handler := newHandler(f.service)
	post := func(ctx context.Context, path, key string, input map[string]string) string {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(mustJSON(t, input)))
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		r.Header.Set("Authorization", "Bearer "+f.secret)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		id := receiptEntityID(w.Body.Bytes())
		if w.Code != http.StatusCreated || id == "" {
			t.Fatalf("POST %s returned %d: %s", path, w.Code, w.Body)
		}
		return id
	}
	issueInput := map[string]string{"title": "Issue for link retry", "teamId": f.data.Teams[0].ID}
	issueID := post(t.Context(), "/api/issue-records", "issue-submit", issueInput)
	if replayed := post(t.Context(), "/api/issue-records", "issue-submit", issueInput); replayed != issueID {
		t.Fatalf("issue retry returned %s, want %s", replayed, issueID)
	}
	path := "/api/issue-records/" + issueID + "/links"
	linkInput := map[string]string{"title": "Plan", "url": "https://example.test/plan"}
	ctx := receiptCancelAfterCommit(t, f.repository, "issue.link_created")
	_ = post(ctx, path, "link-submit", linkInput)
	issue, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, issueID)
	if ctx.Err() == nil || err != nil || len(issue.Attachments) != 1 {
		t.Fatalf("expected one committed link before the response was lost: %v", err)
	}
	id := post(t.Context(), path, "link-submit", linkInput)
	if replayed, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, issueID); err != nil || len(replayed.Attachments) != 1 || issue.Attachments[0].ID != id {
		t.Fatalf("retry did not return the only created link: %v", err)
	}
}

func TestHTTPCreateRetryAfterTemplateLookup(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	s := &server{store: repo}
	f := resourceAccessScaleFixture(t, repo)
	user, workspace := f.data.Viewer, f.data.Workspace.URLKey
	ctx := context.WithValue(t.Context(), authUserContextKey{}, user)
	access := issueRequestAccess{workspace: workspace, userID: user.ID, err: driver.ErrBadConn}
	for _, tc := range []struct {
		path   string
		body   string
		create http.HandlerFunc
	}{
		{"/api/documents", `{"title":"Doc","templateId":"template"}`, s.createPortfolioDocument},
		{"/api/asks", `{"title":"Ask","templateId":"template"}`, s.createAsk},
		{"/api/issue-templates", `{"name":"Issue"}`, s.createWorkspaceIssueTemplate},
		{"/api/teams/{id}/templates", `{"name":"Team"}`, s.createIssueTemplate},
		{"/api/document-templates", `{"name":"Document"}`, s.createDocumentTemplate},
		{"/api/loops", `{"name":"Loop","instructions":"Check issues"}`, s.createLoop},
		{"/api/loops/{id}/duplicate", "", s.duplicateLoop},
	} {
		t.Run(tc.path, func(t *testing.T) {
			mux := http.NewServeMux()
			calls := 0
			mux.HandleFunc("POST "+tc.path, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if _, ok := w.(*createResponseWriter); !ok {
					t.Fatal("expected a claimed create receipt")
				}
				// Fail only the access lookup after the receipt has been claimed.
				tc.create(w, r.WithContext(context.WithValue(r.Context(), issueRequestAccessKey{}, access)))
			})
			handler := markInteractiveWrites(s.withHTTPCreateReceipts(mux, mux))
			for attempt := 1; attempt <= 2; attempt++ {
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, strings.ReplaceAll(tc.path, "{id}", "team"), strings.NewReader(tc.body))
				r.Header.Set("X-Workspace-Key", workspace)
				r.Header.Set("Idempotency-Key", "template-lookup")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != http.StatusServiceUnavailable || calls != attempt {
					t.Fatalf("attempt %d: HTTP %d after %d calls", attempt, w.Code, calls)
				}
			}
		})
	}
}

func TestHTTPCreateRetryAfterPreflight(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	s := &server{store: repo}
	f := resourceAccessScaleFixture(t, repo)
	user, workspace := f.data.Viewer, f.data.Workspace.URLKey
	cold, scope := store.WithColdScope(t.Context(), "POST /api/issue-records")
	defer scope.Close()
	legacy, err := repo.ColdRequestView(cold, workspace)
	if err != nil || legacy.BoundedMetadataEnabled() || !repo.BoundedMetadataEnabled() {
		t.Fatalf("expected legacy and bounded views: %v", err)
	}
	// Expire only the handler's read, after the middleware claimed the key.
	expireRead := func(source *store.SQLiteStore, handoff bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			// Cache the viewer's access before the parent query runs with an expired deadline.
			if _, _, err := s.requestIssueQueryAccess(r); err != nil {
				t.Errorf("prepare issue access: %v", err)
				return
			}
			ctx, cancel := context.WithDeadline(r.Context(), time.Now().Add(-time.Second))
			defer cancel()
			r = r.WithContext(ctx)
			if handoff {
				// Reach the former member lookup without rebuilding the projection.
				handOffIssueWriteMetadata(r, workspace, user.ID, f.data)
			}
			service := &server{store: source}
			service.createIssueRecord(w, r)
		}
	}
	ctx := context.WithValue(t.Context(), authUserContextKey{}, user)
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", "")
	for _, tc := range []struct {
		name   string
		refuse http.HandlerFunc
	}{
		{"access", func(w http.ResponseWriter, r *http.Request) {
			access := issueRequestAccess{workspace: workspace, userID: user.ID, err: context.DeadlineExceeded}
			s.createIssueRecord(w, r.WithContext(context.WithValue(r.Context(), issueRequestAccessKey{}, access)))
		}},
		{"targets", expireRead(repo, false)},
		{"projection", expireRead(legacy, false)},
		{"assignee", expireRead(legacy, true)},
		{"parent", expireRead(legacy, true)},
		{"body", func(w http.ResponseWriter, _ *http.Request) { writeDocumentBodyError(w, context.DeadlineExceeded) }},
		{"configuration", func(w http.ResponseWriter, _ *http.Request) { requireSigningSecretStorage(w) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			calls := 0
			mux.HandleFunc("POST /api/issue-records", func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					tc.refuse(w, r)
					return
				}
				// Stop at validation on retry, leaving no saved receipt.
				writeError(w, http.StatusBadRequest, "missing team")
			})
			handler := markInteractiveWrites(s.withHTTPCreateReceipts(mux, mux))
			body := `{"title":"New issue","assigneeId":"unknown"}`
			if tc.name == "parent" {
				body = `{"title":"New issue","parentId":"unknown"}`
			}
			for _, want := range []int{http.StatusServiceUnavailable, http.StatusBadRequest} {
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records", strings.NewReader(body))
				r.Header.Set("X-Workspace-Key", workspace)
				r.Header.Set("Idempotency-Key", tc.name)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != want {
					t.Fatalf("got HTTP %d after %d calls, want %d", w.Code, calls, want)
				}
			}
		})
	}
}

// Expire the request only when the selected store lookup reaches SQL.
func interruptStoreLookup(t *testing.T, ctx context.Context, method string) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	t.Cleanup(cancel)
	var reached atomic.Bool
	t.Cleanup(func() {
		if !reached.Load() {
			t.Errorf("did not reach %s", method)
		}
	})
	return store.WithSQLStatementObserver(ctx, func(string) {
		if outageInWriter(strings.TrimPrefix(method, ".")) {
			reached.Store(true)
			<-ctx.Done()
		}
	})
}

func TestCreateReplayLookupOutage(t *testing.T) {
	s, actor := toolWaitFixture(t)
	defer s.Shutdown(t.Context())
	const key = "saved-document"
	id := mcpSuccessfulReceipt(t, toolDocumentCall(t, s, actor, key))["id"]
	if id == nil {
		t.Fatal("missing document")
	}
	ctx := interruptStoreLookup(t, t.Context(), ".BeginDocumentRead")
	if got := mcpToolErrorText(t, toolDocumentCallIn(t, ctx, s, actor, key)); got != databaseUnavailableMessage {
		t.Errorf("tool replay returned %q", got)
	}
	if got := mcpSuccessfulReceipt(t, toolDocumentCall(t, s, actor, key))["id"]; got != id {
		t.Error("tool replay changed the saved document")
	}

	task := domain.AgentTask{ID: idgen.New("task-"), WorkspaceKey: actor.WorkspaceKey, AppUserID: "app", IssueID: "unavailable", ResourceType: "issue"}
	if _, err := s.store.CreateAgentInitiatedTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	access := issueRequestAccess{workspace: actor.WorkspaceKey, userID: actor.User.ID, err: driver.ErrBadConn}
	failed := context.WithValue(context.WithValue(t.Context(), authUserContextKey{}, actor.User), issueRequestAccessKey{}, access)
	for _, target := range []string{task.ID, task.ID + "-missing"} {
		r := httptest.NewRequestWithContext(failed, http.MethodPost, "/api/agent-tasks/"+target+"/activities", nil)
		r.Header.Set("X-Workspace-Key", actor.WorkspaceKey)
		r.SetPathValue("id", target)
		w := httptest.NewRecorder()
		s.appendApplicationAgentActivity(w, r)
		if w.Code != http.StatusNotFound || w.Header().Get("Retry-After") != "" {
			t.Errorf("activity returned %d for %s", w.Code, target)
		}
		session := domain.CodingSession{CreatorID: actor.User.ID, AgentSessionID: target}
		if err := s.codingSessionAnchorAccess(r, session, false); err != coding.ErrNotFound {
			t.Errorf("coding anchor returned %v for %s", err, target)
		}
		if err := s.checkHTTPCreateReplay(r, actor.WorkspaceKey, "", httpCreateReceipt{}); replayLookupUnavailable(err) != (target == task.ID) {
			t.Errorf("activity replay lookup returned %v for %s", err, target)
		}
	}

	// An activity and a coding prompt both recheck their task anchor.
	for _, kind := range []string{"activity", "prompt"} {
		t.Run(kind, func(t *testing.T) {
			ctx := interruptStoreLookup(t, context.WithValue(t.Context(), authUserContextKey{}, actor.User), "AgentTask")
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agent-tasks/task/activities", nil)
			r.Header.Set("X-Workspace-Key", actor.WorkspaceKey)
			var err error
			if kind == "activity" {
				_, _, err = s.lookupAuthorizedAgentTask(r, "task", false)
			} else {
				err = s.lookupCodingSessionAnchor(r, domain.CodingSession{CreatorID: actor.User.ID, AgentSessionID: "task"}, false)
			}
			if storeReadRetryAfter(err) == 0 {
				t.Errorf("task lookup returned %v", err)
			}
		})
	}

	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("POST /api/documents", func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeJSON(w, http.StatusCreated, map[string]any{"id": id})
	})
	handler := s.withHTTPCreateReceipts(mux, mux)
	post := func(ctx context.Context) *httptest.ResponseRecorder {
		ctx = context.WithValue(ctx, authUserContextKey{}, actor.User)
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/documents", nil)
		r.Header.Set("X-Workspace-Key", actor.WorkspaceKey)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	first := post(t.Context())
	w := post(interruptStoreLookup(t, t.Context(), ".ValidateAuthority"))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "2" || !strings.Contains(w.Body.String(), databaseUnavailableMessage) {
		t.Errorf("HTTP replay returned %d Retry-After %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	if next := post(t.Context()); calls != 1 || first.Code != http.StatusCreated || next.Code != first.Code || next.Body.String() != first.Body.String() {
		t.Error("HTTP replay changed the saved result")
	}
}
