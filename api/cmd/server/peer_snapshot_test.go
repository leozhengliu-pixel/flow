package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Keep a refresh registered through admission, with an explicit release for
// tests that need the worker to finish before delivery or a second attempt.
func holdRouteRefresh(t *testing.T, s *server, key string) func() {
	t.Helper()
	v := &s.workspaceVersions
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.loading == nil {
		v.loading = make(map[string]*workspaceReload)
	}
	if v.loading[key] != nil {
		t.Fatal("unexpected concurrent refresh")
	}
	load := &workspaceReload{done: make(chan struct{})}
	v.loading[key] = load
	release := sync.OnceFunc(func() {
		v.mu.Lock()
		delete(v.loading, key)
		close(load.done)
		v.mu.Unlock()
	})
	t.Cleanup(release)
	return release
}

func TestPeerSnapshotAtRest(t *testing.T) {
	scaleOptions(t)
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	s.initCoding(appconfig.CodingConfig{})
	issue, project := f.issueOf(t, f.public), f.project(t, "Rest", f.public)
	now := time.Now().UTC()
	task := domain.AgentTask{ID: idgen.New("task-"), WorkspaceKey: f.key, IssueID: issue, TeamID: f.public,
		CreatorID: f.data.Viewer.ID, CodingSessionID: idgen.New("session-"), Status: "pending", CreatedAt: now, UpdatedAt: now}
	session := domain.CodingSession{ID: task.CodingSessionID, WorkspaceKey: f.key, AgentSessionID: task.ID,
		IssueID: issue, Source: domain.CodingSourceIssue, CreatorID: task.CreatorID, CreatedAt: now}
	if _, _, err := s.store.CreateCodingSession(t.Context(), session, task, ""); err != nil {
		t.Fatal(err)
	}
	projectTask, err := s.store.CreateAgentInitiatedTask(t.Context(), domain.AgentTask{
		ID: idgen.New("task-"), WorkspaceKey: f.key, ResourceType: "project", ResourceID: project,
		CreatorID: f.data.Viewer.ID, AppUserID: "app_agent", Prompt: "Read project",
	})
	if err != nil {
		t.Fatal(err)
	}
	projectSession := peerTaskSession(t, s.store, projectTask)
	environment := peerTaskSession(t, s.store, peerCodingTask(f.key, codingEnvironmentAnchorResource, f.data.Viewer.ID))
	standalone := peerTaskSession(t, s.store, peerCodingTask(f.key, codingAnchorAgentChat, f.data.Viewer.ID))
	chat := seedPeerConversation(t, s.store, f.key, f.data.Viewer.ID)
	if err := s.store.ReloadWorkspace(t.Context(), f.key); err != nil {
		t.Fatal(err)
	}
	holdRouteRefresh(t, s, "another-workspace")
	for _, tc := range []struct {
		pattern, target string
		handle          http.HandlerFunc
	}{
		{"GET /api/projects/{id}", "/api/projects/" + project, s.getProjectRecord},
		{"GET /api/issue-records/project-summary", "/api/issue-records/project-summary?projectId=" + project, s.issueRecordProjectSummary},
		{"POST /api/issue-records/visibility", "", s.issueRecordVisibility},
		{"GET /api/drafts", "", s.listDrafts},
		{"GET /api/notifications", "", s.listNotifications},
		{"GET /api/notifications/state", "", s.notificationState},
		{"GET /api/pulse/capabilities", "", s.getPulseCapabilities},
		{"GET /api/pulse/unread", "", s.getPulseUnread},
		{"GET /api/sync/manifest", "", s.syncManifest},
		{"GET /api/sync/changes", "/api/sync/changes?surface=resource-window&after=0&settings=1", s.syncChanges},
		{"GET /api/sync/changes", "/api/sync/changes?surface=local-store&mode=issues&workspaceId=" + f.data.Workspace.ID + "&after=0&authzEpoch=" + url.QueryEscape(f.epoch(t)), s.syncChanges},
		{"GET /api/viewer", "", s.getViewer},
		{"GET /api/agent/status", "", s.agentStatus},
		{"GET /api/api-keys", "", s.listAPIKeys},
		{"GET /api/agent-tasks", "/api/agent-tasks?issueId=" + issue, s.listApplicationAgentTasks},
		{"GET /api/agent-tasks", "/api/agent-tasks?resourceType=project&resourceId=" + project, s.listApplicationAgentTasks},
		{"GET /api/coding/sessions", "", s.listCodingSessions},
		{"GET /api/coding/sessions/{id}", "/api/coding/sessions/" + session.ID, s.getCodingSession},
		{"GET /api/coding/sessions/{id}", "/api/coding/sessions/" + projectSession.ID, s.getCodingSession},
		{"GET /api/coding/sessions/{id}", "/api/coding/sessions/" + environment.ID, s.getCodingSession},
		{"GET /api/workspaces/{workspaceKey}/access-status", "/api/workspaces/" + f.key + "/access-status", s.workspaceAccessStatus},
		{"GET /api/issue-records/{id}/context", "/api/issue-records/" + issue + "/context", s.getIssueRecordContext},
		{"GET /api/issue-records/{id}/related", "/api/issue-records/" + issue + "/related", s.getIssueRecordRelated},
		{"GET /api/search/semantic", "/api/search/semantic?q=Rest&sort=relevance&includeArchived=false&limit=40", s.semanticSearch},
		{"GET /api/projects/{id}/updates", "/api/projects/" + project + "/updates", s.listProjectUpdates},
		{"GET /api/projects/{id}/history", "/api/projects/" + project + "/history?limit=200", s.projectHistory},
		{"GET /api/coding/status", "", s.getCodingStatus},
		{"GET /api/account/settings", "", s.getUserSettings},
		{"GET /api/workspace/preferences", "", s.getWorkspacePreferences},
		{"GET /api/resource-windows/members", "/api/resource-windows/members?collection=users&limit=50", s.scaleMembers},
		{"GET /api/agent-tasks/{id}", "/api/agent-tasks/" + task.ID + "?after=", s.getApplicationAgentTask},
		{"GET /api/agent-tasks/{id}", "/api/agent-tasks/" + projectTask.ID + "?after=", s.getApplicationAgentTask},
		{"GET /api/agent-tasks/{id}", "/api/agent-tasks/" + environment.AgentSessionID + "?after=", s.getApplicationAgentTask},
		{"GET /api/agent-tasks/{id}", "/api/agent-tasks/" + standalone.AgentSessionID + "?after=", s.getApplicationAgentTask},
		{"GET /api/agent/sessions/{id}", "/api/agent/sessions/" + chat, s.getAgentSession},
		{"GET /api/issue-records/{id}/comment-actions", "/api/issue-records/" + issue + "/comment-actions", s.issueRecordAlias(s.listCommentActions)},
		{"GET /api/realtime/events", "/api/realtime/events?workspace=" + f.key + "&issues=paged", s.realtimeEvents},
		{"GET /api/realtime/events", "/api/realtime/events?workspace=" + f.key + "&issues=paged&sync=2&workspaceId=" + f.data.Workspace.ID + "&surface=projects-page&authzEpoch=old%3A1", s.realtimeEvents},
		{"GET /api/issue-records/bootstrap", "", s.batchIssueBootstrap(http.HandlerFunc(s.issueRecordsBootstrap)).ServeHTTP},
		{"POST /api/recent", "", s.recordRecentResource},
		{"POST /api/realtime/presence", "/api/realtime/presence?issues=paged", s.updatePresence},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			method, path, _ := strings.Cut(tc.pattern, " ")
			target := tc.target
			if target == "" {
				target = path
			}
			local := strings.HasPrefix(target, "/api/sync/changes?surface=local-store")
			if local {
				enableLocalStoreShadowTest(t)
			}
			checkPeerRouteModes(t, s, f.key, tc.pattern, method, target)
			if tc.pattern == "GET /api/agent-tasks/{id}" {
				release := holdRouteRefresh(t, s, f.key)
				checkSnapshotTask(t, s, f.scalePlatformFixture, f.admin, target)
				release()
			}
			run := func(control bool) []string {
				t.Helper()
				var mu sync.Mutex
				var statements []string
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				ctx = store.WithSQLStatementObserver(ctx, func(q string) {
					mu.Lock()
					defer mu.Unlock()
					statements = append(statements, q)
				})
				body := `{"ids":["` + issue + `"]}`
				if path == "/api/recent" {
					body = `{"type":"issue","id":"` + issue + `"}`
				}
				if path == "/api/realtime/presence" {
					body = `{"clientId":"browser","active":false}`
				}
				req := httptest.NewRequestWithContext(ctx, method, f.host.URL+target, nil)
				if method == "POST" {
					req = httptest.NewRequestWithContext(ctx, method, f.host.URL+target, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
				}
				if path != "/api/realtime/events" {
					req.Header.Set("X-Workspace-Key", f.key)
				}
				if local {
					req.Header.Set(localStoreHeader, f.data.Viewer.ID)
				}
				if path == "/api/issue-records/bootstrap" {
					req.Header.Set("X-Flow-Projection", "issue-detail")
					req.Header.Set("X-Client-ID", "browser")
				}
				for _, cookie := range f.admin.Jar.Cookies(req.URL) {
					req.AddCookie(cookie)
				}
				mux := http.NewServeMux()
				calls := 0
				mux.HandleFunc(tc.pattern, func(w http.ResponseWriter, r *http.Request) {
					calls++
					if r.Context().Value(issueReadSnapshotKey{}) != nil || r.Context().Value(realtimeSessionKey{}) != nil || sessionBootstrapFor(r) != nil || writeAdmissionFrom(r.Context()) != nil {
						t.Errorf("expected installed authorization (control=%t)", control)
					}
					tc.handle(w, r)
				})
				auth := s.authenticate(s.limitAuthenticatedAPI(mux))
				if control {
					// Retain the real cold scope and dispatch mux. Give authorization
					// no snapshot routes. Settings membership needs its exact pattern.
					if path == "/api/api-keys" || path == "/api/account/settings" {
						saved := routeReadModes[tc.pattern]
						routeReadModes[tc.pattern] = waitSettings
						defer func() { routeReadModes[tc.pattern] = saved }()
					} else {
						installed := auth
						auth = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							ctx := context.WithValue(r.Context(), coldAuthorizationMuxKey{}, http.NewServeMux())
							installed.ServeHTTP(w, r.WithContext(ctx))
						})
					}
				}
				w := httptest.NewRecorder()
				var out http.ResponseWriter = w
				if path == "/api/realtime/events" {
					out = encodingFlushRecorder{ResponseRecorder: w, onFlush: cancel}
				}
				s.projectionGate.holdProjections(s.withColdMetadataRouteMux(mux, auth)).ServeHTTP(out, req)
				status := http.StatusOK
				if path == "/api/recent" {
					status = http.StatusNoContent
				}
				mu.Lock()
				defer mu.Unlock()
				if calls != 1 || w.Code != status || len(statements) == 0 || path == "/api/realtime/events" && !w.Flushed {
					t.Fatalf("control=%t calls=%d status=%d statements=%d flushed=%t", control, calls, w.Code, len(statements), w.Flushed)
				}
				return slices.Clone(statements)
			}
			// Warm caches. A repeated search is only stored after several requests.
			for range 4 {
				run(true)
			}
			want := run(true)
			if got := run(false); !slices.Equal(got, want) {
				i := 0
				for i < min(len(got), len(want)) && got[i] == want[i] {
					i++
				}
				t.Errorf("SQL sequence differs at statement %d (got %d, installed %d)", i+1, len(got), len(want))
			}
		})
	}
}

