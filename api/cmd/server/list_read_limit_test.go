package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
)

func listReadRequest(path, session string) *http.Request {
	r := httptest.NewRequest("GET", path, nil)
	if session != "" {
		ctx := context.WithValue(r.Context(), authUserContextKey{}, domain.User{ID: "same-user"})
		r = r.WithContext(context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{sessionToken: session}))
	}
	return r
}

func listReadResponse(s *server, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	if !s.allowList(w, r, workspaceKey(r), s.countAPIList(r)) {
		return w
	}
	s.limitAuthenticatedAPI(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })).ServeHTTP(w, r)
	return w
}

// The default session signals at the same thresholds used for opt-in refusal.
func TestListReadDefaultSessionWindow(t *testing.T) {
	l := newAPIRateLimiter(defaultAPIRateLimitConfig(), nil)
	now := time.Unix(6000, 0)
	l.now = func() time.Time { return now }
	s := &server{apiRateLimiter: l}
	logs := captureServerLogs(t)
	for tab := range 10 {
		if listReadResponse(s, listReadRequest("/api/issue-records/groups?aggregate=insightCountsV1", "browser")).Code != 200 {
			t.Fatal("aggregate refused")
		}
		for _, walk := range []struct{ pages, rows int }{{40, 500}, {200, 100}} {
			for page := range walk.pages {
				r := listReadRequest(fmt.Sprintf("/api/issue-records?limit=%d&cursor=%d", walk.rows, page), "browser")
				if got := listReadResponse(s, r).Code; got != 200 {
					t.Fatalf("tab %d page %d: %d", tab, page, got)
				}
			}
		}
		if listReadResponse(s, listReadRequest("/api/issue-records/groups", "browser")).Code != 200 {
			t.Fatal("group read refused")
		}
	}
	if strings.Contains(logs.String(), "list read signal") {
		t.Fatal("ordinary navigation signalled")
	}
	const used = 10 * (40*501 + 202*101)
	for i := 0; i < (4200000-used)/501; i++ {
		if got := listReadResponse(s, listReadRequest("/api/issue-records?limit=500", "browser")).Code; got != 200 {
			t.Fatalf("early refusal at %d", i)
		}
	}
	if got := listReadResponse(s, listReadRequest("/api/issue-records?limit=500", "browser")).Code; got != 200 || strings.Count(logs.String(), "list read signal") != 2 {
		t.Fatalf("default status %d, logs %s", got, logs.String())
	}
	l.lists.Refuse = true
	if got := listReadResponse(s, listReadRequest("/api/issue-records?limit=500", "browser")).Code; got != 429 {
		t.Fatalf("opt-in refusal status = %d", got)
	}
}

func (b *scriptedBuckets) CountList(_ context.Context, keys []string, _ int64, _ time.Time, _ time.Duration) ([]int64, error) {
	return make([]int64, 2*len(keys)), nil
}

type listProbe struct {
	*memoryTokenBuckets
	rows []int64
}

func (b *listProbe) CountList(ctx context.Context, keys []string, rows int64, now time.Time, window time.Duration) ([]int64, error) {
	b.rows = append(b.rows, rows)
	return b.memoryTokenBuckets.CountList(ctx, keys, rows, now, window)
}

