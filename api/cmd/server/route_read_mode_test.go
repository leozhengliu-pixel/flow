package main

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Count registrations, not requests. Some public handlers bypass workspace
// authorization entirely. Remove each allowance as its route migrates.
func TestRouteReadModeGuard(t *testing.T) {
	expected := map[string]int{
		waitBootstrap.reason: 2,
		waitEvents.reason:    7, waitResources.reason: 35, waitSettings.reason: 65,
		waitAccount.reason: 10, waitPublic.reason: 36,
	}
	extra := map[string]string{
		"POST /api/issue-records/visibility":               "hot",
		"GET /api/workspaces/{workspaceKey}/access-status": "cold: store/SQLiteStore.WorkspaceAccessStatus",
	}
	for pattern, want := range extra {
		if scaleRouteTemperature[pattern] != want || routeReadModes[pattern].mode != snapshotOnly {
			t.Errorf("expected a registered %s snapshot read for %s", want, pattern)
		}
	}
	for pattern, temperature := range scaleRouteTemperature {
		if temperature == "hot" && strings.HasPrefix(pattern, "GET ") {
			if _, ok := routeReadModes[pattern]; !ok {
				t.Errorf("hot read %s has no explicit mode", pattern)
			}
		}
	}
	waits := map[string]int{}
	for pattern, rule := range routeReadModes {
		if _, ok := extra[pattern]; !ok && (scaleRouteTemperature[pattern] != "hot" || !strings.HasPrefix(pattern, "GET ")) {
			t.Errorf("unexpected read registration %s", pattern)
		}
		switch rule.mode {
		case installedWait:
			if strings.TrimSpace(rule.reason) == "" || rule.waitIf != nil {
				t.Errorf("%s needs an unconditional wait reason", pattern)
			}
			waits[rule.reason]++
		case snapshotOnly:
			if rule.reason != "" {
				t.Errorf("%s carries an unconditional wait reason", pattern)
			}
		case installedOrSnapshot:
			t.Errorf("%s needs a coverage check before this mode can be enabled", pattern)
		default:
			t.Errorf("unknown mode on %s", pattern)
		}
	}
	for _, path := range []string{"notifications", "notifications/state", "sync/manifest", "drafts", "pulse/unread", "pulse/capabilities"} {
		if rule := routeReadModes["GET /api/"+path]; rule.mode != snapshotOnly || !rule.cookie {
			t.Errorf("%s needs browser snapshot admission", path)
		}
	}
	if !maps.Equal(waits, expected) {
		t.Errorf("installed wait registrations %v, reviewed %v", waits, expected)
	}
	t.Logf("installed wait registrations by reason: %v", waits)
}

