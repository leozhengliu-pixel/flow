package main

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// A mode describes workspace authorization and the handler together. An
// exact-stamp policy or page reused inside a SQL transaction still counts
// as snapshotOnly. installedOrSnapshot needs a whole-response coverage proof.
type routeReadMode uint8

const (
	installedWait routeReadMode = iota
	snapshotOnly
	installedOrSnapshot
)

type routeReadRule struct {
	probe  bool // Try installed freshness, then recheck snapshot eligibility before waiting.
	cookie bool
	early  bool // Charge the HTTP rate limit before opening the snapshot.
	mode   routeReadMode
	reason string
	waitIf func(*server, *http.Request) string
}

func waitForInstall(reason string) routeReadRule {
	return routeReadRule{mode: installedWait, reason: reason}
}

type peerReadProbe struct{}

func (s *server) peerSnapshot(r *http.Request, workspace string) bool {
	ctx, v := r.Context(), &s.workspaceVersions
	restart := writeRestartFrom(r)
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.loading[workspace] != nil || ctx.Value(peerReadProbe{}) != nil || ctx.Value(issueReadRetryKey{}) != nil ||
		r.URL.Path == "/api/sync/changes" && ctx.Value(checkpointReadAttemptKey{}) != nil ||
		ctx.Value(searchCheckpointAttemptKey{}) != nil || ctx.Value(realtimeSessionKey{}) != nil || restart != nil && restart.count > 0
}

func (s *server) readMode(r *http.Request, workspace string) routeReadRule {
	post := r.Method == http.MethodPost && slices.Contains([]string{"/api/issue-records/visibility", "/api/recent", "/api/realtime/presence"}, r.URL.Path)
	if r.Method != http.MethodGet && !post || workspace == "" || s.coordinator == nil || !s.store.BoundedMetadataEnabled() || !s.store.RecordJournalReady() {
		return waitForInstall("outside coordinated workspace reads with a ready journal")
	}
	mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if mux == nil {
		return waitForInstall("no matched workspace route")
	}
	_, pattern := mux.Handler(r)
	switch pattern {
	case "GET /api/coding/sessions/{id}/artifacts",
		"GET /api/pulse/feed", "GET /api/pulse/unread", "GET /api/pulse/subscriptions/{type}/{id}",
		"GET /api/pulse/subscriptions/initiative/{id}/project-updates", "GET /api/initiatives/{id}", "GET /api/initiatives/{id}/updates", "GET /api/initiatives/{id}/history",
		"GET /api/documents/{id}/comments", "GET /api/documents/{id}/permissions",
		"GET /api/documents/{id}/history", "GET /api/documents/{id}/history/{revisionId}":
		if retry, _ := r.Context().Value(issueReadRetryKey{}).(issueReadRetry); retry.anchorRetry {
			return waitForInstall("the final browser attempt requires an installed source")
		}
	case "GET /api/realtime/events", "GET /api/issue-records/bootstrap", "POST /api/recent", "POST /api/realtime/presence":
		return routeReadRule{mode: installedWait, probe: true, reason: "check session admission before waiting"}
	}
	rule, registered := routeReadModes[pattern]
	if !registered {
		return waitForInstall("cold or unknown route without a snapshot contract")
	}
	if pattern == "GET /api/account/settings" && inferredAccountWorkspace(r) {
		// The account selection already supplies the workspace identity.
		rule = routeReadRule{mode: snapshotOnly}
	}
	if pattern == "GET /api/sync/changes" {
		args := r.URL.Query()
		if args.Get("surface") == "resource-window" {
			rule = windowChangesSnapshot
		} else if args.Get("surface") == "local-store" && args.Get("mode") == "issues" {
			rule = localIssueChangesSnapshot
		}
	}
	if (pattern == "GET /api/issue-records" || pattern == "GET /api/issue-records/groups") &&
		r.URL.RawPath == "" && r.Header.Get("X-Workspace-Key") == workspace {
		if q := r.URL.Query(); (q.Get("includeStatusHistory") == "true" || q.Get("releaseId") != "") && !connectionRequested(r) {
			rule = routeReadRule{mode: snapshotOnly, cookie: true, early: true}
		}
	}
	if (rule.early || rule.cookie) && !s.peerSnapshot(r, workspace) {
		return routeReadRule{mode: installedWait, probe: true, reason: "no workspace refresh in progress"}
	}
	// Application grants still consult the installed team directory. Do
	// not mix those grants with a newer SQL policy on a lagging replica.
	if rule.mode != installedWait {
		key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
		user := authUser(r)
		if _, run := agentRunFrom(r.Context()); rule.early && run || key.Actor == "app" || user.App || strings.HasPrefix(user.ID, "app_") {
			return waitForInstall("run and application grants require installed workspace authorization")
		}
	}
	if pattern == "GET /api/agent-tasks" || pattern == "GET /api/agent-tasks/{id}" || pattern == "GET /api/coding/sessions" || pattern == "GET /api/coding/sessions/{id}" {
		retry, _ := r.Context().Value(issueReadRetryKey{}).(issueReadRetry)
		q := r.URL.Query()
		if retry.anchorRetry || q.Get("releaseId") != "" || q.Get("resourceType") == "document" || q.Get("resourceType") == "project" && pattern != "GET /api/agent-tasks" {
			return waitForInstall("additional anchor metadata requires installation")
		}
		if q.Get("resourceType") == "project" {
			rule = projectTaskSnapshot
		}
	}
	if rule.cookie && (s.authDisabled || !(&writeAdmission{rule: personalPointWrite}).bindCredential(r)) {
		return waitForInstall("personal snapshots require a browser session")
	}
	if pattern == "GET /api/issue-records/{id}/suggestions" && (!s.pointRoute(r) || r.URL.Path == "/api/issue-records/batch/suggestions") {
		return waitResources
	}
	if pattern == "GET /api/issue-records/{id}/similar" && r.URL.Path == "/api/issue-records/batch/similar" {
		return waitResources
	}
	if pattern == "GET /api/sync/manifest" {
		issues := "surface=local-store&mode=issues&workspaceId=" + r.URL.Query().Get("workspaceId")
		forms := []string{"", "surface=projects-page", "surface=initiatives-page", "surface=resource-window", "surface=local-store", issues, issues + "&counts=1", issues + "&counts=1&onStale=reset"}
		if r.Header.Get("X-Workspace-Key") != workspace || !slices.Contains(forms, r.URL.RawQuery) || !s.store.HasWorkspace(workspace) {
			return waitEvents
		}
	}
	if pattern == "GET /api/account/settings" && !s.store.SmallRecordWritesEnabled() {
		return waitAccount
	}
	if rule.waitIf != nil {
		if reason := rule.waitIf(s, r); reason != "" {
			return waitForInstall(reason)
		}
	}
	return rule
}