func TestListReadRouteCharges(t *testing.T) {
	b := &listProbe{memoryTokenBuckets: newMemoryTokenBuckets()}
	s := &server{apiRateLimiter: newAPIRateLimiter(defaultAPIRateLimitConfig(), b)}
	for _, path := range strings.Fields("bootstrap account/bootstrap issue-records/bootstrap realtime/events realtime/socket realtime/presence realtime/changes sync/changes sync/manifest notifications/state notifications?limit=1 viewer issue-records/i?limit=500 documents/d projects/p reviews/x events/x") {
		listReadResponse(s, listReadRequest("/api/"+path, "s"))
	}
	for _, method := range []string{"HEAD", "POST", "PATCH", "DELETE", "PUT"} {
		r := listReadRequest("/api/issues?limit=50", "s")
		r.Method = method
		listReadResponse(s, r)
	}
	if len(b.rows) != 0 {
		t.Fatalf("non-list charges %v", b.rows)
	}
	cases := map[string]int64{
		"issue-records?limit=500": 500, "issue-records?first=90": 90, "events?limit=501": 500, "notifications?limit=1&cursor=more": 1,
		"users?last=250": 100, "teams": 50, "projects?connection=1": 50, "workspace/audit-log?limit=1": 100, "documents?limit=1": 100, "search?limit=4&first=1": 4, "reviews?limit=45": 45,
		"sync/records?limit=99": 99, "issue-records/groups": 100, "drafts": 100, "issue-records/search-ids?limit=20000": 20000, "projects/{id}/history?limit=200": 200,
		"issue-records/{id}/related?limit=2": 100, "issue-records/{id}/similar?limit=5": 5, "loops/{id}/runs/{runId}/events": 100,
	}
	for _, group := range []struct {
		paths, query string
		want         int64
	}{
		{"teams users workflow-states issue-labels cycles project-milestones initiatives comments attachments customers customer-requests customer-needs projects documents releases webhooks workspace/audit-log", "first=250", 100},
		{"issue-records projects notifications issue-records/search-ids projects/{id}/progress-history resource-windows/members resource-windows/trash sync/records pulse/feed", "limit=99", 99},
		{"projects/{id}/updates initiatives/{id}/updates", "limit=99", 100},
		{"projects/{id}/history initiatives/{id}/history documents/{id}/history", "limit=101", 101},
		{"issues projects/{id}/relations initiatives/{id}/relations documents/{id}/drafts releases/{id}/notes releases/{id}/history agent/activities ai/conversations reviews coding/repositories", "limit=101", 100},
		{"dashboards posts feed meetings search search/semantic", "limit=101", 30},
		{"webhooks/{id}/deliveries coding/environments/{id}/snapshots workflows workflow-runs imports exports migrations", "limit=101", 50},
		{"loops/{id}/runs webhooks/{id}/failures integrations/{provider}/chat/chats", "limit=1", 50},
		{"issue-records/{id}/related issue-records/{id}/history issue-records/{id}/context issue-records/groups drafts agent/sessions loops/{id}/runs/{runId}/events agent-tasks agent-tasks/{id} coding/sessions", "limit=1", 100},
		{"auth/providers account/code-host-accounts account/connections account/data-exports account/identities account/passkeys account/sessions api-keys application-installations application-policies identity-providers scim/tokens oauth/authorized-applications oauth-applications oauth-applications/{id}/failures oauth-applications/{id}/installs oauth-applications/{id}/sync-groups workspace/agent-feedback workspace/audit-log/types workspaces/{workspaceKey}/deleted-teams", "limit=1", 100},
		{"notification-deliveries push-subscriptions customer-taxonomy teams/{id}/default-favorites teams/{id}/email-intake-addresses teams/{id}/labels teams/{id}/members teams/{id}/recurring-issues teams/{id}/resources teams/{id}/states teams/{id}/templates teams/{id}/triage-responsibilities teams/{id}/triage-rules", "limit=1", 100},
		{"labels issue-templates issues/{id}/comment-actions issues/{id}/permissions issues/{id}/suggestions issue-records/{id}/comment-actions issue-records/{id}/permissions issue-records/{id}/suggestions issue-suggestions search/filter-suggestions project-templates document-templates documents/{id}/comments documents/{id}/permissions documents/{id}/subscribers", "limit=1", 100},
		{"agent/skills coding/environments coding/models coding/sessions/{id}/artifacts loop-templates loops loops/{id}/versions release-pipelines integrations integrations/{provider}/chat/initiatives/{initiativeId}/bindings integrations/{provider}/chat/projects/{projectId}/groups provider/links provider/remote/projects provider/remote/projects/{projectId}/statuses integrations/provider/available-installations", "limit=1", 100},
	} {
		for _, path := range strings.Fields(group.paths) {
			cases[path+"?"+group.query] = group.want
		}
	}
	for path, want := range cases {
		mux := http.NewServeMux()
		pattern, _, _ := strings.Cut(path, "?")
		mux.HandleFunc("GET /api/"+pattern, func(http.ResponseWriter, *http.Request) {})
		r := listReadRequest("/api/"+strings.NewReplacer("{id}", "1", "{runId}", "2", "{projectId}", "3", "{initiativeId}", "4", "{provider}", "provider", "{workspaceKey}", "team").Replace(path), "s")
		ctx := context.WithValue(r.Context(), coldAuthorizationMuxKey{}, mux)
		ctx = context.WithValue(ctx, readRateRetryKey{r.URL}, &issueReadRetry{})
		ctx = context.WithValue(ctx, readRateChargedKey{}, true)
		b.rows = nil
		for range 2 {
			listReadResponse(s, r.WithContext(ctx))
		}
		if len(b.rows) != 1 || b.rows[0] != want {
			t.Errorf("%s charges = %v want [%d]", path, b.rows, want)
		}
	}
}

