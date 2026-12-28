package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type workspaceReadBuckets struct {
	scriptedBuckets
	starts atomic.Int64
	pinned bool
}

func (b *workspaceReadBuckets) TakeTokens(ctx context.Context, key string, capacity float64, period time.Duration, cost float64, now time.Time) (bool, float64, error) {
	b.pinned = b.pinned || ctx.Value(issueReadSnapshotKey{}) != nil || b.starts.Load() != 0
	return b.scriptedBuckets.TakeTokens(ctx, key, capacity, period, cost, now)
}

type malformedVisibilityBody struct{ reads int }

func (b *malformedVisibilityBody) Read(p []byte) (int, error) {
	b.reads++
	return copy(p, "{"), io.EOF
}

func TestInstalledReadRetryRate(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	limits := defaultAPIRateLimitConfig()
	limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
	t.Run("directory", func(t *testing.T) {
		s := &server{store: f.repository, apiRateLimiter: newAPIRateLimiter(limits, nil)}
		mux := http.NewServeMux()
		calls := 0
		mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				publicDirectoryError(w, r, store.ErrResourceAccessChanged)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		for _, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
			w := serveWorkspaceReadRetry(s, mux, scaleSmallReadRequest(f, "/api/projects"))
			if w.Code != want || calls != 2 || w.Header().Get("X-RateLimit-Requests-Remaining") != "0" {
				t.Fatalf("calls=%d status=%d want=%d", calls, w.Code, want)
			}
		}
	})
	t.Run("different subject", func(t *testing.T) {
		buckets := &scriptedBuckets{}
		s := &server{store: f.repository, apiRateLimiter: newAPIRateLimiter(limits, buckets)}
		user := domain.User{ID: "first"}
		limited := s.limitAuthenticatedAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if authUser(r).ID == "first" {
				user.ID = "second"
				if !deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
					t.Fatal("missing manifest retry")
				}
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		handler := s.retryInstalledAuthorization(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limited.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authUserContextKey{}, user)))
		}))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, scaleSmallReadRequest(f, "/api/sync/manifest?surface=resource-window"))
		if w.Code != http.StatusNoContent || len(buckets.keys) != 2 || buckets.keys[0] == buckets.keys[1] {
			t.Fatalf("status=%d charges=%d", w.Code, len(buckets.keys))
		}
	})
}

func TestWorkspaceReadAdmission(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	issue, project := f.issueOf(t, f.public), f.project(t, "Summary", f.public)
	holdRouteRefresh(t, s, f.key)
	previous := s.apiRateLimits()
	defer func() { s.apiRateLimiter = previous }()
	limits := defaultAPIRateLimitConfig()
	limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
	t.Run("malformed visibility", func(t *testing.T) {
		s.apiRateLimiter = newAPIRateLimiter(limits, nil)
		for _, want := range []int{http.StatusBadRequest, http.StatusTooManyRequests} {
			body := &malformedVisibilityBody{}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, f.host.URL+"/api/issue-records/visibility", body)
			r.Header.Set("X-Workspace-Key", f.key)
			r.Header.Set("Content-Type", "application/json")
			for _, cookie := range f.admin.Jar.Cookies(r.URL) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != want || w.Header().Get("X-RateLimit-Requests-Limit") == "" || body.reads > 1 || want == 400 && body.reads != 1 {
				t.Errorf("status %d, want %d with one charge, body reads %d", w.Code, want, body.reads)
			}
		}
	})
	t.Run("before transaction", func(t *testing.T) {
		buckets := &workspaceReadBuckets{}
		s.apiRateLimiter = newAPIRateLimiter(limits, buckets)
		for i, path := range []string{
			"/api/viewer", "/api/agent/status", "/api/api-keys", "/api/workspaces/" + f.key + "/access-status",
			"/api/pulse/unread", "/api/pulse/capabilities", "/api/projects/" + project, "/api/notifications/state", "/api/sync/manifest",
			"/api/issue-records/visibility", "/api/agent-tasks?issueId=" + issue, "/api/issue-records/project-summary?projectId=" + project,
		} {
			method := http.MethodGet
			if strings.HasSuffix(path, "/visibility") {
				method = http.MethodPost
			}
			buckets.starts.Store(0)
			ctx := store.WithSQLTransactionCountForTesting(t.Context(), &buckets.starts)
			w := f.serve(ctx, f.admin, "", method, path, "{}")
			if buckets.starts.Load() == 0 {
				t.Errorf("%s: expected a snapshot", path)
			}
			if w.Code != http.StatusOK || buckets.pinned || len(buckets.keys) != i+1 {
				t.Fatalf("%s: status %d, charged inside snapshot %t, charges %d", path, w.Code, buckets.pinned, len(buckets.keys))
			}
		}
	})
}