func TestRouteReadModeVariants(t *testing.T) {
	repo, err := store.OpenDatabaseContext(t.Context(), platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	svc := &server{store: repo, coordinator: &coordination.Redis{}}
	release := holdRouteRefresh(t, svc, "workspace")
	mux := http.NewServeMux()
	for _, pattern := range []string{
		"GET /api/drafts", "GET /api/pulse/capabilities", "GET /api/pulse/unread",
		"GET /api/realtime/events", "POST /api/realtime/presence", "POST /api/recent",
		"GET /api/notifications", "GET /api/notifications/state", "GET /api/account/settings",
		"POST /api/issue-records/visibility", "GET /api/issue-records/project-summary", "POST /api/issue-records",
		"GET /api/agent-tasks", "GET /api/agent/status", "GET /api/viewer", "GET /api/api-keys",
		"GET /api/coding/sessions", "GET /api/coding/sessions/{id}", "GET /api/workspaces/{workspaceKey}/access-status",
		"GET /api/projects", "GET /api/projects/{id}", "GET /api/projects/{id}/progress-history",
		"GET /api/issue-records", "GET /api/issue-records/groups", "GET /api/issue-records/{id}",
		"GET /api/issue-records/{id}/history", "GET /api/issue-records/bootstrap", "GET /api/issue-records/custom",
		"GET /api/initiatives", "GET /api/teams", "GET /api/users", "GET /api/workflow-states", "GET /api/issue-labels",
		"GET /api/sync/manifest", "GET /api/sync/changes", "GET /api/documents", "GET /api/labels", "GET /api/search", "GET /api/bootstrap",
	} {
		mux.Handle(pattern, http.NotFoundHandler())
	}
	ctx := context.WithValue(t.Context(), coldAuthorizationMuxKey{}, mux)
	selected := domain.APIKey{TeamRestriction: "selected"}
	legacySelected := domain.APIKey{TeamIDs: []string{"one"}}
	app := domain.APIKey{Actor: "app"}
	check := func(r *http.Request, workspace string, want routeReadMode) {
		t.Helper()
		got := svc.readMode(r, workspace)
		if got.mode != want || (want == installedWait) != (got.reason != "") {
			t.Errorf("%s %s got mode %d (%s), want %d", r.Method, r.URL, got.mode, got.reason, want)
		}
	}
	for _, test := range []struct {
		path string
		key  *domain.APIKey
		want routeReadMode
	}{
		{"/api/notifications", nil, installedWait},
		{"/api/notifications", &selected, installedWait},
		{"/api/agent-tasks?issueId=i", nil, snapshotOnly},
		{"/api/agent-tasks?resourceType=project&resourceId=p", nil, installedWait},
		{"/api/agent-tasks?resourceType=document&resourceId=d", nil, installedWait},
		{"/api/agent-tasks", &app, installedWait},
		{"/api/agent/status", nil, snapshotOnly},
		{"/api/api-keys", nil, snapshotOnly},
		{"/api/coding/sessions", nil, snapshotOnly},
		{"/api/coding/sessions/id", nil, snapshotOnly},
		{"/api/issue-records/project-summary?projectId=p", &selected, snapshotOnly},
		{"/api/issue-records/project-summary?projectId=p&releaseId=r", nil, installedWait},
		{"/api/viewer", nil, snapshotOnly},
		{"/api/workspaces/workspace/access-status", nil, snapshotOnly},
		{"/api/projects", nil, snapshotOnly},
		{"/api/projects?limit=2&cursor=page&includeTotal=true", &domain.APIKey{}, snapshotOnly},
		{"/api/projects?connection=false", nil, snapshotOnly},
		{"/api/projects?first=1", nil, installedWait},
		{"/api/projects?after=", nil, installedWait},
		{"/api/projects?before=x", nil, installedWait},
		{"/api/projects?last=1", nil, installedWait},
		{"/api/projects?orderBy=name", nil, installedWait},
		{"/api/projects?connection=1", nil, installedWait},
		{"/api/projects?connection=TRUE", nil, installedWait},
		{"/api/projects", &selected, installedWait},
		{"/api/projects", &legacySelected, installedWait},
		{"/api/projects", &app, installedWait},
		{"/api/projects/id", nil, snapshotOnly},
		{"/api/projects/id", &selected, snapshotOnly},
		{"/api/projects/id", &app, installedWait},
		{"/api/projects/a%2Fb", nil, installedWait},
		{"/api/projects/id/progress-history", nil, snapshotOnly},
		{"/api/projects/id/progress-history?limit=2", &selected, snapshotOnly},
		{"/api/projects/id/progress-history", &app, installedWait},
		{"/api/projects/a%2Fb/progress-history", nil, installedWait},
		{"/api/issue-records", nil, snapshotOnly},
		{"/api/issue-records/groups", nil, snapshotOnly},
		{"/api/issue-records/ISS-1", &selected, snapshotOnly},
		{"/api/issue-records", &app, installedWait},
		{"/api/issue-records/groups", &app, installedWait},
		{"/api/issue-records/ISS-1", &app, installedWait},
		{"/api/issue-records/ISS-1/history", &app, installedWait},
		{"/api/issue-records/ISS-1/history", nil, snapshotOnly},
		{"/api/issue-records?releaseId=r", nil, installedWait},
		{"/api/issue-records/groups?includeStatusHistory=true", nil, installedWait},
		{"/api/issue-records/ISS-1?releaseId=&includeStatusHistory=false", nil, snapshotOnly},
		{"/api/issue-records/bootstrap", nil, installedWait},
		{"/api/issue-records/custom", nil, installedWait},
		{"/api/missing", nil, installedWait},
		{"/api/sync/manifest", &app, installedWait},
		{"/api/sync/manifest", &selected, installedWait},
		{"/api/sync/changes", nil, snapshotOnly},
		{"/api/sync/changes", &selected, snapshotOnly},
		{"/api/sync/changes", &app, installedWait},
		{"/api/sync/changes?surface=local-store", nil, snapshotOnly},
		{"/api/sync/changes?surface=resource-window", nil, installedWait},
		{"/api/sync/changes?surface=local-store&mode=issues", nil, installedWait},
		{"/api/documents", nil, snapshotOnly},
		{"/api/documents?first=2", &selected, snapshotOnly},
		{"/api/documents", &app, installedWait},
		{"/api/documents?after=x", &app, installedWait},
		{"/api/labels", nil, snapshotOnly},
		{"/api/issue-labels?first=2", &selected, snapshotOnly},
		{"/api/teams?last=2", &selected, snapshotOnly},
		{"/api/users?after=cursor", nil, snapshotOnly},
		{"/api/workflow-states?teamId=one", &legacySelected, snapshotOnly},
		{"/api/initiatives", nil, snapshotOnly},
		{"/api/teams", &app, installedWait},
		{"/api/initiatives", &app, installedWait},
		{"/api/search", nil, snapshotOnly},
		{"/api/search?q=test", &selected, snapshotOnly},
		{"/api/search?types=issue", &legacySelected, snapshotOnly},
		{"/api/search?q=test", &app, installedWait},
		{"/api/search?releaseId=r", nil, installedWait},
		{"/api/search?releaseId=r&q=+&types=project,issue", &selected, installedWait},
		{"/api/search?releaseId=r&types=project", nil, snapshotOnly},
		{"/api/search?releaseId=r&q=test", nil, snapshotOnly},
		{"/api/bootstrap", nil, installedWait},
	} {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, test.path, nil)
		if test.key != nil {
			r = r.WithContext(context.WithValue(ctx, apiKeyContextKey{}, *test.key))
		}
		check(r, "workspace", test.want)
	}
	check(httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records/visibility", nil), "workspace", snapshotOnly)
	check(httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records", nil), "workspace", installedWait)
	run := withAgentRun(ctx, store.AgentRun{WorkspaceKey: "workspace"})
	check(httptest.NewRequestWithContext(run, http.MethodGet, "/api/projects/id", nil), "workspace", installedWait)
	check(httptest.NewRequestWithContext(run, http.MethodGet, "/api/agent-tasks?issueId=i", nil), "workspace", installedWait)
	anchor := context.WithValue(ctx, issueReadRetryKey{}, issueReadRetry{workspaceID: "ws", anchorRetry: true})
	check(httptest.NewRequestWithContext(anchor, http.MethodGet, "/api/coding/sessions/id", nil), "workspace", installedWait)
	for _, user := range []domain.User{{App: true}, {ID: "app_sync"}} {
		appCtx := context.WithValue(ctx, authUserContextKey{}, user)
		check(httptest.NewRequestWithContext(appCtx, http.MethodGet, "/api/sync/changes", nil), "workspace", installedWait)
	}
	for _, user := range []domain.User{{App: true}, {ID: "app_reader"}} {
		appCtx := context.WithValue(ctx, authUserContextKey{}, user)
		check(httptest.NewRequestWithContext(appCtx, http.MethodGet, "/api/issue-records", nil), "workspace", installedWait)
	}
	session := context.WithValue(ctx, authUserContextKey{}, domain.User{ID: "viewer", Active: true})
	session = context.WithValue(session, authenticatedCredentialKey{}, authenticatedCredential{userID: "viewer", sessionToken: "cookie"})
	settings := httptest.NewRequestWithContext(session, http.MethodGet, "/api/account/settings", nil)
	settings.Header.Set("X-Workspace-Key", "workspace")
	check(settings, "workspace", installedWait)
	settings.Header.Del("X-Workspace-Key")
	inferred := context.WithValue(session, workspaceKeyContextKey{}, "workspace")
	check(settings.WithContext(context.WithValue(inferred, inferredAccountWorkspaceKey{}, domain.Workspace{ID: "ws", URLKey: "workspace"})), "workspace", snapshotOnly)
	inbox := httptest.NewRequestWithContext(session, http.MethodGet, "/api/notifications?read=false", nil)
	check(inbox, "workspace", installedWait)
	inbox.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cookie"})
	check(inbox, "workspace", snapshotOnly)
	check(inbox.WithContext(withChatIdentityAuthentication(session, domain.ChatIdentity{UserID: "viewer", AuthProvider: "chat"})), "workspace", installedWait)
	check(inbox.WithContext(context.WithValue(session, apiKeyContextKey{}, domain.APIKey{})), "workspace", installedWait)
	check(inbox.WithContext(context.WithValue(session, authUserContextKey{}, domain.User{ID: "other", Active: true})), "workspace", installedWait)
	for _, path := range []string{"/api/drafts", "/api/pulse/capabilities", "/api/pulse/unread"} {
		req := inbox.Clone(session)
		req.URL.Path = path
		check(req, "workspace", snapshotOnly)
		check(req.WithContext(context.WithValue(session, apiKeyContextKey{}, selected)), "workspace", installedWait)
	}
	for _, path := range []string{"/api/recent", "/api/realtime/presence"} {
		req := httptest.NewRequestWithContext(session, http.MethodPost, path, nil)
		req.Header.Set("X-Workspace-Key", "workspace")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cookie"})
		if rule := svc.routeWriteRule(req); rule == nil || rule.keys || rule.grant == nil {
			t.Errorf("%s needs browser write admission", path)
		}
		req.URL.RawQuery = "other=1"
		if svc.routeWriteRule(req) != nil {
			t.Errorf("%s admitted outside the point route", path)
		}
	}
	stream := inbox.Clone(session)
	stream.URL.Path = "/api/realtime/events"
	const paged = "workspace=workspace&issues=paged"
	const confirmed = paged + "&workspaceId=first"
	for _, query := range []string{
		paged, confirmed, confirmed + "&since=0", confirmed + "&since=8",
		"workspace=workspace", "workspace=other&issues=paged", paged + "&since=1", paged + "&sync=2", paged + "&issues=paged",
		paged + "&workspaceId=", paged + "&since=7&workspaceId=first", paged + "&sync=2&workspaceId=first",
		confirmed + "&workspaceId=first", confirmed + "&since=7&since=7", confirmed + "&since=", confirmed + "&since=-1",
		confirmed + "&since=evt_7%7Enode", confirmed + "&since=9223372036854775808", confirmed + "&since=7&other=1",
		confirmed + "&surface=projects-page", confirmed + "&authzEpoch=1", confirmed + "&",
	} {
		stream.URL.RawQuery = query
		want := query == paged || query == confirmed || query == confirmed+"&since=0" || query == confirmed+"&since=8"
		if svc.realtimeSessionRead(stream, "workspace") != want {
			t.Errorf("unexpected stream admission for %q", query)
		}
	}
	state := inbox.Clone(session)
	state.URL.Path = "/api/notifications/state"
	check(state, "workspace", installedWait)
	state.URL.RawQuery = ""
	state.Header.Set("X-Workspace-Key", "workspace")
	check(state, "workspace", snapshotOnly)
	check(state.WithContext(withAgentRun(session, store.AgentRun{WorkspaceKey: "workspace"})), "workspace", installedWait)
	check(state.WithContext(context.WithValue(session, apiKeyContextKey{}, selected)), "workspace", installedWait)
	project := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects", nil)
	check(project, "", installedWait)
	check(httptest.NewRequest(http.MethodGet, "/api/projects", nil), "workspace", installedWait)
	check(httptest.NewRequestWithContext(ctx, http.MethodHead, "/api/projects", nil), "workspace", installedWait)
	release()
	check(project, "workspace", snapshotOnly)
	check(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/issue-records", nil), "workspace", snapshotOnly)
	check(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects/id/progress-history", nil), "workspace", snapshotOnly)
	check(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects/id", nil), "workspace", installedWait)
	check(state, "workspace", installedWait)
	holdRouteRefresh(t, svc, "workspace")
	svc.authDisabled = true
	check(inbox, "workspace", installedWait)
	for _, name := range []string{"teams", "users", "workflow-states", "issue-labels", "labels", "initiatives"} {
		check(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/"+name, nil), "workspace", installedWait)
	}
	check(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects/id", nil), "workspace", installedWait)
	check(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects/id/progress-history", nil), "workspace", installedWait)
	check(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/search", nil), "workspace", installedWait)
	check(project, "workspace", installedWait)
	check(httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/issue-records", nil), "workspace", snapshotOnly)
	svc.authDisabled = false
	svc.coordinator = nil
	check(project, "workspace", installedWait)
}
