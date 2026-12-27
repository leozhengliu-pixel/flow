package main

import (
	"context"
	"net/http"
	"net/http/httptest"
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
		{"GET /api/viewer", "", s.getViewer},
		{"GET /api/agent/status", "", s.agentStatus},
		{"GET /api/api-keys", "", s.listAPIKeys},
		{"GET /api/agent-tasks", "/api/agent-tasks?issueId=" + issue, s.listApplicationAgentTasks},
		{"GET /api/coding/sessions", "", s.listCodingSessions},
		{"GET /api/coding/sessions/{id}", "/api/coding/sessions/" + session.ID, s.getCodingSession},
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
		{"GET /api/agent/sessions/{id}", "/api/agent/sessions/" + chat, s.getAgentSession},
		{"GET /api/issue-records/{id}/comment-actions", "/api/issue-records/" + issue + "/comment-actions", s.issueRecordAlias(s.listCommentActions)},
		// Compare admission only for streams, batched projections and writes.
		{"GET /api/realtime/events", "/api/realtime/events?workspace=" + f.key + "&issues=paged", nil},
		{"GET /api/issue-records/bootstrap", "", nil},
		{"POST /api/recent", "", nil},
		{"POST /api/realtime/presence", "/api/realtime/presence?issues=paged", nil},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			method, path, _ := strings.Cut(tc.pattern, " ")
			target := tc.target
			if target == "" {
				target = path
			}
			checkPeerRouteModes(t, s, f.key, tc.pattern, method, target)
			run := func(control bool) int64 {
				t.Helper()
				var count atomic.Int64
				ctx := store.WithSQLStatementObserver(t.Context(), func(string) { count.Add(1) })
				body := `{"ids":["` + issue + `"]}`
				if path == "/api/recent" {
					body = `{"type":"issue","id":"` + issue + `"}`
				}
				if path == "/api/realtime/presence" {
					body = "{}"
				}
				req := httptest.NewRequestWithContext(ctx, method, f.host.URL+target, nil)
				if method == "POST" {
					req = httptest.NewRequestWithContext(ctx, method, f.host.URL+target, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
				}
				if path != "/api/realtime/events" {
					req.Header.Set("X-Workspace-Key", f.key)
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
					if tc.handle != nil {
						tc.handle(w, r)
					} else {
						w.WriteHeader(http.StatusOK)
					}
				})
				// The control uses the installed rule with the same authenticated
				// route, cold scope and handler. Run serially and restore the entry.
				auth := s.authenticate(mux)
				if control {
					if tc.handle == nil {
						installed := auth
						auth = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							ctx := context.WithValue(r.Context(), coldAuthorizationMuxKey{}, http.NewServeMux())
							installed.ServeHTTP(w, r.WithContext(ctx))
						})
					} else {
						saved := routeReadModes[tc.pattern]
						routeReadModes[tc.pattern] = waitResources
						defer func() { routeReadModes[tc.pattern] = saved }()
					}
				}
				w := httptest.NewRecorder()
				s.withColdMetadataRouteMux(mux, auth).ServeHTTP(w, req)
				if calls != 1 || w.Code != http.StatusOK || count.Load() == 0 {
					t.Fatalf("control=%t calls=%d status=%d statements=%d", control, calls, w.Code, count.Load())
				}
				return count.Load()
			}
			run(true) // warm caches
			want := run(true)
			if got := run(false); got != want {
				t.Errorf("SQL statements=%d, installed=%d", got, want)
			}
		})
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
		retry = context.WithValue(ctx, writeRestartKey{}, &writeRestart{})
	case "GET /api/realtime/events":
		retry = context.WithValue(ctx, realtimeSessionKey{}, &realtimeSession{})
	case "GET /api/search/semantic":
		check("after checkpoint", req.WithContext(context.WithValue(ctx, searchCheckpointAttemptKey{}, "original")), true)
	}
	check("retry", req.WithContext(retry), true)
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
}