func checkSnapshotTask(t *testing.T, s *server, f scalePlatformFixture, client *http.Client, target string) {
	t.Helper()
	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("GET /api/agent-tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Context().Value(issueReadSnapshotKey{}) == nil {
			t.Fatal("task detail waited for installation")
		}
		s.getApplicationAgentTask(w, r)
	})
	f.admin = client
	req := scaleSmallReadRequest(f, target).WithContext(t.Context())
	w := serveWorkspaceReadRetry(s, mux, req)
	page := decodeRecorder[struct{ Session domain.AgentTask }](t, w, http.StatusOK)
	if calls != 1 || req.URL.Path != "/api/agent-tasks/"+page.Session.ID {
		t.Fatalf("expected one snapshot for %s, got %d calls and task %q", target, calls, page.Session.ID)
	}
}

func checkPeerRouteModes(t *testing.T, s *server, key, pattern, method, target string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(pattern, http.NotFoundHandler())
	ctx := context.WithValue(t.Context(), coldAuthorizationMuxKey{}, mux)
	ctx = context.WithValue(ctx, authUserContextKey{}, domain.User{ID: "viewer", Active: true})
	ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{userID: "viewer", sessionToken: "cookie"})
	req := httptest.NewRequestWithContext(ctx, method, target, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cookie"})
	if req.URL.Path != "/api/realtime/events" {
		req.Header.Set("X-Workspace-Key", key)
	}
	if req.URL.Path == "/api/issue-records/bootstrap" {
		req.Header.Set("X-Flow-Projection", "issue-detail")
		req.Header.Set("X-Client-ID", "browser")
	}
	retry := context.WithValue(ctx, issueReadRetryKey{}, issueReadRetry{workspaceID: "original"})
	check := func(phase string, r *http.Request, want bool) {
		t.Helper()
		var got bool
		switch pattern {
		case "GET /api/realtime/events":
			got = s.realtimeSessionRead(r, key)
		case "GET /api/issue-records/bootstrap":
			got = s.sessionBootstrapUsesSQL(r, key)
		case "POST /api/recent", "POST /api/realtime/presence":
			got = s.routeWriteRule(r) == personalPointWrite
		default:
			rule := s.readMode(r, key)
			got = rule.mode == snapshotOnly
			if rule.probe != !want {
				t.Errorf("%s: unexpected installed probe %t", phase, rule.probe)
			}
		}
		if got != want {
			t.Errorf("%s: snapshot=%t, want %t", phase, got, want)
		}
	}
	check("idle", req, false)
	release := holdRouteRefresh(t, s, key)
	check("loading", req, true)
	release()
	check("idle after refresh", req, false)
	switch pattern {
	case "POST /api/recent", "POST /api/realtime/presence":
		retry = context.WithValue(ctx, writeRestartKey{}, &writeRestart{count: 1})
	case "GET /api/realtime/events":
		retry = context.WithValue(ctx, realtimeSessionKey{}, &realtimeSession{})
	case "GET /api/sync/changes":
		check("after checkpoint", req.WithContext(context.WithValue(ctx, checkpointReadAttemptKey{}, "original")), true)
	case "GET /api/search/semantic":
		check("after checkpoint", req.WithContext(context.WithValue(ctx, searchCheckpointAttemptKey{}, "original")), true)
	}
	check("retry", req.WithContext(retry), true)
}