func TestListReadRedisWindow(t *testing.T) {
	redis := miniredis.RunT(t)
	now := time.Unix(6005, 0)
	replica := func() *server {
		c, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "list-reads"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		s := &server{coordinator: c}
		l := s.apiRateLimits()
		l.now = func() time.Time { return now }
		l.lists.Refuse = true
		l.lists.Signal, l.lists.Refusal, l.lists.WindowSeconds = 202, 303, 60
		return s
	}
	a, b := replica(), replica()
	logs := captureServerLogs(t)
	get := func(s *server, session string, want int) *httptest.ResponseRecorder {
		w := listReadResponse(s, listReadRequest("/api/issue-records?limit=100&q=private-query", session))
		if w.Code != want {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
		return w
	}
	get(a, "one", 200)
	if strings.Contains(logs.String(), "list read signal") {
		t.Fatal("early signal")
	}
	get(b, "one", 200)
	get(a, "one", 200)
	w := get(b, "one", 429)
	if w.Header().Get("Retry-After") != "55" || w.Header().Get("X-RateLimit-List-Limit") != "303" || w.Header().Get("X-RateLimit-List-Remaining") != "0" || w.Header().Get("X-RateLimit-List-Reset") != "6060000" || !strings.Contains(w.Body.String(), "RATELIMITED") {
		t.Fatalf("refusal %v %s", w.Header(), w.Body)
	}
	for i := range 25 {
		get(a, "other"+strconv.Itoa(i), 200)
	}
	if raw := logs.String(); strings.Count(raw, "list read signal") != 2 || strings.Contains(raw, "private-query") || strings.Contains(raw, "192.0.2.1") {
		t.Fatalf("signals %s", raw)
	}
	now = now.Add(55 * time.Second)
	get(b, "one", 200)
	get(a, "one", 200)
	if strings.Count(logs.String(), "list read signal") != 4 {
		t.Fatal("missing next window signals")
	}
	get(a, "one", 200)
	redis.SetError("busy")
	get(b, "one", 200)
}

func TestListReadCredentialAndAddress(t *testing.T) {
	l := newAPIRateLimiter(defaultAPIRateLimitConfig(), nil)
	l.now = func() time.Time { return time.Unix(6000, 0) }
	l.lists.Refuse = true
	l.lists.Signal, l.lists.Refusal = 100, 101
	s := &server{apiRateLimiter: l}
	logs := captureServerLogs(t)
	for _, key := range []domain.APIKey{{ID: "a"}, {ID: "b"}, {ID: "c", OAuthClientID: "shared"}, {ID: "d", OAuthClientID: "shared"}} {
		for _, want := range []int{200, 429} {
			r := listReadRequest("/api/issue-records?limit=500", "s")
			r = r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, key))
			if got := listReadResponse(s, r).Code; got != want {
				t.Fatalf("%s status %d want %d", key.ID, got, want)
			}
		}
	}
	for _, want := range []int{200, 429} {
		if got := listReadResponse(s, listReadRequest("/api/auth/providers", "")).Code; got != want {
			t.Fatalf("address status %d want %d", got, want)
		}
	}
	l.lists.Refuse = false
	for range 4 {
		if listReadResponse(s, listReadRequest("/api/teams?first=100", "viewer")).Code != 200 {
			t.Fatal("signal-only refusal")
		}
	}
	if got := strings.Count(logs.String(), "list read signal"); got != 7 {
		t.Fatalf("signals %d want 7", got)
	}
}