func serveWorkspaceReadRetry(s *server, mux *http.ServeMux, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.withColdMetadataRouteMux(mux, s.authenticate(s.limitAuthenticatedAPI(mux))).ServeHTTP(w, r)
	return w
}

// Change the address after validation requests a retry and before admission
// starts again. The same browser belongs to both workspaces.
func TestWorkspaceReadRetryIdentity(t *testing.T) {
	for _, tc := range []struct{ name, method, path string }{
		{"policy", "GET", "/api/viewer"},
		{"visibility", "POST", "/api/issue-records/visibility"},
		{"anchor", "GET", "/api/agent-tasks"},
		{"task", "GET", "/api/agent-tasks/{id}"},
		{"chat", "GET", "/api/agent/sessions/{id}"},
		{"actions", "GET", "/api/issue-records/{id}/comment-actions"},
		{"detached", "GET", "/api/notifications"},
		{"badge", "GET", "/api/notifications/state"},
		{"manifest", "GET", "/api/sync/manifest"},
		{"account", "GET", "/api/account/settings"},
		{"preferences", "GET", "/api/workspace/preferences"},
		{"picker", "GET", "/api/resource-windows/members"},
		{"access status", "GET", "/api/workspaces/{workspaceKey}/access-status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			s := f.peers.servers[0]
			move := f.policyMoves(t)
			path := strings.ReplaceAll(tc.path, "{workspaceKey}", f.key)
			id := "detail"
			if tc.name == "actions" {
				id = f.issueOf(t, f.public)
			}
			path = strings.ReplaceAll(path, "{id}", id)
			if tc.name == "task" {
				path += "?after="
			}
			if tc.name == "picker" {
				path += "?collection=members&limit=50"
			}
			release := holdRouteRefresh(t, s, f.key)
			attempts, replaced := 0, false
			mux := http.NewServeMux()
			mux.HandleFunc(tc.method+" "+tc.path, func(w http.ResponseWriter, r *http.Request) {
				release()
				attempts++
				if attempts != 1 {
					t.Error("retry dispatched to the replacement workspace")
					return
				}
				read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
				if !ok || (read.detached != nil) != (tc.name == "detached" || tc.name == "badge" || tc.name == "manifest" || tc.name == "picker") {
					t.Fatal("unexpected initial snapshot")
				}
				if tc.name == "anchor" {
					s.agentTaskListResource(r, "project", "project")
				} else {
					move()
				}
				if s.validateIssueRead(w, r, func() {
					moved := normalizeWorkspaceKey(idgen.New("moved-"))
					f.patch(t, "/api/workspaces/"+f.key, map[string]any{"urlKey": moved})
					f.resources.workspaces[0] = moved
					other, err := s.store.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Replacement", f.key, "us")
					if err != nil {
						t.Fatal(err)
					}
					f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
					replaced = other.Workspace.URLKey == f.key && other.Workspace.ID != f.data.Workspace.ID
				}) {
					t.Error("expected delivery to retry")
				}
			})
			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader(`{"ids":["first"]}`)
			}
			r := httptest.NewRequestWithContext(t.Context(), tc.method, f.host.URL+path, body)
			r.Header.Set("X-Workspace-Key", f.key)
			r.Header.Set("Content-Type", "application/json")
			for _, cookie := range f.admin.Jar.Cookies(r.URL) {
				r.AddCookie(cookie)
			}
			w := serveWorkspaceReadRetry(s, mux, r)
			if !replaced || attempts != 1 || w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "Replacement") {
				t.Errorf("replaced=%t attempts=%d status=%d", replaced, attempts, w.Code)
			}
		})
	}
}