// WorkspacePeerState compares metadata revisions. Membership changes advance
// the authorization epoch, so commit a separate metadata edit to establish lag.
func (p syncChangesPair) advanceMetadata(t *testing.T) {
	t.Helper()
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.peer_metadata", "", nil, func(data *domain.Bootstrap) error {
		data.Workspace.Name += " updated"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPeerSnapshotRefreshRace(t *testing.T) {
	p := newSyncChangesPair(t)
	ws := p.data.Workspace
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member", p.data.Teams[0].ID)
	if err := p.peer.store.ReloadWorkspace(t.Context(), ws.URLKey); err != nil {
		t.Fatal(err)
	}
	if err := p.repository.RemoveMember(t.Context(), ws.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	p.advanceMetadata(t)
	p.assertBehind(t)
	if _, err := p.peer.coordinator.CacheIncr(t.Context(), p.peer.workspaceVersionKey(ws.URLKey)); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "on"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
			for _, tc := range []struct {
				name   string
				client *http.Client
				want   int
			}{
				{"member", p.admin, http.StatusOK}, {"removed", member, http.StatusForbidden},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var started atomic.Bool
					ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
						// The installed path has been selected, but its first comparison
						// with SQL has not yet finished.
						if strings.Contains(q, "LEFT JOIN workspace_record_journal_heads j") && started.CompareAndSwap(false, true) {
							holdRouteRefresh(t, p.peer, ws.URLKey)
						}
					})
					mux := http.NewServeMux()
					mux.HandleFunc("GET /api/viewer", func(w http.ResponseWriter, r *http.Request) {
						if tc.want != http.StatusOK || r.Context().Value(issueReadSnapshotKey{}) == nil {
							t.Error("unexpected dispatch or installed policy")
						}
						p.peer.getViewer(w, r)
					})
					req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+"/api/viewer", nil)
					req.Header.Set("X-Workspace-Key", ws.URLKey)
					for _, cookie := range tc.client.Jar.Cookies(req.URL) {
						req.AddCookie(cookie)
					}
					w := httptest.NewRecorder()
					p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)).ServeHTTP(w, req)
					if !started.Load() || w.Code != tc.want {
						t.Fatalf("started=%t status=%d want=%d", started.Load(), w.Code, tc.want)
					}
					p.assertBehind(t)
				})
			}
		})
	}
	t.Run("installed wait keeps the observed version", func(t *testing.T) {
		t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
		var started atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "LEFT JOIN workspace_record_journal_heads j") && started.CompareAndSwap(false, true) {
				if err := p.peer.coordinator.CacheDel(t.Context(), p.peer.workspaceVersionKey(ws.URLKey)); err != nil {
					t.Fatal(err)
				}
				// A failed load is still registered when the reader joins it.
				v := &p.peer.workspaceVersions
				load := &workspaceReload{done: make(chan struct{}), err: context.Canceled}
				close(load.done)
				v.mu.Lock()
				if v.loading == nil {
					v.loading = make(map[string]*workspaceReload)
				}
				v.loading[ws.URLKey] = load
				v.mu.Unlock()
				t.Cleanup(func() { v.mu.Lock(); delete(v.loading, ws.URLKey); v.mu.Unlock() })
			}
		})
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/notifications/state", func(http.ResponseWriter, *http.Request) { t.Error("dispatched after failed refresh") })
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+"/api/notifications/state?other=1", nil)
		req.Header.Set("X-Workspace-Key", ws.URLKey)
		for _, cookie := range p.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)).ServeHTTP(w, req)
		if !started.Load() || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Fatalf("started=%t status=%d", started.Load(), w.Code)
		}
	})
}