var browserResourceID = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// URLSearchParams leaves * literal and encodes ~.
var browserQueryEscapes = strings.NewReplacer("%2A", "*", "~", "%7E")

func browserPeerSnapshot(query string) routeReadRule {
	form := regexp.MustCompile(query)
	return routeReadRule{mode: snapshotOnly, cookie: true, early: true, waitIf: func(_ *server, r *http.Request) string {
		_, pattern := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux).Handler(r)
		if key := r.Header.Get("X-Workspace-Key"); key == "" || workspaceKey(r) != key || !browserPeerQuery(r, pattern, form) {
			return waitResources.reason
		}
		return ""
	}}
}

func browserPeerQuery(r *http.Request, pattern string, form *regexp.Regexp) bool {
	parts, ok := scaleEscapedRouteParts(r, strings.TrimPrefix(pattern, "GET "))
	if !ok || r.URL.RawPath != "" || r.URL.ForceQuery {
		return false
	}
	for i, segment := range strings.Split(strings.TrimPrefix(pattern, "GET /"), "/") {
		if segment == "{type}" && (i >= len(parts) || !validPulseSubscriptionType(parts[i])) {
			return false
		}
		if (segment == "{id}" || segment == "{revisionId}") && (i >= len(parts) || !browserResourceID.MatchString(parts[i])) {
			return false
		}
	}
	if pattern == "GET /api/pulse/feed" && strings.Contains(r.URL.RawQuery, "&filter=") {
		raw := r.URL.Query().Get("filter")
		config, err := parsePulseFilterConfig(raw, "")
		if err != nil || len(config.Filters) == 0 || !strings.Contains(r.URL.RawQuery, "&filter="+browserQueryEscapes.Replace(url.QueryEscape(raw))+"&") {
			return false
		}
	}
	if pattern != "GET /api/search/semantic" {
		return form.MatchString(r.URL.RawQuery)
	}
	first, rest, _ := strings.Cut(r.URL.RawQuery, "&")
	text, err := url.QueryUnescape(strings.TrimPrefix(first, "q="))
	return err == nil && text != "" && strings.Trim(strings.TrimSpace(strings.ToValidUTF8(text, "")), "\ufeff") == text &&
		first == "q="+browserQueryEscapes.Replace(url.QueryEscape(text)) && form.MatchString(rest)
}