func TestWorkspaceReadAgentRun(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s, handler := f.peers.servers[0], f.host.Config.Handler
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WorkerSecret = true, true, testWorkerSecret
	issue := f.issueOf(t, f.public)
	task := domain.AgentTask{ID: idgen.New("mention_"), IssueID: issue, ResourceType: "issue", ResourceID: issue, WorkspaceKey: f.key,
		CreatorID: f.data.Viewer.ID, AppUserID: "app_test", CommentID: idgen.New("comment-"), Trigger: "mention"}
	if err := s.store.CreateMentionTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	t.Run("list sessions through tool", func(t *testing.T) {
		_, token := startWorkerTestRun(t, s, handler, store.AgentRunInput{WorkspaceKey: f.key, SessionID: idgen.New("chat-"), Kind: store.AgentRunKindChat}, agentRunPrincipal{Mode: agentRunModeUser, UserID: f.data.Viewer.ID})
		result, err := peerTool(handler, token, "list_agent_sessions", map[string]any{"issueId": issue}, "")
		raw, encodeErr := json.Marshal(result)
		if err != nil || encodeErr != nil || result["isError"] == true || !strings.Contains(string(raw), task.ID) {
			t.Fatal("expected the run's issue session through the tool route")
		}
	})
	t.Run("revoked personal key", func(t *testing.T) {
		key := authRequest[struct {
			Key    domain.APIKey
			Secret string
		}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Polling", "scopes": []string{"read"}}, f.key, http.StatusCreated)
		poll := func() *http.Request {
			return agentTaskPollRequest(http.MethodGet, f.key, "?issueId="+issue, key.Secret, "")
		}
		before := httptest.NewRecorder()
		handler.ServeHTTP(before, poll())
		if before.Code != http.StatusOK || !strings.Contains(before.Body.String(), task.ID) {
			t.Fatalf("expected a nonempty poll, status %d", before.Code)
		}
		// Finish the first poll's key use before preparing the revoking peer.
		if err := s.store.DrainCredentialActivity(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := f.peers.stores[1].ReloadWorkspace(t.Context(), f.key); err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		called := false
		mux.HandleFunc("GET /api/agent-tasks", func(w http.ResponseWriter, r *http.Request) {
			called = true
			authRequest[any](t, f.admin, http.MethodDelete, f.peers.second.URL+"/api/api-keys/"+key.Key.ID, nil, f.key, http.StatusNoContent)
			s.listApplicationAgentTasks(w, r)
		})
		holdRouteRefresh(t, s, f.key)
		req := poll()
		w := httptest.NewRecorder()
		s.withColdMetadataRouteMux(mux, s.authenticate(mux)).ServeHTTP(w, req)
		if !called || w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), task.ID) {
			t.Fatalf("expected 401 at delivery, called %t status %d", called, w.Code)
		}
	})
}

func TestWorkspaceReadCodingFallback(t *testing.T) {
	t.Run("project snapshot", func(t *testing.T) {
		checkCodingSessionDelivery(t, "project")
	})
	// Document anchors still require an installed read after the snapshot.
	checkCodingSessionDelivery(t, "document")
}