func TestPeerSnapshotLateWrite(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	issue := f.issueOf(t, f.public)
	for _, tc := range []struct {
		path, body string
		handle     http.HandlerFunc
		status     int
	}{
		{"/api/recent", `{"type":"issue","id":"` + issue + `"}`, s.recordRecentResource, http.StatusNoContent},
		{"/api/realtime/presence", `{"clientId":"browser","active":false}`, s.updatePresence, http.StatusOK},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var release func()
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if release == nil && strings.Contains(q, "LEFT JOIN workspace_record_journal_heads j") {
					release = holdRouteRefresh(t, s, f.key)
				}
			})
			mux := http.NewServeMux()
			calls := 0
			mux.HandleFunc("POST "+tc.path, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if release == nil || writeAdmissionFrom(r.Context()) == nil {
					t.Fatal("missing late admission")
				}
				release()
				if calls == 1 {
					if !s.restartWrite(r, store.ErrResourceAccessChanged) {
						t.Error("admission could not restart")
					}
					return
				}
				tc.handle(w, r)
			})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+tc.path, strings.NewReader(tc.body))
			req.Header.Set("X-Workspace-Key", f.key)
			req.Header.Set("Content-Type", "application/json")
			for _, cookie := range f.admin.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			s.withColdMetadataRouteMux(mux, s.authenticate(s.limitAuthenticatedAPI(mux))).ServeHTTP(w, req)
			if calls != 2 || w.Code != tc.status {
				t.Fatalf("calls=%d status=%d", calls, w.Code)
			}
		})
	}
}