func notificationStateWaitReason(_ *server, r *http.Request) string {
	if r.URL.RawQuery != "" || r.Header.Get("X-Workspace-Key") != workspaceKey(r) {
		return waitSettings.reason
	}
	return ""
}

func issueReadWaitReason(_ *server, r *http.Request) string {
	if !boundedIssueAuthorizationRequest(r) {
		return "issue authorization needs a workspace projection"
	}
	args := r.URL.Query()
	if args.Get("releaseId") != "" || args.Get("includeStatusHistory") == "true" {
		return "release and status history require additional metadata"
	}
	return ""
}

func directoryWaitReason(s *server, _ *http.Request) string {
	if s.authDisabled {
		return "development directories read the installed workspace without an authenticated viewer"
	}
	return ""
}

func projectDetailWaitReason(s *server, r *http.Request) string {
	if s.authDisabled || !projectDetailRequest(r) {
		return "only authenticated project details share the authorization snapshot"
	}
	return ""
}

func projectProgressWaitReason(s *server, r *http.Request) string {
	if s.authDisabled || !projectProgressHistoryRead(r) {
		return "only authenticated project progress reads share the authorization snapshot"
	}
	return ""
}

func searchWaitReason(s *server, r *http.Request) string {
	if s.authDisabled {
		return "the default search viewer comes from the installed workspace"
	}
	args := r.URL.Query()
	if args.Get("releaseId") != "" && strings.TrimSpace(args.Get("q")) == "" && searchTypes(args.Get("types"))["issue"] {
		return "recent issue filtering needs release membership outside the policy snapshot"
	}
	return ""
}

func projectListWaitReason(s *server, r *http.Request) string {
	if s.authDisabled || r.URL.Path != "/api/projects" || connectionRequested(r) {
		return "only authenticated project record pages use the directory snapshot"
	}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		return "team-restricted credentials need their own directory projection"
	}
	return ""
}

var (
	projectTaskSnapshot = browserPeerSnapshot(`^resourceType=project&resourceId=[A-Za-z0-9_.-]+$`)

	earlyIssue      = routeReadRule{mode: snapshotOnly, waitIf: issueReadWaitReason, early: true}
	earlyDirectory  = routeReadRule{mode: snapshotOnly, waitIf: directoryWaitReason, early: true}
	issueSnapshot   = routeReadRule{mode: snapshotOnly, waitIf: issueReadWaitReason}
	projectSnapshot = routeReadRule{mode: snapshotOnly, waitIf: projectListWaitReason}

	syncSnapshot             = routeReadRule{mode: snapshotOnly}
	documentListSnapshotRule = routeReadRule{mode: snapshotOnly, waitIf: documentListWaitReason}
	directorySnapshotRule    = routeReadRule{mode: snapshotOnly, waitIf: directoryWaitReason}
	waitBootstrap            = waitForInstall("R6: bootstrap needs revision coverage and a matching cursor")
	waitEvents               = waitForInstall("live and sync handlers recheck access across deliveries")
	waitResources            = waitForInstall("resource handlers own reads independently of workspace authorization")
	waitSettings             = waitForInstall("workspace authorization or handler still depends on installed policy")
	waitAccount              = waitForInstall("account routes can carry an optional workspace")
	waitPublic               = waitForInstall("normally bypasses workspace authorization, keep its checks if entered")
)