func checkCodingSessionDelivery(t *testing.T, kind string) {
	t.Helper()
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	s.initCoding(appconfig.CodingConfig{})
	var ref string
	if kind == "project" {
		ref = f.project(t, "Session project", f.public)
	} else {
		ref = f.document(t, map[string]any{"title": "Session document", "teamIds": []string{f.public}})
	}
	move := f.policyMoves(t)
	task := domain.AgentTask{ID: idgen.New("task-"), WorkspaceKey: f.key, ResourceType: kind, ResourceID: ref, TeamID: f.public,
		CreatorID: f.data.Viewer.ID, CodingSessionID: idgen.New("session-"), Status: "pending", CreatedAt: time.Now().UTC()}
	session := domain.CodingSession{ID: task.CodingSessionID, WorkspaceKey: f.key, AgentSessionID: task.ID, CreatorID: task.CreatorID, CreatedAt: task.CreatedAt}
	created := false
	create := func(t *testing.T) {
		t.Helper()
		if !created {
			if _, _, err := f.peers.stores[1].CreateCodingSession(t.Context(), session, task, ""); err != nil {
				t.Fatal(err)
			}
			created = true
		}
	}
	const list = "/api/coding/sessions"
	run := func(t *testing.T, path string, change func(int, bool), attempts, status int) {
		t.Helper()
		mux := http.NewServeMux()
		previous := s.apiRateLimits()
		defer func() { s.apiRateLimiter = previous }()
		limits := defaultAPIRateLimitConfig()
		limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
		buckets := &workspaceReadBuckets{}
		s.apiRateLimiter = newAPIRateLimiter(limits, buckets)
		count := 0
		release := holdRouteRefresh(t, s, f.key)
		before := func(next http.HandlerFunc) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				release()
				count++
				change(count, r.Context().Value(issueReadSnapshotKey{}) != nil)
				next(w, r)
			}
		}
		mux.HandleFunc("GET "+list, before(s.listCodingSessions))
		mux.HandleFunc("GET "+list+"/{id}", before(s.getCodingSession))
		ctx := store.WithSQLTransactionCountForTesting(t.Context(), &buckets.starts)
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+path, nil)
		r.Header.Set("X-Workspace-Key", f.key)
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.withColdMetadataRouteMux(mux, s.authenticate(s.limitAuthenticatedAPI(mux))).ServeHTTP(w, r)
		if buckets.pinned || len(buckets.keys) != 1 {
			t.Errorf("expected one charge before opening SQL, pinned %t calls %d", buckets.pinned, len(buckets.keys))
		}
		if count != attempts || w.Code != status || strings.Contains(w.Body.String(), session.ID) != (status == http.StatusOK) {
			t.Errorf("%s: status %d after %d attempts, want %d after %d", path, w.Code, count, status, attempts)
		}
	}
	logout := func(t *testing.T) {
		t.Helper()
		if err := f.peers.stores[1].Logout(t.Context(), sessionTokenOf(t, f.admin, f.host.URL)); err != nil {
			t.Fatal(err)
		}
	}
	if kind == "project" {
		create(t)
		t.Run("policy changed during list", func(t *testing.T) {
			run(t, list, func(_ int, pinned bool) {
				if !pinned {
					t.Fatal("expected a project snapshot")
				}
				move()
			}, 2, http.StatusServiceUnavailable)
		})
		t.Run("session ended during detail retry", func(t *testing.T) {
			run(t, list+"/"+session.ID, func(attempt int, pinned bool) {
				if !pinned {
					t.Fatal("expected a project snapshot")
				}
				if attempt == 1 {
					move()
				} else {
					logout(t)
				}
			}, 2, http.StatusForbidden)
		})
		return
	}
	t.Run("new anchor on policy retry", func(t *testing.T) {
		run(t, list, func(attempt int, pinned bool) {
			if pinned != (attempt <= 2) {
				t.Errorf("attempt %d pinned %t", attempt, pinned)
			}
			if attempt == 1 {
				create(t)
				move()
			}
		}, 3, http.StatusOK)
	})
	t.Run("policy changed during installed list", func(t *testing.T) {
		create(t)
		run(t, list, func(_ int, pinned bool) {
			if !pinned {
				move()
			}
		}, 2, http.StatusServiceUnavailable)
	})
	t.Run("session ended during installed detail", func(t *testing.T) {
		create(t)
		run(t, list+"/"+session.ID, func(_ int, pinned bool) {
			if !pinned {
				logout(t)
			}
		}, 2, http.StatusForbidden)
	})
}