func TestPeerSnapshotInstalledRetry(t *testing.T) {
	for _, scenario := range []string{"project", "projection", "replacement", "installed replacement"} {
		t.Run(scenario, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			s := f.peers.servers[0]
			path := "/api/issue-records/bootstrap"
			pattern := "GET " + path
			var move func()
			if scenario == "project" {
				path = "/api/projects/" + f.project(t, "Read retry", f.public)
				pattern = "GET /api/projects/{id}"
				move = f.policyMoves(t)
			}
			previous := s.apiRateLimits()
			defer func() { s.apiRateLimiter = previous }()
			limits := defaultAPIRateLimitConfig()
			limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
			buckets := &workspaceReadBuckets{}
			s.apiRateLimiter = newAPIRateLimiter(limits, buckets)
			calls := 0
			replace := strings.HasSuffix(scenario, "replacement")
			mux := http.NewServeMux()
			mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 2 {
					if replace || sessionBootstrapFor(r) == nil {
						t.Error("unexpected bootstrap retry authority")
					}
					w.WriteHeader(http.StatusOK)
					return
				}
				if sessionBootstrapFor(r) != nil || r.Context().Value(issueReadSnapshotKey{}) != nil {
					t.Fatal("first pass must be installed")
				}
				if move != nil {
					move()
					holdRouteRefresh(t, s, f.key)
					s.getProjectRecord(w, r)
					if r.Context().Value(issueReadSnapshotKey{}) == nil {
						t.Error("project did not retry on a snapshot")
					}
					return
				}
				if replace {
					replacePeerWorkspace(t, f)
				}
				if scenario != "installed replacement" {
					holdRouteRefresh(t, s, f.key)
				}
				if !deferAuthorizationRetry(r, store.ErrAccessChanged) {
					t.Fatal("missing bootstrap retry")
				}
			})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, f.host.URL+path, nil)
			req.Header.Set("X-Workspace-Key", f.key)
			if move == nil {
				req.Header.Set("X-Flow-Projection", "issue-detail")
				req.Header.Set("X-Client-ID", "browser")
			}
			for _, cookie := range f.admin.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			s.withColdMetadataRouteMux(mux, s.authenticate(s.limitAuthenticatedAPI(mux))).ServeHTTP(w, req)
			want, status := 1, http.StatusOK
			if replace {
				status = http.StatusForbidden
			} else if move == nil {
				want = 2
			}
			if calls != want || w.Code != status || len(buckets.keys) != 1 || w.Header().Get("X-RateLimit-Requests-Limit") != "1" {
				t.Errorf("calls=%d status=%d charges=%d", calls, w.Code, len(buckets.keys))
			}
		})
	}
}

