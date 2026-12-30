package main

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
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
		waitEvents.reason:    6, waitResources.reason: 21, waitSettings.reason: 37,
		waitAccount.reason: 4, waitPublic.reason: 36,
	}
	extra := map[string]string{
		// Legacy calls still use the cold projection. The browser paths read
		// only connection records or the current viewer's subscriptions.
		"GET /api/integrations":                            "cold: server/server.settingsFields",
		"GET /api/push-subscriptions":                      "cold: server/server.listPushSubscriptions",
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
	for _, path := range []string{
		// These paths admit only the exact session forms exercised below.
		// Each handler releases the SQL snapshot before its live access check.
		"sync/records",
		"documents/{id}/comments",
		"documents/{id}/history",
		"documents/{id}/history/{revisionId}",
		"initiatives/{id}/history",
		"pulse/subscriptions/{type}/{id}",
		"pulse/subscriptions/initiative/{id}/project-updates",
		"documents/{id}/permissions",
		"initiatives/{id}",
		"pulse/feed",
		"initiatives/{id}/updates",
		"teams/{id}/settings",
		"teams/{id}/recurring-issues",
		"webhooks",
		"webhooks/{id}/deliveries",
		"workspace/audit-log",
		"integrations",
		"push-subscriptions",
		"resource-windows/trash",
		"application-installations",
		"coding/sessions/{id}/artifacts",
		"account/connections", "account/identities", "account/sessions", "account/passkeys", "account/signing-key",
		"agent/sessions", "reviews", "loop-templates", "coding/settings", "coding/models", "coding/environments", "coding/usage", "workspace/ai-credits",
		"issue-records/{id}/suggestions", "coding/status", "projects/{id}/updates", "projects/{id}/history", "issue-records/{id}/context", "issue-records/{id}/related", "issue-records/{id}/similar", "search/semantic",
		"account/data-exports", "coding/environments/{id}/snapshots", "coding/snapshots/{id}/logs", "coding/environments/{id}", "account/settings", "workspace/preferences", "resource-windows/members", "agent-tasks/{id}", "agent/sessions/{id}", "issue-records/{id}/comment-actions"} {
		if rule := routeReadModes["GET /api/"+path]; rule.mode != snapshotOnly || !rule.cookie || !rule.early || rule.waitIf == nil {
			t.Errorf("%s needs conditional browser admission before opening its snapshot", path)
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
		"GET /api/documents/{id}/comments",
		"GET /api/documents/{id}/history",
		"GET /api/documents/{id}/history/{revisionId}",
		"GET /api/initiatives/{id}/history",
		"GET /api/pulse/subscriptions/{type}/{id}",
		"GET /api/pulse/subscriptions/initiative/{id}/project-updates",
		"GET /api/documents/{id}/permissions",
		"GET /api/initiatives/{id}",
		"GET /api/pulse/feed",
		"GET /api/initiatives/{id}/updates",
		"GET /api/teams/{id}/settings",
		"GET /api/teams/{id}/recurring-issues",
		"GET /api/webhooks",
		"GET /api/webhooks/{id}/deliveries",
		"GET /api/workspace/audit-log",
		"GET /api/integrations",
		"GET /api/push-subscriptions",
		"GET /api/resource-windows/trash",
		"GET /api/application-installations",
		"GET /api/coding/sessions/{id}/artifacts",
		"GET /api/projects/{id}/updates", "GET /api/projects/{id}/history", "GET /api/coding/status",
		"GET /api/issue-records/{id}/suggestions", "GET /api/issue-records/{id}/comment-actions", "GET /api/issue-records/{id}/context", "GET /api/issue-records/{id}/related", "GET /api/issue-records/{id}/similar", "GET /api/search/semantic",
		"GET /api/drafts", "GET /api/pulse/capabilities", "GET /api/pulse/unread",
		"GET /api/realtime/events", "POST /api/realtime/presence", "POST /api/recent",
		"GET /api/notifications", "GET /api/notifications/state", "GET /api/account/settings",
		"GET /api/coding/settings",
		"GET /api/coding/models",
		"GET /api/coding/environments",
		"GET /api/agent/sessions",
		"GET /api/reviews",
		"GET /api/loop-templates",
		"GET /api/coding/usage",
		"GET /api/workspace/ai-credits",
		"GET /api/account/connections",
		"GET /api/account/identities",
		"GET /api/account/sessions",
		"GET /api/account/passkeys",
		"GET /api/account/signing-key",
		"GET /api/account/data-exports",
		"GET /api/coding/environments/{id}/snapshots",
		"GET /api/coding/snapshots/{id}/logs",
		"GET /api/coding/environments/{id}",
		"GET /api/resource-preferences",
		"GET /api/workspace/preferences", "GET /api/resource-windows/members",
		"POST /api/issue-records/visibility", "GET /api/issue-records/project-summary", "POST /api/issue-records",
		"GET /api/agent-tasks/{id}", "GET /api/agent/sessions/{id}", "GET /api/agent-tasks", "GET /api/agent/status", "GET /api/viewer", "GET /api/api-keys",
		"GET /api/coding/sessions", "GET /api/coding/sessions/{id}", "GET /api/workspaces/{workspaceKey}/access-status",
		"GET /api/projects", "GET /api/projects/{id}", "GET /api/projects/{id}/progress-history",
		"GET /api/issue-records", "GET /api/issue-records/groups", "GET /api/issue-records/{id}",
		"GET /api/issue-records/{id}/history", "GET /api/issue-records/bootstrap", "GET /api/issue-records/custom",
		"GET /api/initiatives", "GET /api/teams", "GET /api/users", "GET /api/workflow-states", "GET /api/issue-labels",
		"GET /api/sync/manifest", "GET /api/sync/records", "GET /api/sync/changes", "GET /api/documents", "GET /api/labels", "GET /api/search", "GET /api/bootstrap",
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
	poll := httptest.NewRequestWithContext(session, http.MethodGet, "/api/issue-records/issue/suggestions", nil)
	poll.Header.Set("X-Workspace-Key", "workspace")
	poll.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cookie"})
	check(poll.WithContext(withChatIdentityAuthentication(session, domain.ChatIdentity{UserID: "viewer", AuthProvider: "chat"})), "workspace", installedWait)
	check(poll.WithContext(context.WithValue(session, legacyPointRouteKey{}, true)), "workspace", installedWait)
	check(poll.WithContext(withAgentRun(session, store.AgentRun{WorkspaceKey: "workspace"})), "workspace", installedWait)
	check(poll.WithContext(context.WithValue(session, apiKeyContextKey{}, domain.APIKey{})), "workspace", installedWait)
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
	const search = "/api/search/semantic?q=some+words&sort=relevance&includeArchived=true"
	fullDraft := strings.Replace(pulseDraftPage(), "limit=30", "limit=100", 1)
	const filtered = search + "&filter=%7B%22and%22%3A%5B%7B%22field%22%3A%22team%22%2C%22operator%22%3A%22is%22%2C%22values%22%3A%5B%22t%22%5D%7D%5D%7D&limit=40"
	date := url.QueryEscape(`{"or":[{"and":[{"field":"createdAt","operator":"gte","values":["2026-01-01T00:00:00.000Z"]},{"field":"createdAt","operator":"before","values":["2026-01-02T00:00:00.000Z"]}]}]}`)
	for _, tc := range []struct {
		path string
		mode routeReadMode
	}{
		{"/api/documents/d/comments", snapshotOnly},
		{"/api/documents/d/comments?limit=1", installedWait},
		{"/api/documents/d/permissions", snapshotOnly},
		{"/api/documents/d/permissions?extra=1", installedWait},
		{"/api/initiatives/i", snapshotOnly},
		{"/api/initiatives/i?extra=1", installedWait},
		{"/api/pulse/feed?view=all&limit=30", snapshotOnly},
		{"/api/pulse/feed?view=created&cursor=abc&limit=30", snapshotOnly},
		{"/api/pulse/feed?view=popular&limit=30", snapshotOnly},
		{"/api/pulse/feed?view=following&limit=30", snapshotOnly},
		{"/api/pulse/feed?view=popular&limit=60", snapshotOnly},
		{"/api/pulse/feed?view=popular&limit=90", snapshotOnly},
		{"/api/pulse/feed?view=popular&limit=100", snapshotOnly},
		{"/api/pulse/feed?view=following&limit=60", snapshotOnly},
		{"/api/pulse/feed?view=following&limit=90", snapshotOnly},
		{"/api/pulse/feed?view=following&limit=100", snapshotOnly},
		{"/api/pulse/feed?view=all&limit=100", snapshotOnly},
		{strings.Replace(pulseSaved, "limit=30", "limit=100", 1), snapshotOnly},
		{fullDraft, snapshotOnly},
		{"/api/pulse/feed?view=created&limit=100", installedWait},
		{"/api/pulse/feed?view=all&cursor=abc&limit=100", installedWait},
		{strings.Replace(pulseSaved, "limit=30", "cursor=abc&limit=100", 1), installedWait},
		{strings.Replace(pulseDraftPage(), "limit=30", "cursor=abc&limit=100", 1), installedWait},
		{strings.Replace(fullDraft, "&filter=", "&viewId=v&filter=", 1), installedWait},
		{"/api/pulse/feed?view=all&viewId=a%2Fb&limit=100", installedWait},
		{"/api/pulse/feed?view=all&filter=%7B%22filters%22%3A%5B%5D%7D&limit=100", installedWait},
		{"/api/pulse/feed?view=all&limit=60", installedWait},
		{"/api/pulse/feed?view=created&limit=90", installedWait},
		{"/api/pulse/feed?view=following&cursor=abc&limit=100", installedWait},
		{"/api/pulse/feed?view=popular&cursor=abc&limit=60", installedWait},
		{"/api/pulse/feed?view=popular&limit=61", installedWait},
		{"/api/pulse/feed?view=following&limit=101", installedWait},
		{pulseSaved, snapshotOnly}, {pulseDraftPage(), snapshotOnly},
		{pulseChoice, snapshotOnly}, {pulseProjects, snapshotOnly},
		{pulseChoice + "?extra=1", installedWait}, {pulseProjects + "?extra=1", installedWait},
		{"/api/pulse/subscriptions/other/i", installedWait},
		{"/api/pulse/feed?view=all&filter=x&limit=30", installedWait},
		{"/api/pulse/feed?view=following&viewId=&limit=30", installedWait},
		{initiativeActivity, snapshotOnly}, {"/api/initiatives/i/history", installedWait},
		{historyList + "?projection=summary&limit=200", snapshotOnly}, {historyList + "?limit=200", snapshotOnly},
		{historyList + "?limit=1", installedWait}, {historyList + "/panel-revision", snapshotOnly},
		{historyList + "/r?extra=1", installedWait}, {historyList + "/r%2Fs", installedWait},
		{"/api/pulse/feed?view=all&q=x&limit=30", installedWait},
		{"/api/pulse/feed?view=created&limit=31", installedWait},
		{"/api/initiatives/i/updates", snapshotOnly},
		{"/api/initiatives/i/updates?window=1&limit=20&cursor=c", snapshotOnly},
		{"/api/initiatives/i/updates?window=1&update=u", snapshotOnly},
		{"/api/initiatives/i/updates?window=1&limit=10", installedWait},
		{"/api/initiatives/i/updates?cursor=c", installedWait},
		{"/api/teams/t/settings", snapshotOnly},
		{"/api/teams/t/settings?extra=1", installedWait},
		{"/api/teams/t/recurring-issues", snapshotOnly},
		{"/api/teams/t/recurring-issues?extra=1", installedWait},
		{"/api/webhooks", snapshotOnly},
		{"/api/webhooks?extra=1", installedWait},
		{"/api/webhooks/h/deliveries", snapshotOnly},
		{"/api/webhooks/h/deliveries?status=failed", snapshotOnly},
		{"/api/webhooks/h/deliveries?status=pending", installedWait},
		{"/api/webhooks/h/deliveries?limit=25", installedWait},
		{"/api/webhooks/h/deliveries?cursor=YQ", installedWait},
		{"/api/workspace/audit-log", snapshotOnly},
		{"/api/workspace/audit-log?format=csv", installedWait},
		{"/api/workspace/audit-log?first=10", installedWait},
		{"/api/integrations", snapshotOnly},
		{"/api/integrations?extra=1", installedWait},
		{"/api/push-subscriptions", snapshotOnly},
		{"/api/push-subscriptions?extra=1", installedWait},
		{"/api/resource-windows/trash?collection=trash&limit=50", snapshotOnly},
		{"/api/resource-windows/trash?collection=trash&limit=50&cursor=abc", snapshotOnly},
		{"/api/resource-windows/trash?resourceId=d", installedWait},
		{"/api/resource-windows/trash?collection=trash&limit=51", installedWait},
		{"/api/application-installations", snapshotOnly},
		{"/api/coding/sessions/session/artifacts", snapshotOnly},
		{"/api/coding/sessions/session/artifacts?extra=1", installedWait},
		{"/api/application-installations?extra=1", installedWait},
		{"/api/account/settings", snapshotOnly},
		{"/api/account/settings?", installedWait},
		{"/api/account/settings?workspace=workspace", installedWait},
		{"/api/account/%73ettings", installedWait},
		{"/api/coding/settings", snapshotOnly},
		{"/api/coding/models", snapshotOnly},
		{"/api/coding/environments", snapshotOnly},
		{"/api/coding/environments?archived=true", snapshotOnly},
		{"/api/coding/settings?extra=1", installedWait},
		{"/api/coding/models?extra=1", installedWait},
		{"/api/coding/environments?extra=1", installedWait},
		{"/api/agent/sessions", snapshotOnly},
		{"/api/agent/sessions?cursor=", snapshotOnly},
		{"/api/agent/sessions?cursor=abc_123-4", snapshotOnly},
		{"/api/agent/sessions?cursor=&extra=1", installedWait},
		{"/api/reviews", snapshotOnly},
		{"/api/reviews?cursor=50", snapshotOnly},
		{"/api/reviews?cursor=50.1", snapshotOnly},
		{"/api/loop-templates", snapshotOnly},
		{"/api/agent/sessions?extra=1", installedWait},
		{"/api/reviews?extra=1", installedWait},
		{"/api/loop-templates?extra=1", installedWait},
		{"/api/coding/usage", snapshotOnly},
		{"/api/coding/usage?since=2025-01-01T00%3A00%3A00Z", snapshotOnly},
		{"/api/workspace/ai-credits", snapshotOnly},
		{"/api/coding/usage?extra=1", installedWait},
		{"/api/workspace/ai-credits?extra=1", installedWait},
		{"/api/account/connections", snapshotOnly},
		{"/api/account/identities", snapshotOnly},
		{"/api/account/sessions", snapshotOnly},
		{"/api/account/passkeys", snapshotOnly},
		{"/api/account/signing-key", snapshotOnly},
		{"/api/account/connections?extra=1", installedWait},
		{"/api/account/identities?extra=1", installedWait},
		{"/api/account/sessions?extra=1", installedWait},
		{"/api/account/passkeys?extra=1", installedWait},
		{"/api/account/signing-key?extra=1", installedWait},
		{"/api/account/data-exports", snapshotOnly},
		{"/api/account/data-exports?limit=1", installedWait},
		{"/api/coding/environments/env/snapshots", snapshotOnly},
		{"/api/coding/environments/env/snapshots?limit=10", installedWait},
		{"/api/coding/snapshots/build/logs", snapshotOnly},
		{"/api/coding/snapshots/build/logs?follow=true", installedWait},
		{"/api/coding/environments/env", snapshotOnly},
		{"/api/coding/environments/env?archived=true", installedWait},
		{"/api/resource-preferences", installedWait},
		{"/api/resource-preferences?extra=1", installedWait},
		{"/api/workspace/preferences", snapshotOnly},
		{"/api/workspace/preferences?x=1", installedWait},
		{"/api/sync/records?surface=local-store&mode=issues&workspaceId=ws&kind=issues&authzEpoch=rjg%3A1&revision=2%3A3&onStale=reset&limit=100", snapshotOnly},
		{"/api/sync/records?surface=local-store&mode=issues&workspaceId=ws&kind=issues&authzEpoch=rjg%3A1&revision=2%3A3&onStale=reset&limit=100&cursor=ABC-123_", snapshotOnly},
		{"/api/sync/records?surface=local-store&mode=issues&workspaceId=ws&kind=issues&authzEpoch=rjg%3A1&revision=2%3A3&onStale=reset&limit=100&limit=1", installedWait},
		{"/api/sync/records?surface=local-store&mode=issues&workspaceId=ws&kind=issues&authzEpoch=rjg%3A1&revision=2%3A3&limit=100", installedWait},
		{"/api/sync/records?surface=resource-window&kind=projects", installedWait},
		{"/api/sync/changes?surface=local-store&mode=issues&workspaceId=ws&after=0&authzEpoch=rjg%3A1", snapshotOnly},
		{"/api/sync/changes?surface=local-store&mode=issues&workspaceId=ws&after=0&authzEpoch=old", snapshotOnly},
		{"/api/sync/changes?surface=local-store&mode=issues&workspaceId=ws&after=0", installedWait},
		{"/api/sync/changes?surface=local-store&mode=issues&workspaceId=ws&after=0&authzEpoch=old&limit=1", installedWait},
		{"/api/sync/changes?surface=resource-window&after=42&settings=1", snapshotOnly},
		{"/api/sync/changes?surface=resource-window&after=42", installedWait},
		{"/api/sync/changes?surface=resource-window&after=42&settings=1&after=0", installedWait},
		{"/api/resource-windows/members?collection=users&limit=50", snapshotOnly},
		{"/api/resource-windows/members?collection=members&limit=50&cursor=ABC-123_", snapshotOnly},
		{"/api/resource-windows/members?collection=teamMembers&limit=50", snapshotOnly},
		{"/api/resource-windows/members?collection=invitations&limit=50", snapshotOnly},
		{"/api/resource-windows/members?collection=departedMembers&limit=50", snapshotOnly},
		{"/api/resource-windows/members?collection=trash&limit=50", installedWait},
		{"/api/resource-windows/members?limit=50&collection=users", installedWait},
		{"/api/resource-windows/members?collection=users&limit=100", installedWait},
		{"/api/resource-windows/members?collection=users&limit=50&cursor=", installedWait},
		{"/api/resource-windows/members?collection=users&limit=50&cursor=%41", installedWait},
		{"/api/resource-windows/members?collection=users&limit=50&q=alice", installedWait},
		{"/api/resource-windows/members?collection=members&limit=50&limit=50", installedWait},
		{"/api/agent-tasks?resourceType=project&resourceId=p", snapshotOnly},
		{"/api/agent-tasks?resourceType=project&resourceId=p&resourceId=q", installedWait},
		{"/api/agent-tasks?resourceType=project&resourceId=p&includeArchived=true", installedWait},
		{"/api/agent-tasks?resourceType=document&resourceId=d", installedWait},
		{"/api/agent-tasks/task?after=", snapshotOnly},
		{"/api/agent-tasks/task?after=00000000000000000012", snapshotOnly},
		{"/api/agent-tasks/task", installedWait},
		{"/api/agent-tasks/task?after=12", installedWait},
		{"/api/agent-tasks/task?after=&after=", installedWait},
		{"/api/agent-tasks/x%2Fy?after=", installedWait},
		{"/api/agent/sessions/chat", snapshotOnly},
		{"/api/agent/sessions/%63hat", installedWait},
		{"/api/agent/sessions/chat?after=", installedWait},
		{"/api/issue-records/i/suggestions", snapshotOnly},
		{"/api/issue-records/i/suggestions?workspace=workspace", installedWait},
		{"/api/issue-records/batch/suggestions", installedWait},
		{"/api/issue-records/i/comment-actions", snapshotOnly},
		{"/api/issue-records/i/comment-actions?", installedWait},
		{"/api/issue-records/i/comment-actions?limit=50", installedWait},
		{"/api/issue-records/x%2Fy/comment-actions", installedWait},
		{"/api/coding/status", snapshotOnly},
		{"/api/coding/status?", installedWait},
		{"/api/coding/%73tatus", installedWait},
		{"/api/projects/%70/history?limit=200", installedWait},
		{"/api/projects/%E9%A1%B9%E7%9B%AE-abcdef012345/history?limit=200", installedWait},
		{"/api/projects/p/updates?window=1&update=%41", installedWait},
		{"/api/projects/p/updates?window=1&limit=20&cursor=%41", installedWait},
		{"/api/issue-records/i/context?commentsCursor=%41&activitiesCursor=-", installedWait},
		{"/api/coding/status?workspace=workspace", installedWait},
		{"/api/projects/p/history?limit=200", snapshotOnly},
		{"/api/projects/p/history", installedWait},
		{"/api/projects/p/history?limit=20", installedWait},
		{"/api/projects/p/history?limit=200&cursor=x", installedWait},
		{"/api/projects/p/updates", snapshotOnly},
		{"/api/projects/p/updates?window=1&limit=20", snapshotOnly},
		{"/api/projects/p/updates?window=1&limit=20&cursor=c", snapshotOnly},
		{"/api/projects/p/updates?window=1&update=u", snapshotOnly},
		{"/api/projects/p/updates?window=1&update=u&cursor=c", snapshotOnly},
		{"/api/projects/p/updates?window=1&update=", installedWait},
		{"/api/projects/p/updates?window=1&update=u&cursor=", installedWait},
		{"/api/projects/p/updates?window=1&limit=20&update=u", installedWait},
		{"/api/projects/p/updates?window=1&limit=21", installedWait},
		{"/api/projects/p/updates?limit=20&window=1", installedWait},
		{"/api/projects/p/updates?window=1&cursor=c&update=u", installedWait},
		{"/api/projects/a%2Fb/updates", installedWait},
		{"/api/issue-records/i/context", snapshotOnly},
		{"/api/issue-records/i/context?commentsCursor=-&activitiesCursor=abc", snapshotOnly},
		{"/api/issue-records?projection=list&releaseId=r", snapshotOnly},
		{"/api/issue-records/groups?releaseId=r&groupBy=team", snapshotOnly},
		{"/api/issue-records?releaseId=r&includeStatusHistory=true", snapshotOnly},
		{"/api/issue-records/i?releaseId=r", installedWait},
		{"/api/issue-records?releaseId=r&first=1", installedWait},
		{"/api/issue-records?projection=list&includeStatusHistory=true", snapshotOnly},
		{"/api/issue-records/groups?includeStatusHistory=true&groupBy=team", snapshotOnly},
		{"/api/issue-records/i?includeStatusHistory=true", installedWait},
		{"/api/issue-records?includeStatusHistory=true&first=1", installedWait},
		{"/api/issue-records/i/related", snapshotOnly},
		{"/api/issue-records/i/similar?limit=5", snapshotOnly},
		{"/api/issue-records/i/similar?limit=6", installedWait},
		{"/api/issue-records/batch/similar?limit=5", installedWait},
		{"/api/issue-records/x%2Fy/similar?limit=5", installedWait},
		{"/api/issue-records/i/related?limit=1", installedWait},
		{"/api/issue-records/i/context?commentsCursor=-", installedWait},
		{"/api/issue-records/i/context?activitiesCursor=-&commentsCursor=-", installedWait},
		{"/api/issue-records/i/context?commentsCursor=&activitiesCursor=-", installedWait},
		{"/api/issue-records/x%2Fy/context", installedWait},
		{"/api/issue-records/%E9%A1%B9/context", installedWait},
		{search + "&limit=40", snapshotOnly},
		{search + "&filter=" + date + "&limit=40&types=issue", installedWait},
		{strings.Replace(search, "some+words", "%E6%90%9C+*%7E", 1) + "&limit=40", snapshotOnly},
		{strings.Replace(search, "some+words", "%41", 1) + "&limit=40", installedWait},
		{strings.Replace(search, "some+words", "%09words", 1) + "&limit=40", installedWait},
		{strings.Replace(search, "some+words", "word%C2%A0", 1) + "&limit=40", installedWait},
		{strings.Replace(search, "some+words", "some%20words", 1) + "&limit=40", installedWait},
		{strings.Replace(filtered, "team", "unknown", 1), installedWait},
		{strings.Replace(filtered, "team", "project", 1), installedWait},
		{strings.Replace(filtered, "team", "statusType", 1), installedWait},
		{strings.ReplaceAll(search+"&filter="+date+"&limit=40", "createdAt", "updatedAt"), installedWait},
		{strings.Replace(search+"&filter="+date+"&limit=40", "gte", "after", 1), installedWait},
		{strings.Replace(search, "some+words", "%FF", 1) + "&limit=40", installedWait},
		{strings.Replace(search, "some+words", "%EF%BB%BFwords", 1) + "&limit=40", installedWait},
		{strings.Replace(filtered, "%22is%22", "%22invalid%22", 1), installedWait},
		{strings.Replace(filtered, "%22values%22", "%22other%22", 1), installedWait},
		{strings.Replace(filtered, "%22t%22", "%22%74%22", 1), installedWait},
		{strings.Replace(filtered, "%22t%22", "false", 1), installedWait},
		{strings.Replace(filtered, "%22t%22", "", 1), installedWait},
		{strings.Replace(search, "some+words", "+words", 1) + "&limit=40", installedWait},
		{strings.Replace(search, "some+words", "word+", 1) + "&limit=40", installedWait},
		{strings.Replace(filtered, "%22field%22", "%22other%22", 1), installedWait},
		{filtered + "&types=document", installedWait},
		{filtered + "&cursor=NDA&types=issue", installedWait},
		{search + "&limit=40&cursor=NDA", snapshotOnly},
		{search + "&limit=40&types=document", snapshotOnly},
		{search + "&limit=40&cursor=NDA&types=issue", snapshotOnly},
		{search + "&filter=&limit=40", installedWait},
		{filtered, installedWait},
		{search + "&limit=40&types=issue&cursor=NDA", installedWait},
		{search + "&limit=40&cursor=", installedWait},
		{search + "&limit=40&filter=x", installedWait},
		{search + "&limit=40&types=issue,project", installedWait},
		{search + "&limit=40&limit=40", installedWait},
		{search + "&limit=20", installedWait},
		{search + "&limit=40&releaseId=r", installedWait},
		{"/api/search/semantic?q=term&limit=40", installedWait},
	} {
		req := httptest.NewRequestWithContext(session, http.MethodGet, tc.path, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cookie"})
		check(req, "workspace", installedWait)
		req.Header.Set("X-Workspace-Key", "workspace")
		check(req, "workspace", tc.mode)
		release()
		check(req, "workspace", installedWait)
		check(req.WithContext(context.WithValue(session, peerReadProbe{}, true)), "workspace", tc.mode)
		check(req.WithContext(context.WithValue(session, issueReadRetryKey{}, issueReadRetry{workspaceID: "one"})), "workspace", tc.mode)
		if strings.HasPrefix(req.URL.Path, "/api/pulse/") || strings.HasPrefix(req.URL.Path, "/api/documents/") || req.URL.Path == "/api/initiatives/panel-initiative/history" || strings.HasPrefix(req.URL.Path, "/api/coding/sessions/") {
			check(req.WithContext(context.WithValue(session, issueReadRetryKey{}, issueReadRetry{workspaceID: "one", anchorRetry: true})), "workspace", installedWait)
		}
		release = holdRouteRefresh(t, svc, "workspace")
		check(req.WithContext(context.WithValue(session, apiKeyContextKey{}, selected)), "workspace", installedWait)
		check(req.WithContext(context.WithValue(session, authUserContextKey{}, domain.User{ID: "viewer", Active: true, App: true})), "workspace", installedWait)
	}
	stream := inbox.Clone(session)
	stream.URL.Path = "/api/realtime/events"
	const paged = "workspace=workspace&issues=paged"
	const confirmed = paged + "&workspaceId=first"
	const summary = paged + "&sync=2&workspaceId=first"
	for _, query := range []string{
		paged, confirmed, confirmed + "&since=0", confirmed + "&since=8",
		"workspace=workspace", "workspace=other&issues=paged", paged + "&since=1", paged + "&sync=2", paged + "&issues=paged",
		paged + "&workspaceId=", paged + "&since=7&workspaceId=first", summary,
		summary + "&surface=other", summary + "&authzEpoch=old%3A1", summary + "&since=01", summary + "&sync=2",
		confirmed + "&workspaceId=first", confirmed + "&since=7&since=7", confirmed + "&since=", confirmed + "&since=-1",
		confirmed + "&since=evt_7%7Enode", confirmed + "&since=9223372036854775808", confirmed + "&since=7&other=1",
		confirmed + "&surface=projects-page", confirmed + "&authzEpoch=1", confirmed + "&",
	} {
		stream.URL.RawQuery = query
		want := query == paged || query == confirmed || query == summary || query == confirmed+"&since=0" || query == confirmed+"&since=8"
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
