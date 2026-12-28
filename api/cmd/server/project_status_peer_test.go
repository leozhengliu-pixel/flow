package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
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

func TestProjectUpdatesDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("updates-")+"@example.test", "member", p.data.Teams[0].ID)
	const project = "updates-project"
	body := strings.Repeat("window", 50000)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.updates", project, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Updates", TeamIDs: []string{p.data.Teams[0].ID}}, domain.Project{ID: "private-project", Name: "Private", TeamIDs: []string{p.private}})
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		now := time.Now().UTC()
		for i := range 21 {
			update := domain.ProjectUpdate{ID: fmt.Sprintf("update-%02d", i), ProjectID: project, Body: "Progress", User: data.Viewer, CreatedAt: now.Add(-time.Duration(i) * time.Hour)}
			if i == 0 {
				update.Body = body
			}
			data.ProjectUpdates[project] = append(data.ProjectUpdates[project], update)
		}
		data.ProjectUpdates["private-project"] = []domain.ProjectUpdate{{ID: "private-update", ProjectID: "private-project", Body: "Restricted", User: data.Viewer, CreatedAt: now}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := holdBrowserPeer(t, p)
	const path = "/api/projects/" + project + "/updates"
	checkBrowserPeerPage(t, p, handler, member, path, "update-20", "private-update")
	const window = path + "?window=1&limit=20"
	first := decodeRecorder[scaleUpdatePage](t, checkBrowserPeerPage(t, p, handler, member, window, "update-00", "update-20", "private-update"), 200)
	if !first.Details["update-00"] || !first.HasMore || first.NextCursor == "" || first.Total != 21 || len(first.Items) != 20 {
		t.Fatal("missing project window continuation or detail")
	}
	checkBrowserPeerPage(t, p, handler, member, window+"&cursor="+first.NextCursor, "update-20", "update-00", "private-update")
	const detail = path + "?window=1&update=update-00"
	var reconstructed []byte
	for page, next := 0, detail; ; page++ {
		if page > 12 {
			t.Fatal("fragment continuation did not end")
		}
		part := decodeRecorder[struct {
			Data, Revision, AuthzEpoch, NextCursor string
			Offset                                 int
			HasMore                                bool
		}](t, checkBrowserPeerPage(t, p, handler, member, next, "base64-json"), 200)
		if part.Offset != len(reconstructed) || part.AuthzEpoch != first.AuthzEpoch || part.Revision != first.Revision {
			t.Fatal("fragment authority or offset changed")
		}
		chunk, err := base64.StdEncoding.DecodeString(part.Data)
		if err != nil {
			t.Fatal(err)
		}
		reconstructed = append(reconstructed, chunk...)
		if !part.HasMore {
			break
		}
		if part.NextCursor == "" {
			t.Fatal("missing fragment cursor")
		}
		next = detail + "&cursor=" + part.NextCursor
	}
	var update domain.ProjectUpdate
	if err := json.Unmarshal(reconstructed, &update); err != nil || update.ID != "update-00" || update.Body != body {
		t.Fatalf("incomplete update: %v", err)
	}
	if w := browserPeerGET(t, p, handler, member, "/api/projects/private-project/updates"); w.Code != 403 || strings.Contains(w.Body.String(), "private-update") {
		t.Fatalf("private project updates: %d", w.Code)
	}
	revokeBrowserPeerRead(t, p, member, user, "/api/projects/{id}/updates", path, p.peer.listProjectUpdates, "update-00")
}

func TestProjectHistoryDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	team := p.data.Teams[0].ID
	admin, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Admin", idgen.New("history-")+"@example.test", "admin", team)
	member, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("history-")+"@example.test", "member", team)
	const project = "history-project"
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.history", project, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: project, Name: "History", TeamIDs: []string{team}}, domain.Project{ID: "history-private", Name: "Private", TeamIDs: []string{p.private}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{project, "history-private"} {
		if err := p.repository.AppendAuditEntries(t.Context(), p.data.Workspace.ID, domain.AuditLogEntry{ID: idgen.New("audit-"), Actor: p.data.Viewer, Action: "updated", ResourceType: "project", ResourceID: id, Metadata: map[string]any{"title": "Activity " + id}, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	handler := holdBrowserPeer(t, p)
	const path = "/api/projects/" + project + "/history?limit=200"
	checkBrowserPeerPage(t, p, handler, admin, path, "Activity "+project, "history-private")
	checkBrowserPeerPage(t, p, handler, member, path, `"total":0`, "Activity", "history-private")
	if w := browserPeerGET(t, p, handler, admin, "/api/projects/history-private/history?limit=200"); w.Code != 403 || strings.Contains(w.Body.String(), "history-private") {
		t.Fatalf("private project history: %d", w.Code)
	}
	revokeBrowserPeerRead(t, p, admin, user, "/api/projects/{id}/history", path, p.peer.projectHistory, "Activity")
}

func TestCodingStatusDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	p.peer.initCoding(appconfig.CodingConfig{Enabled: true, Provider: appconfig.CodingProviderFake})
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("status-")+"@example.test", "member", p.data.Teams[0].ID)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.status", "", nil, func(data *domain.Bootstrap) error {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags[coding.FeatureFlag] = true
		data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: "status-connection", Provider: domain.CodeHostGitLab, Status: "connected"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := holdBrowserPeer(t, p)
	const path = "/api/coding/status"
	admin := checkBrowserPeerPage(t, p, handler, p.admin, path, `"enabled":true`, "status-connection")
	status := decodeRecorder[struct {
		Preflight []any
		CodeHosts []struct {
			CodeHost  string
			Connected bool
		}
	}](t, admin, 200)
	connected := false
	for _, host := range status.CodeHosts {
		if host.CodeHost == domain.CodeHostGitLab {
			connected = host.Connected
		}
	}
	if !connected || len(status.Preflight) == 0 {
		t.Fatal("missing current connection or admin preflight")
	}
	checkBrowserPeerPage(t, p, handler, member, path, `"preflight":[]`, "status-connection")
	revokeBrowserPeerRead(t, p, member, user, path, path, p.peer.getCodingStatus, "preflight")
}