func replacePeerWorkspace(t *testing.T, f initiativeLinkFixture) string {
	t.Helper()
	moved := normalizeWorkspaceKey(idgen.New("moved-"))
	workspace := f.data.Workspace
	workspace.URLKey = moved
	if _, err := f.repository.UpdateWorkspace(workspaceFixtureContext(t.Context()), f.key, workspace); err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces[0] = moved
	other, err := f.repository.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Replacement", f.key, "us")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
	if other.Workspace.URLKey != f.key || other.Workspace.ID == f.data.Workspace.ID {
		t.Fatal("expected a replacement workspace")
	}
	return other.Workspace.ID
}

func TestInstalledBootstrapDeliveryIdentity(t *testing.T) {
	for _, delivery := range []string{"projection", "batch"} {
		t.Run(delivery, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			s := f.peers.servers[0]
			const path = "/api/issue-records/bootstrap"
			request := func(ctx context.Context) *http.Request {
				r := scaleSmallReadRequest(f.scalePlatformFixture, path).WithContext(ctx)
				r.Header.Set("X-Flow-Projection", "issue-detail")
				r.Header.Set("X-Client-ID", "browser")
				return r
			}
			mux := http.NewServeMux()
			calls := 0
			mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if sessionBootstrapFor(r) != nil {
					t.Fatal("expected installed bootstrap")
				}
				if calls == 1 {
					if !deferAuthorizationRetry(r, store.ErrAccessChanged) {
						t.Fatal("missing authorization retry")
					}
					return
				}
				// Both admissions have finished. The viewer belongs to both workspaces.
				other := replacePeerWorkspace(t, f)
				if delivery == "projection" {
					s.issueRecordsBootstrap(w, r)
					return
				}
				// Prepare the shared response under a fresh admission at the same key.
				batch := &issueBootstrapBatch{share: true}
				producer := s.withColdMetadataRouteMux(mux, s.authenticate(http.HandlerFunc(s.issueRecordsBootstrap)))
				out := httptest.NewRecorder()
				producer.ServeHTTP(out, request(context.WithValue(t.Context(), issueBootstrapBatchKey{}, batch)))
				if batch.file == nil {
					t.Fatalf("missing shared bootstrap, status=%d", out.Code)
				}
				defer removeLegacySpool(batch.file)
				if batch.workspace != other || !s.deliverIssueBootstrapBatch(w, r, batch, false) {
					t.Fatal("expected delivery decision for the new workspace")
				}
			})
			w := httptest.NewRecorder()
			s.withColdMetadataRouteMux(mux, s.authenticate(mux)).ServeHTTP(w, request(t.Context()))
			if calls != 2 || w.Code != http.StatusForbidden || w.Header().Get(changeCursorHeader) != "" || strings.Contains(w.Body.String(), "Replacement") {
				t.Errorf("calls=%d status=%d cursor=%t", calls, w.Code, w.Header().Get(changeCursorHeader) != "")
			}
		})
	}
}

func TestInstalledReadRetryWorkspace(t *testing.T) {
	t.Run("records", func(t *testing.T) {
		checkResourceWindowInstalledRetry(t, "/api/sync/records?surface=resource-window&kind=projects", "replacement")
	})
	t.Run("trash", func(t *testing.T) {
		checkResourceWindowInstalledRetry(t, "/api/resource-windows/trash", "replacement")
	})
	t.Run("standalone bootstrap", func(t *testing.T) {
		f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
		const path = "/api/issue-records/bootstrap"
		mux := http.NewServeMux()
		calls := 0
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				replacePeerWorkspace(t, initiativeLinkFixture{scalePlatformFixture: f, key: f.data.Workspace.URLKey})
				if !deferAuthorizationRetry(r, store.ErrAccessChanged) {
					t.Fatal("missing bootstrap retry")
				}
			}
		})
		w := serveWorkspaceReadRetry(f.service, mux, scaleSmallReadRequest(f, path))
		if calls != 1 || w.Code != http.StatusForbidden {
			t.Fatalf("calls=%d status=%d", calls, w.Code)
		}
	})
}

func TestResourceWindowManifestInstalledRetry(t *testing.T) {
	checkResourceWindowInstalledRetry(t, "/api/sync/manifest?surface=resource-window",
		"installed", "snapshot", "key", "application", "replacement", "snapshot replacement")
}