func TestListReadWorkspaceAudit(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	l := newAPIRateLimiter(defaultAPIRateLimitConfig(), nil)
	l.lists.Refuse = true
	l.lists.Signal, l.lists.Refusal = 101, 202
	l.now = func() time.Time { return time.Unix(6000, 0) }
	s := &server{store: f.repository, apiRateLimiter: l, auditLogIP: auditIPOff}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	for _, want := range []int{200, 200, 429} {
		w := serveWorkspaceReadRetry(s, mux, scaleSmallReadRequest(f, "/api/projects?limit=100&q=private-query"))
		if w.Code != want {
			t.Fatalf("status %d want %d", w.Code, want)
		}
	}
	b := s.backgroundWork()
	waitForCondition(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.running == 0 })
	subjects := map[string]int{}
	for _, e := range auditLogOf(t, f.repository, f.data.Workspace.URLKey) {
		if e.ResourceType != "list_read" || e.Action != "signal" {
			continue
		}
		raw, _ := json.Marshal(e)
		if strings.Contains(string(raw), "private-query") || strings.Contains(string(raw), "192.0.2.1") || fmt.Sprint(e.Metadata["pages"]) != "1" || fmt.Sprint(e.Metadata["rows"]) != "100" {
			t.Fatalf("unexpected signal fields")
		}
		subjects[fmt.Sprint(e.Metadata["subject"])]++
	}
	if len(subjects) != 2 || subjects["session"] != 1 || subjects["address"] != 1 {
		t.Fatalf("subjects %v", subjects)
	}
}

func TestListReadServiceCredentials(t *testing.T) {
	probe := &listProbe{memoryTokenBuckets: newMemoryTokenBuckets()}
	limiter := newAPIRateLimiter(defaultAPIRateLimitConfig(), probe)
	f := newSCIMFixture(t)
	s := &server{store: f.repository, apiRateLimiter: limiter}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /scim/v2/{workspace}/Users", s.scimUsers)
	mux.HandleFunc("GET /scim/v2/{workspace}/Groups", s.scimGroups)
	mux.HandleFunc("POST /scim/v2/{workspace}/Users/.search", s.scimSearch)
	f.handler = mux
	f.call(t, "GET", "/scim/v2/test-workspace/Users?count=250", nil, 200)
	f.call(t, "GET", "/scim/v2/test-workspace/Groups?count=10", nil, 200)
	f.call(t, "POST", "/scim/v2/test-workspace/Users/.search", map[string]any{"count": 10}, 200)
	handler, repo, _ := newReleaseCITestServer(t)
	pipeline := requestJSON[domain.ReleasePipeline](t, handler, http.MethodPost, "/api/release-pipelines", map[string]any{"name": "Pages", "type": "continuous"}, http.StatusCreated)
	key := requestJSON[releasePipelineAccessKey](t, handler, http.MethodPost, "/api/release-pipelines/"+pipeline.ID+"/access-key", nil, http.StatusCreated)
	ci := &server{store: repo, apiRateLimiter: limiter}
	releaseCICall[any](t, http.HandlerFunc(ci.releaseCIRecentReleases), "GET", "/api/release-ci/releases?limit=17", key.Secret, nil, 200)
	if fmt.Sprint(probe.rows) != "[100 10 17]" {
		t.Fatalf("charges %v", probe.rows)
	}
}

func TestListReadReviewShapes(t *testing.T) {
	for _, tc := range []struct {
		pattern, url string
		rows         int
	}{
		{"coding/repositories", "coding/repositories", 100},
		{"coding/repositories", "coding/repositories?codeHost=" + domain.CodeHostGitLab, 50},
		{"coding/repositories", "coding/repositories?limit=11", 11},
		{"oauth/installation-teams", "oauth/installation-teams?workspace=test", 100},
		{"sync/records", "sync/records?surface=local-store&kind=issues&authzEpoch=1", 50},
		{"projects/{id}/updates", "projects/p/updates?window=1&update=u", 0},
		{"initiatives/{id}/updates", "initiatives/i/updates?window=1&update=u", 0},
		{"projects/{id}/updates", "projects/p/updates?limit=1", 100},
		{"initiatives/{id}/updates", "initiatives/i/updates", 100},
		{"projects/{id}/updates", "projects/p/updates?window=1&limit=20", 20},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/"+tc.pattern, func(http.ResponseWriter, *http.Request) {})
		r := listReadRequest("/api/"+tc.url, "session")
		if got := listReadRows(r.WithContext(context.WithValue(r.Context(), coldAuthorizationMuxKey{}, mux))); got != tc.rows {
			t.Errorf("%s charge %d want %d", tc.url, got, tc.rows)
		}
	}
}