// Calling authenticate with no snapshot routing mux selects the base
// installed authorization path for exactly the same URL and handler.
func TestBrowserPeerIdleStatements(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	p.peer.initCoding(appconfig.CodingConfig{})
	p.peer.coding.config.Enabled = true
	key := p.data.Workspace.URLKey
	project := authRequest[domain.Project](t, p.admin, "POST", p.host.URL+"/api/projects", map[string]any{"name": "Orchard", "teamIds": []string{p.data.Teams[0].ID}}, key, 201)
	issue := authRequest[domain.Issue](t, p.admin, "POST", p.host.URL+"/api/issue-records", map[string]string{"title": "Orchard", "teamId": p.data.Teams[0].ID}, key, 201)
	seedPulseView(t, p, p.data.Viewer)
	seedInitiativePanel(t, p, p.data.Viewer)
	seedAdminPanels(t, p)
	seedDocumentPanels(t, p, p.data.Viewer.ID)
	if err := p.peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	session := peerTaskSession(t, p.repository, peerCodingTask(key, codingAnchorAgentChat, p.data.Viewer.ID))
	snapshot := panelSnapshot(t, p.scalePlatformFixture, p.data.Viewer.ID)
	newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/issue-records", p.peer.listIssueRecords)
	mux.HandleFunc("GET /api/issue-records/{id}/context", p.peer.getIssueRecordContext)
	mux.HandleFunc("GET /api/issue-records/{id}/related", p.peer.getIssueRecordRelated)
	mux.HandleFunc("GET /api/search/semantic", p.peer.semanticSearch)
	mux.HandleFunc("GET /api/projects/{id}/history", p.peer.projectHistory)
	mux.HandleFunc("GET /api/documents/{id}/comments", p.peer.listDocumentComments)
	mux.HandleFunc("GET /api/documents/{id}/history", p.peer.documentContentHistory)
	mux.HandleFunc("GET /api/documents/{id}/history/{revisionId}", p.peer.scaleRevision)
	mux.HandleFunc("GET /api/initiatives/{id}/history", p.peer.initiativeHistory)
	mux.HandleFunc("GET /api/pulse/subscriptions/{type}/{id}", p.peer.getPulseSubscription)
	mux.HandleFunc("GET /api/pulse/subscriptions/initiative/{id}/project-updates", p.peer.getInitiativeProjectUpdatesSubscription)
	mux.HandleFunc("GET /api/documents/{id}/permissions", p.peer.listDocumentPermissions)
	mux.HandleFunc("GET /api/initiatives/{id}", p.peer.getInitiativeRecord)
	mux.HandleFunc("GET /api/pulse/feed", p.peer.getPulseFeed)
	mux.HandleFunc("GET /api/initiatives/{id}/updates", p.peer.listInitiativeUpdates)
	mux.HandleFunc("GET /api/teams/{id}/settings", p.peer.getTeamSettings)
	mux.HandleFunc("GET /api/teams/{id}/recurring-issues", p.peer.listTeamRecurringIssues)
	mux.HandleFunc("GET /api/webhooks", p.peer.listWebhooks)
	mux.HandleFunc("GET /api/webhooks/{id}/deliveries", p.peer.listWebhookDeliveries)
	mux.HandleFunc("GET /api/workspace/audit-log", p.peer.listAuditLog)
	mux.HandleFunc("GET /api/integrations", p.peer.listIntegrations)
	mux.HandleFunc("GET /api/push-subscriptions", p.peer.listPushSubscriptions)
	mux.HandleFunc("GET /api/resource-windows/trash", p.peer.scaleTrash)
	mux.HandleFunc("GET /api/application-installations", p.peer.listApplicationInstallations)
	mux.HandleFunc("GET /api/coding/sessions/{id}/artifacts", p.peer.listCodingSessionArtifacts)
	mux.HandleFunc("GET /api/projects/{id}/updates", p.peer.listProjectUpdates)
	mux.HandleFunc("GET /api/coding/settings", p.peer.getCodingSettings)
	mux.HandleFunc("GET /api/coding/models", p.peer.listCodingModels)
	mux.HandleFunc("GET /api/coding/environments", p.peer.listCodingEnvironments)
	mux.HandleFunc("GET /api/agent/sessions", p.peer.listAgentSessions)
	mux.HandleFunc("GET /api/reviews", p.peer.listReviews)
	mux.HandleFunc("GET /api/loop-templates", p.peer.listLoopTemplates)
	mux.HandleFunc("GET /api/coding/usage", p.peer.getCodingUsage)
	mux.HandleFunc("GET /api/workspace/ai-credits", p.peer.getAIUsageCredits)
	mux.HandleFunc("GET /api/account/connections", p.peer.listPersonalConnections)
	mux.HandleFunc("GET /api/account/identities", p.peer.listAccountIdentities)
	mux.HandleFunc("GET /api/account/sessions", p.peer.listAccountSessions)
	mux.HandleFunc("GET /api/account/passkeys", p.peer.listPasskeys)
	mux.HandleFunc("GET /api/account/signing-key", p.peer.getCommitSigningKey)
	mux.HandleFunc("GET /api/account/data-exports", p.peer.listPersonalDataExports)
	mux.HandleFunc("GET /api/coding/environments/{id}/snapshots", p.peer.listCodingSnapshots)
	mux.HandleFunc("GET /api/coding/snapshots/{id}/logs", p.peer.getCodingSnapshotLogs)
	mux.HandleFunc("GET /api/coding/environments/{id}", p.peer.getCodingEnvironment)
	mux.HandleFunc("GET /api/resource-preferences", p.peer.resourcePreferences)
	mux.HandleFunc("GET /api/coding/status", p.peer.getCodingStatus)
	base := p.peer.authenticate(mux)
	routed := p.peer.withColdMetadataRouteMux(mux, base)
	const page = "/api/issue-records?projection=list&q=Orchard&limit=2"
	const history = page + "&includeStatusHistory=true"
	count := func(handler http.Handler, path string) int64 {
		var statements atomic.Int64
		observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := store.WithSQLStatementObserver(r.Context(), func(string) { statements.Add(1) })
			handler.ServeHTTP(w, r.WithContext(ctx))
		})
		if w := browserPeerGET(t, p, observe, p.admin, path); w.Code != 200 {
			t.Fatalf("%s: status %d", path, w.Code)
		} else if path == history && (!strings.Contains(w.Body.String(), issue.ID) || !strings.Contains(w.Body.String(), "statusIntervals")) {
			t.Fatal("expected status history for the issue on the page")
		}
		return statements.Load()
	}
	count(base, page)
	for _, path := range []string{
		"/api/documents/panel-doc/comments",
		"/api/documents/panel-doc/permissions",
		historyList + "?projection=summary&limit=200", historyList + "?limit=200", historyList + "/panel-revision",
		initiativeActivity, pulseChoice, pulseProjects, pulseDraftPage(), pulseSaved,
		"/api/pulse/feed?view=following&limit=30", "/api/pulse/feed?view=popular&limit=30",
		"/api/initiatives/panel-initiative",
		"/api/pulse/feed?view=all&limit=30",
		"/api/pulse/feed?view=created&limit=30",
		"/api/initiatives/panel-initiative/updates",
		"/api/initiatives/panel-initiative/updates?window=1&limit=20",
		"/api/teams/" + p.data.Teams[0].ID + "/settings",
		"/api/teams/" + p.data.Teams[0].ID + "/recurring-issues",
		"/api/webhooks",
		"/api/webhooks/panel-hook/deliveries",
		"/api/webhooks/panel-hook/deliveries?status=failed",
		"/api/workspace/audit-log",
		"/api/integrations",
		"/api/push-subscriptions",
		"/api/resource-windows/trash?collection=trash&limit=50",
		"/api/application-installations",
		"/api/coding/sessions/" + session.ID + "/artifacts",
		history,
		"/api/issue-records/" + issue.ID + "/context", "/api/issue-records/" + issue.ID + "/related",
		"/api/search/semantic?q=Orchard&sort=relevance&includeArchived=true&limit=40",
		"/api/projects/" + project.ID + "/history?limit=200", "/api/projects/" + project.ID + "/updates",
		"/api/coding/settings",
		"/api/coding/models",
		"/api/coding/environments",
		"/api/coding/environments?archived=true",
		"/api/agent/sessions",
		"/api/reviews",
		"/api/reviews?cursor=50",
		"/api/reviews?cursor=50.1",
		"/api/loop-templates",
		"/api/coding/usage",
		"/api/coding/usage?since=2025-01-01T00%3A00%3A00Z",
		"/api/workspace/ai-credits",
		"/api/account/connections",
		"/api/account/identities",
		"/api/account/sessions",
		"/api/account/passkeys",
		"/api/account/signing-key",
		"/api/account/data-exports",
		"/api/coding/environments/" + snapshot.EnvironmentID + "/snapshots",
		"/api/coding/snapshots/" + snapshot.ID + "/logs",
		"/api/coding/environments/" + snapshot.EnvironmentID,
		"/api/resource-preferences",
		"/api/projects/" + project.ID + "/updates?window=1&limit=20", "/api/coding/status",
	} {
		installed := base
		if strings.HasPrefix(path, "/api/webhooks") || strings.HasPrefix(path, "/api/teams/") && strings.HasSuffix(path, "/settings") {
			// Keep the settings membership supplied by the mux on both paths.
			installed = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				q.Set("extra", "1")
				r.URL.RawQuery = q.Encode()
				routed.ServeHTTP(w, r)
			})
		}
		if path == "/api/resource-preferences" || path == "/api/integrations" || path == "/api/push-subscriptions" {
			// The baseline has no routing mux to supply the legacy read scope.
			installed = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx, scope := store.WithColdScope(r.Context(), "GET "+path)
				defer scope.Close()
				base.ServeHTTP(w, r.WithContext(ctx))
			})
		}
		count(installed, path)
		count(routed, path)
		want, got := count(installed, path), count(routed, path)
		t.Logf("%s: installed %d, browser %d statements", path, want, got)
		if path == history && want != count(base, page)+1 {
			t.Error("history should add only the transition query")
		}
		if want == 0 || got != want {
			t.Errorf("%s idle SQL count changed", path)
		}
	}
}