func TestResourceWindowMembersInstalledRetry(t *testing.T) {
	checkResourceWindowInstalledRetry(t, "/api/resource-windows/members?collection=users&limit=50",
		"snapshot", "snapshot replacement")
}

func checkResourceWindowInstalledRetry(t *testing.T, path string, scenarios ...string) {
	t.Helper()
	scaleOptions(t)
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			s := f.peers.servers[0]
			move := f.policyMoves(t)
			snapshot := strings.HasPrefix(scenario, "snapshot")
			replace := strings.HasSuffix(scenario, "replacement")
			req := scaleSmallReadRequest(f.scalePlatformFixture, path).WithContext(t.Context())
			category := apiRateSession
			if scenario == "key" || scenario == "application" {
				var token string
				if scenario == "key" {
					token = scaleKey(t, f.scalePlatformFixture, []string{"read"}, nil)
					category = apiRateAPIKey
				} else {
					token, _ = f.application(t, "read")
					category = apiRateOAuth
				}
				scaleWarmCredential(t, f.repository, f.key, token)
				req.Header.Del("Cookie")
				signedByKey(token)(req)
			}
			previous := s.apiRateLimits()
			defer func() { s.apiRateLimiter = previous }()
			limits := defaultAPIRateLimitConfig()
			limits.Budgets[category] = apiRateBudget{Requests: 1}
			buckets := &workspaceReadBuckets{}
			s.apiRateLimiter = newAPIRateLimiter(limits, buckets)
			mux := http.NewServeMux()
			calls := 0
			var other string
			mux.HandleFunc("GET "+req.URL.Path, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if pinned := r.Context().Value(issueReadSnapshotKey{}) != nil; pinned != (calls == 2 && snapshot) {
					t.Fatalf("pass %d snapshot=%t", calls, pinned)
				}
				if calls > 1 {
					if r.URL.Path == "/api/resource-windows/members" {
						s.scaleMembers(w, r)
					} else {
						s.syncManifest(w, r)
					}
					return
				}
				access, ok := s.syncAccess(w, r)
				if !ok {
					t.Fatal("missing initial access")
				}
				move()
				if s.validateResourceWindowAccess(w, r, access) {
					t.Fatal("expected a new authorization attempt")
				}
				if replace {
					other = replacePeerWorkspace(t, f)
				} else if snapshot {
					// A second charge would refuse the repeat itself.
					buckets.exhausted = map[string]float64{"requests": 0}
				}
				if snapshot {
					holdRouteRefresh(t, s, f.key)
				}
			})
			w := serveWorkspaceReadRetry(s, mux, req)
			want, status := 2, http.StatusOK
			if replace {
				want, status = 1, http.StatusForbidden
				if body := w.Body.String(); strings.Contains(body, other) || strings.Contains(body, "Replacement") || strings.Contains(body, `"items"`) {
					t.Error("response included data from the replacement workspace")
				}
			} else if snapshot && w.Code == http.StatusOK {
				if got := decodeRecorder[map[string]any](t, w, http.StatusOK); got["authzEpoch"] != f.epoch(t) {
					t.Error("repeat did not return the current epoch")
				}
			}
			if calls != want || w.Code != status || len(buckets.keys) != 1 || w.Header().Get("X-RateLimit-Requests-Limit") != "1" {
				t.Errorf("calls=%d status=%d charges=%d", calls, w.Code, len(buckets.keys))
			}
		})
	}
}

func TestResourceWindowManifestDeliveryRetry(t *testing.T) {
	scaleOptions(t)
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	move := f.policyMoves(t)
	holdRouteRefresh(t, s, f.key)
	mux := http.NewServeMux()
	calls, changes := 0, 0
	running := false
	mux.HandleFunc("GET /api/sync/manifest", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if running {
			t.Error("repeat started before the previous handler returned")
		}
		running = true
		defer func() { running = false }()
		read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
		if !ok || read.detached == nil {
			t.Fatal("expected a detached policy snapshot")
		}
		if calls <= 2 {
			// Only the delivery check uses this context, after the manifest is encoded.
			change := sync.OnceFunc(func() {
				move()
				changes++
			})
			read.detached = store.WithSQLStatementObserver(read.detached, func(string) { change() })
		}
		s.syncManifest(w, r)
	})
	req := scaleSmallReadRequest(f.scalePlatformFixture, "/api/sync/manifest?surface=resource-window").WithContext(t.Context())
	w := serveWorkspaceReadRetry(s, mux, req)
	if calls != 3 || changes != 2 || w.Code != http.StatusOK || w.Header().Get("Retry-After") != "" {
		t.Fatalf("calls=%d changes=%d status=%d retry=%q", calls, changes, w.Code, w.Header().Get("Retry-After"))
	}
	got := decodeRecorder[map[string]any](t, w, http.StatusOK)
	if got["workspaceId"] != f.data.Workspace.ID || got["authzEpoch"] != f.epoch(t) {
		t.Error("manifest did not carry the final workspace and epoch")
	}
	if used := s.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Errorf("manifest retained %d work bytes", used)
	}
}