// Keep the hot GET inventory explicit. A newly registered route must make
// its own choice even when it shares a URL prefix with a snapshot reader.
var routeReadModes = map[string]routeReadRule{
	"GET /api/issue-records":              issueSnapshot,
	"GET /api/issue-records/groups":       issueSnapshot,
	"GET /api/issue-records/{id}":         issueSnapshot,
	"GET /api/issue-records/{id}/history": issueSnapshot,

	"GET /api/projects": projectSnapshot,

	"GET /api/sync/changes": syncSnapshot,

	"GET /api/documents": documentListSnapshotRule,

	"GET /api/initiatives":     directorySnapshotRule,
	"GET /api/issue-labels":    directorySnapshotRule,
	"GET /api/labels":          directorySnapshotRule,
	"GET /api/teams":           directorySnapshotRule,
	"GET /api/users":           directorySnapshotRule,
	"GET /api/workflow-states": directorySnapshotRule,

	"GET /api/search": {mode: snapshotOnly, waitIf: searchWaitReason},

	"GET /api/bootstrap":               waitBootstrap,
	"GET /api/issue-records/bootstrap": waitBootstrap,

	"GET /api/events":            waitEvents,
	"GET /api/live":              waitEvents,
	"GET /api/realtime/changes":  waitEvents,
	"GET /api/realtime/events":   waitEvents,
	"GET /api/realtime/presence": waitEvents,
	"GET /api/realtime/socket":   waitEvents,
	"GET /api/sync/manifest":     {mode: snapshotOnly, cookie: true, early: true},
	"GET /api/sync/records":      browserPeerSnapshot(`^surface=local-store&mode=issues&workspaceId=[A-Za-z0-9_.-]+&kind=issues&authzEpoch=[A-Za-z0-9_.-]+(%3A[0-9]+)?&revision=[0-9]+%3A[0-9]+&onStale=reset&limit=100(&cursor=[A-Za-z0-9_-]+)?$`),

	"GET /api/attachments":                           waitResources,
	"GET /api/attachments/{id}":                      waitResources,
	"GET /api/comments":                              waitResources,
	"GET /api/document-templates":                    waitResources,
	"GET /api/documents/{id}":                        {mode: snapshotOnly, waitIf: documentDetailWaitReason},
	"GET /api/documents/{id}/access":                 waitResources,
	"GET /api/documents/{id}/comments":               browserPeerSnapshot(`^$`),
	"GET /api/documents/{id}/drafts":                 waitResources,
	"GET /api/documents/{id}/history":                browserPeerSnapshot(`^(projection=summary&)?limit=200$`),
	"GET /api/documents/{id}/history/{revisionId}":   browserPeerSnapshot(`^$`),
	"GET /api/documents/{id}/permissions":            browserPeerSnapshot(`^$`),
	"GET /api/documents/{id}/subscribers":            waitResources,
	"GET /api/drafts":                                {mode: snapshotOnly, cookie: true},
	"GET /api/initiatives/{id}":                      browserPeerSnapshot(`^$`),
	"GET /api/initiatives/{id}/history":              browserPeerSnapshot(`^limit=200$`),
	"GET /api/initiatives/{id}/relations":            waitResources,
	"GET /api/initiatives/{id}/updates":              browserPeerSnapshot(`^(window=1&(limit=20|update=[A-Za-z0-9_.-]+)(&cursor=[A-Za-z0-9_-]+)?)?$`),
	"GET /api/initiatives/{id}/updates/diff-preview": waitResources,
	"GET /api/issue-labels/{id}":                     waitResources,
	"POST /api/issue-records/visibility":             earlyIssue,
	"GET /api/issue-records/project-summary":         earlyIssue,
	"GET /api/issue-records/search-ids":              waitResources,
	"GET /api/issue-records/{id}/comment-actions":    browserPeerSnapshot(`^$`),
	"GET /api/issue-records/{id}/context":            browserPeerSnapshot(`^(commentsCursor=[A-Za-z0-9_-]+&activitiesCursor=[A-Za-z0-9_-]+)?$`),
	"GET /api/issue-records/{id}/permissions":        waitResources,
	"GET /api/issue-records/{id}/related":            browserPeerSnapshot(`^$`),
	"GET /api/issue-records/{id}/similar":            browserPeerSnapshot(`^limit=5$`),
	"GET /api/issue-records/{id}/suggestions":        browserPeerSnapshot(`^$`),
	"GET /api/issue-suggestions":                     waitResources,
	"GET /api/issues":                                waitResources,
	"GET /api/issues/{id}/comment-actions":           waitResources,
	"GET /api/issues/{id}/permissions":               waitResources,
	"GET /api/issues/{id}/suggestions":               waitResources,
	"GET /api/project-milestones":                    waitResources,
	"GET /api/project-templates":                     waitResources,
	"GET /api/projects/{id}":                         {mode: snapshotOnly, early: true, waitIf: projectDetailWaitReason},
	"GET /api/projects/{id}/history":                 browserPeerSnapshot(`^limit=200$`),
	"GET /api/projects/{id}/progress-history":        {mode: snapshotOnly, waitIf: projectProgressWaitReason},
	"GET /api/projects/{id}/relations":               waitResources,
	"GET /api/projects/{id}/updates":                 browserPeerSnapshot(`^(window=1&(limit=20|update=[A-Za-z0-9_.-]+)(&cursor=[A-Za-z0-9_-]+)?)?$`),
	"GET /api/projects/{id}/updates/diff-preview":    waitResources,

	"GET /api/agent-tasks":                                             earlyDirectory,
	"GET /api/agent-tasks/{id}":                                        browserPeerSnapshot(`^after=([0-9]{20})?$`),
	"GET /api/agent/sessions":                                          browserPeerSnapshot(`^(cursor=[A-Za-z0-9_-]*)?$`),
	"GET /api/agent/sessions/{id}":                                     browserPeerSnapshot(`^$`),
	"GET /api/agent/status":                                            earlyDirectory,
	"GET /api/api-keys":                                                earlyDirectory,
	"GET /api/application-installations":                               browserPeerSnapshot(`^$`),
	"GET /api/application-policies":                                    waitSettings,
	"GET /api/application-policies/{id}/authorization":                 waitSettings,
	"GET /api/coding/environments":                                     browserPeerSnapshot(`^(archived=true)?$`),
	"GET /api/coding/environments/{id}":                                browserPeerSnapshot(`^$`),
	"GET /api/coding/environments/{id}/snapshots":                      browserPeerSnapshot(`^$`),
	"GET /api/coding/models":                                           browserPeerSnapshot(`^$`),
	"GET /api/coding/repositories":                                     waitSettings,
	"GET /api/coding/sessions":                                         earlyDirectory,
	"GET /api/coding/sessions/{id}":                                    earlyDirectory,
	"GET /api/coding/sessions/{id}/artifacts":                          browserPeerSnapshot(`^$`),
	"GET /api/coding/sessions/{id}/artifacts/{artifactId}/content":     waitSettings,
	"GET /api/coding/sessions/{id}/diff":                               waitSettings,
	"GET /api/coding/sessions/{id}/sandboxes/{sandboxId}/logs":         waitSettings,
	"GET /api/coding/settings":                                         browserPeerSnapshot(`^$`),
	"GET /api/coding/snapshots/{id}/logs":                              browserPeerSnapshot(`^$`),
	"GET /api/coding/status":                                           browserPeerSnapshot(`^$`),
	"GET /api/coding/usage":                                            browserPeerSnapshot(`^(since=[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}%3A[0-9]{2}%3A[0-9]{2}(\.[0-9]{3})?Z)?$`),
	"GET /api/files/sign":                                              waitSettings,
	"GET /api/integrations":                                            browserPeerSnapshot(`^$`),
	"GET /api/push-subscriptions":                                      browserPeerSnapshot(`^$`),
	"GET /api/integrations/github-app":                                 waitSettings,
	"GET /api/integrations/github-app/available-installations":         waitSettings,
	"GET /api/integrations/link-preview":                               waitSettings,
	"GET /api/integrations/{provider}/{id}/chat/message-action":        waitPublic,
	"GET /api/integrations/{provider}/{id}/chat/message-action/config": waitPublic,
	"GET /api/link-icon":                                               waitSettings,
	"GET /api/loop-config":                                             waitSettings,
	"GET /api/loop-templates":                                          browserPeerSnapshot(`^$`),
	"GET /api/notification-preferences":                                waitSettings,
	"GET /api/notifications":                                           {mode: snapshotOnly, cookie: true},
	"GET /api/notifications/state":                                     {mode: snapshotOnly, cookie: true, early: true, waitIf: notificationStateWaitReason},
	"GET /api/oauth-applications":                                      waitSettings,
	"GET /api/oauth-applications/{id}":                                 waitSettings,
	"GET /api/oauth-applications/{id}/webhook":                         waitSettings,
	"GET /api/oauth/installation":                                      waitSettings,
	"GET /api/oauth/installation-teams":                                waitSettings,
	"GET /api/pulse/capabilities":                                      {mode: snapshotOnly, cookie: true, early: true},
	"GET /api/pulse/feed":                                              browserPeerSnapshot(`^view=((all|created|following|popular)(&viewId=[A-Za-z0-9_.-]+)?(&filter=%7B[^&]+%7D)?(&cursor=[A-Za-z0-9_-]+)?&limit=30|(following|popular)&limit=(60|90|100)|all(&viewId=[A-Za-z0-9_.-]+|&filter=%7B[^&]+%7D)?&limit=100)$`),
	"GET /api/pulse/subscriptions/initiative/{id}/project-updates":     browserPeerSnapshot(`^$`),
	"GET /api/pulse/subscriptions/{type}/{id}":                         browserPeerSnapshot(`^$`),
	"GET /api/pulse/summaries/{id}":                                    waitSettings,
	"GET /api/pulse/summaries/{id}/audio":                              waitSettings,
	"GET /api/pulse/unread":                                            {mode: snapshotOnly, cookie: true, early: true},
	"GET /api/resource-windows/members":                                browserPeerSnapshot(`^collection=(users|members|teamMembers|invitations|departedMembers)&limit=50(&cursor=[A-Za-z0-9_-]+)?$`),
	"GET /api/resource-windows/trash":                                  browserPeerSnapshot(`^collection=trash&limit=50(&cursor=[A-Za-z0-9_-]+)?$`),
	"GET /api/reviews":                                                 browserPeerSnapshot(`^(cursor=-?[0-9]+(\.[1-9][0-9]*)?)?$`),
	"GET /api/reviews/import":                                          waitSettings,
	"GET /api/scim/tokens":                                             waitSettings,
	"GET /api/search/filter-suggestions":                               waitSettings,
	"GET /api/search/semantic":                                         browserPeerSnapshot(`^sort=(relevance|createdAt|updatedAt|title)&includeArchived=(true|false)&limit=40(&cursor=[A-Za-z0-9_-]+)?(&types=(issue|project|initiative|document|customer|release|view|member))?$`),
	"GET /api/teams/{id}":                                              waitSettings,
	"GET /api/teams/{id}/default-favorites":                            waitSettings,
	"GET /api/teams/{id}/labels":                                       waitSettings,
	"GET /api/teams/{id}/members":                                      waitSettings,
	"GET /api/teams/{id}/recurring-issues":                             browserPeerSnapshot(`^$`),
	"GET /api/teams/{id}/resources":                                    waitSettings,
	"GET /api/teams/{id}/settings":                                     browserPeerSnapshot(`^$`),
	"GET /api/viewer":                                                  earlyDirectory,
	"GET /api/webhooks":                                                browserPeerSnapshot(`^$`),
	"GET /api/webhooks/{id}":                                           waitSettings,
	"GET /api/webhooks/{id}/deliveries":                                browserPeerSnapshot(`^(status=failed)?$`),
	"GET /api/webhooks/{id}/failures":                                  waitSettings,
	"GET /api/workflow-runs":                                           waitSettings,
	"GET /api/workspace/ai-credits":                                    browserPeerSnapshot(`^$`),
	"GET /api/workspace/audit-log":                                     browserPeerSnapshot(`^$`),
	"GET /api/workspace/audit-log-stream":                              waitSettings,
	"GET /api/workspace/audit-log/types":                               waitSettings,
	"GET /api/workspace/audit-log/verify":                              waitSettings,
	"GET /api/workspace/loop-settings":                                 waitSettings,
	"GET /api/workspace/preferences":                                   browserPeerSnapshot(`^$`),
	"GET /api/workspaces/{workspaceKey}/access-status":                 earlyDirectory,
	"GET /api/workspaces/{workspaceKey}/invite-link":                   waitSettings,
	"GET /uploads/{name}":                                              waitSettings,

	"GET /api/account/bootstrap":                             waitAccount,
	"GET /api/account/connections":                           browserPeerSnapshot(`^$`),
	"GET /api/account/data-exports":                          browserPeerSnapshot(`^$`),
	"GET /api/account/data-exports/{id}/download":            waitAccount,
	"GET /api/account/identities":                            browserPeerSnapshot(`^$`),
	"GET /api/account/identities/link/enterprise/{id}/start": waitAccount,
	"GET /api/account/identities/link/{provider}/start":      waitAccount,
	"GET /api/account/passkeys":                              browserPeerSnapshot(`^$`),
	"GET /api/account/sessions":                              browserPeerSnapshot(`^$`),
	"GET /api/account/settings":                              browserPeerSnapshot(`^$`),
	"GET /api/account/signing-key":                           browserPeerSnapshot(`^$`),

	"GET /.well-known/oauth-app-manifest.schema.json":               waitPublic,
	"GET /.well-known/oauth-authorization-server":                   waitPublic,
	"GET /.well-known/oauth-protected-resource":                     waitPublic,
	"GET /.well-known/oauth-protected-resource/mcp":                 waitPublic,
	"GET /.well-known/oauth-protected-resource/mcp/readonly":        waitPublic,
	"GET /api/auth/enterprise/{id}/start":                           waitPublic,
	"GET /api/auth/providers":                                       waitPublic,
	"GET /api/auth/saml/start":                                      waitPublic,
	"GET /api/auth/session":                                         waitPublic,
	"GET /api/auth/{provider}/start":                                waitPublic,
	"GET /api/connector-oauth/client-metadata":                      waitPublic,
	"GET /api/email/unsubscribe":                                    waitPublic,
	"GET /api/files/signed/{name}":                                  waitPublic,
	"GET /api/health":                                               waitPublic,
	"GET /api/integrations/{provider}/chat/identity/oauth/callback": waitPublic,
	"GET /api/shared/issues/{token}":                                waitPublic,
	"GET /api/shared/views/{token}":                                 waitPublic,
	"GET /internal/agent-runtime/runs/{id}/changes":                 waitPublic,
	"GET /internal/agent-runtime/runs/{id}/elicitations":            waitPublic,
	"GET /internal/agent-runtime/runs/{id}/state":                   waitPublic,
	"GET /internal/coding-runtime/bootstrap":                        waitPublic,
	"GET /internal/coding-runtime/git/{path...}":                    waitPublic,
	"GET /internal/coding-runtime/harness-state":                    waitPublic,
	"GET /internal/coding-runtime/inbox":                            waitPublic,
	"GET /internal/coding-runtime/mcp/{server}":                     waitPublic,
	"GET /internal/coding-runtime/setup-secrets":                    waitPublic,
	"GET /internal/coding-runtime/snapshots/{id}/archive":           waitPublic,
	"GET /internal/llm-proxy/openai/v1/models":                      waitPublic,
	"GET /internal/llm-proxy/opensource/v1/models":                  waitPublic,
	"GET /scim/v2/{workspace}/ResourceTypes":                        waitPublic,
	"GET /scim/v2/{workspace}/ResourceTypes/{id}":                   waitPublic,
	"GET /scim/v2/{workspace}/Schemas":                              waitPublic,
	"GET /scim/v2/{workspace}/Schemas/{id}":                         waitPublic,
	"GET /scim/v2/{workspace}/ServiceProviderConfig":                waitPublic,
}

var windowChangesSnapshot = browserPeerSnapshot(`^surface=resource-window&after=[0-9]+&settings=1$`)
var localIssueChangesSnapshot = browserPeerSnapshot(`^surface=local-store&mode=issues&workspaceId=[A-Za-z0-9_.-]+&after=[0-9]+&authzEpoch=[A-Za-z0-9_.-]+(%3A[0-9]+)?$`)

func documentListWaitReason(s *server, r *http.Request) string {
	if s.authDisabled || r.URL.Path != "/api/documents" {
		return "only authenticated document lists share the authorization snapshot"
	}
	return ""
}

func documentDetailWaitReason(s *server, r *http.Request) string {
	if s.authDisabled || !documentPointRead(r) {
		return "only authenticated document detail reads share the authorization snapshot"
	}
	return ""
}