func TestProjectDetailAdmissionRetry(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	path := "/api/projects/" + f.project(t, "Read admission", f.public)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read"}, nil)
	previous := s.apiRateLimits()
	defer func() { s.apiRateLimiter = previous }()
	limits := defaultAPIRateLimitConfig()
	limits.Budgets[apiRateAPIKey] = apiRateBudget{Requests: 1}
	buckets := &workspaceReadBuckets{}
	s.apiRateLimiter = newAPIRateLimiter(limits, buckets)
	release := holdRouteRefresh(t, s, f.key)
	passes, persistent := 0, false
	var resetAt string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		release()
		passes++
		if _, run := agentRunFrom(r.Context()); run {
			if r.Context().Value(issueReadSnapshotKey{}) != nil || deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
				t.Error("installed project read accepted a snapshot retry")
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Context().Value(issueReadSnapshotKey{}) == nil {
			t.Error("expected a pinned detail")
		}
		if persistent && passes == 1 {
			resetAt = w.Header().Get("X-RateLimit-Requests-Reset")
		}
		if persistent || passes == 1 {
			writeAuthorizationReadFailure(w, r, store.ErrResourceAccessChanged)
			return
		}
		s.getProjectRecord(w, r)
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	req.Header.Set("X-Workspace-Key", f.key)
	signedByKey(key)(req)
	w := httptest.NewRecorder()
	handler := s.withColdMetadataRouteMux(mux, s.authenticate(s.limitAuthenticatedAPI(mux)))
	handler.ServeHTTP(w, req)
	if passes != 2 || w.Code != http.StatusOK || buckets.pinned || len(buckets.keys) != 1 || w.Header().Get("X-RateLimit-Requests-Limit") != "1" {
		t.Fatalf("passes=%d status=%d charged inside snapshot=%t charges=%d", passes, w.Code, buckets.pinned, len(buckets.keys))
	}
	passes = 0
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req.WithContext(withAgentRun(t.Context(), store.AgentRun{WorkspaceKey: f.key})))
	if passes != 1 || w.Code != http.StatusNoContent || len(buckets.keys) != 2 {
		t.Fatalf("installed passes=%d status=%d total charges=%d", passes, w.Code, len(buckets.keys))
	}
	release = holdRouteRefresh(t, s, f.key)
	passes, persistent = 0, true
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if passes != 2 || w.Code != http.StatusServiceUnavailable || len(buckets.keys) != 3 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("busy passes=%d status=%d total charges=%d", passes, w.Code, len(buckets.keys))
	}
	if w.Header().Get("X-RateLimit-Requests-Limit") != "1" || w.Header().Get("X-RateLimit-Requests-Remaining") != "0" || resetAt == "" || w.Header().Get("X-RateLimit-Requests-Reset") != resetAt {
		t.Error("expected the original admission headers on the final busy response")
	}
}

func TestMCPRunProjectRetryWarning(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s, handler := f.peers.servers[0], f.host.Config.Handler
	s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WorkerSecret = true, true, testWorkerSecret
	project := f.project(t, "Issue filter", f.public)
	move := f.policyMoves(t)
	_, token := startWorkerTestRun(t, s, handler, store.AgentRunInput{WorkspaceKey: f.key, SessionID: idgen.New("chat-"), Kind: store.AgentRunKindChat}, agentRunPrincipal{Mode: agentRunModeUser, UserID: f.data.Viewer.ID})
	for _, changes := range []int{1, 2} {
		logs := captureServerLogs(t)
		checks := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "workspace_authz_epochs") && strings.Contains(query, "WHERE w.workspace_id=") && checks < changes {
				checks++
				move()
			}
		})
		reply := callMCPReceipt(t, ctx, handler, token, "", "list_issues", map[string]any{"project": project})
		if checks != changes {
			t.Fatalf("expected %d policy moves, got %d", changes, checks)
		}
		if changes == 1 {
			mcpSuccessfulReceipt(t, reply)
		} else {
			mcpToolErrorText(t, reply)
		}
		got := logs.String()
		if strings.Count(got, "tool=list_issues") != changes-1 || strings.Count(got, "cause=access_changed") != changes-1 || strings.Contains(got, "mcp request failed") {
			t.Errorf("unexpected warnings after %d policy moves", changes)
		}
	}
	for _, err := range []error{store.ErrResourceAccessChanged, store.ErrAccessPolicyMoved} {
		if got := requestErrorCode(err); got != "access_changed" {
			t.Errorf("policy change category %q", got)
		}
	}
}