func TestWorkspaceReadAPIKeyRetryWork(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	if err := s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.key_list", "", nil, func(data *domain.Bootstrap) error {
		for range 32 {
			data.APIKeys = append(data.APIKeys, domain.APIKey{ID: idgen.New("read-key-"), CreatorID: f.data.Viewer.ID, Name: "Read key", CreatedAt: time.Now().UTC()})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := checkWorkspaceReadRetryWork(t, f, "/api/api-keys", s.listAPIKeys)
	if got := decodeRecorder[[]domain.APIKey](t, w, http.StatusOK); len(got) != 32 {
		t.Errorf("returned %d keys, want 32", len(got))
	}
}

func TestAgentHistoryRetryWork(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	const count = 256
	if err := s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.chat", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for range count {
			data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: idgen.New("agent_session_"), UserID: f.data.Viewer.ID, Title: "Previous turn", Location: "page", CreatedAt: now, UpdatedAt: now})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := checkWorkspaceReadRetryWork(t, f, "/api/agent/sessions", s.listAgentSessions)
	if got := decodeRecorder[[]domain.AgentSession](t, w, http.StatusOK); len(got) != count {
		t.Fatalf("returned %d conversations, want %d", len(got), count)
	}
}

func TestWorkspaceReadPageManifestRetryWork(t *testing.T) {
	scaleOptions(t)
	for _, surface := range []string{"projects-page", "initiatives-page"} {
		t.Run(surface, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			s := f.peers.servers[0]
			w := checkWorkspaceReadRetryWork(t, f, "/api/sync/manifest?surface="+surface, s.syncManifest)
			got := decodeRecorder[map[string]any](t, w, http.StatusOK)
			if got["authzEpoch"] != f.epoch(t) || !strings.Contains(w.Body.String(), scaleCapability) {
				t.Error("expected the final epoch and the full page manifest")
			}
		})
	}
}

// Measure one successful read under each role, then leave exactly that much
// room when another member changes role during delivery.
func checkWorkspaceReadRetryWork(t *testing.T, f initiativeLinkFixture, path string, handle http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	s := f.peers.servers[0]
	move := f.policyMoves(t)
	holdRouteRefresh(t, s, f.key)
	serve := func(change bool) *httptest.ResponseRecorder {
		t.Helper()
		calls, moved := 0, false
		mux := http.NewServeMux()
		req := scaleSmallReadRequest(f.scalePlatformFixture, path)
		atDelivery := func(string) {
			if change && calls == 1 && !moved {
				moved = true
				move()
			}
		}
		ctx := t.Context()
		pinned := path == "/api/api-keys" || path == "/api/agent/sessions"
		if pinned {
			// These lists keep their transaction through the handler read.
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				if strings.Contains(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
					atDelivery(q)
				}
			})
		}
		mux.HandleFunc("GET "+req.URL.Path, func(w http.ResponseWriter, r *http.Request) {
			calls++
			read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
			if !ok || (read.detached == nil) != pinned {
				t.Fatal("unexpected policy snapshot")
			}
			if read.detached != nil {
				read.detached = store.WithSQLStatementObserver(read.detached, atDelivery)
			}
			handle(w, r)
		})
		w := serveWorkspaceReadRetry(s, mux, req.WithContext(ctx))
		wantCalls := 1
		if change {
			wantCalls = 2
		}
		if w.Code != http.StatusOK || moved != change || calls != wantCalls {
			t.Fatalf("status=%d calls=%d moved=%t change=%t", w.Code, calls, moved, change)
		}
		return w
	}
	peak := 0
	for range 2 {
		move()
		s.store.MetadataWorkPeakForTesting()
		serve(false)
		peak = max(peak, s.store.MetadataWorkPeakForTesting())
	}
	release, err := s.store.HoldMetadataReadWorkForTesting(s.store.MetadataWorkReadRoomForTesting() - peak)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	w := serve(true)
	if room := s.store.MetadataWorkReadRoomForTesting(); room != peak {
		t.Errorf("read room after retry=%d, want %d", room, peak)
	}
	return w
}