func TestCodingStatusRetriesPinnedConnection(t *testing.T) {
	p := newBrowserPeer(t)
	p.peer.initCoding(appconfig.CodingConfig{Enabled: true, Provider: appconfig.CodingProviderFake})
	ws := p.data.Workspace.URLKey
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.connection", "", nil, func(data *domain.Bootstrap) error {
		data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: "status-connection", Provider: domain.CodeHostGitLab, Status: "connected"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	holdBrowserPeer(t, p)
	const path = "/api/coding/status"
	mux := http.NewServeMux()
	attempts := 0
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(issueReadSnapshotKey{}) == nil {
			t.Fatal("expected a pinned request")
		}
		attempts++
		if attempts == 1 {
			repo := p.peer.store
			release, err := repo.HoldMetadataWorkForTesting(repo.MetadataWorkLimitForTesting() - repo.MetadataWorkUsedForTesting())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
		}
		p.peer.getCodingStatus(w, r)
	})
	handler := p.peer.waitForContendedReads(p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)))
	w := browserPeerGET(t, p, handler, p.admin, path)
	status := decodeRecorder[struct {
		CodeHosts []struct {
			CodeHost  string
			Connected bool
		}
	}](t, w, 200)
	for _, host := range status.CodeHosts {
		if host.CodeHost == domain.CodeHostGitLab && host.Connected && attempts == 2 {
			return
		}
	}
	t.Fatalf("expected a connected host after one retry, got %d attempts", attempts)
}
