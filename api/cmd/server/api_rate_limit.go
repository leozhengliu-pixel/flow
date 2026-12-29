package main

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// API rate limiting follows the reference app's published model: a leaky bucket per
// credential subject that refills at limit/period, a request budget and a
// complexity budget, X-RateLimit-* headers on every limited response and a
// RATELIMITED error when a budget is exhausted. First-party browser sessions
// are exempt unless FLOW_API_RATE_LIMIT_SESSION_REQUESTS is set.

type apiRateCategory string

const (
	apiRateAPIKey          apiRateCategory = "apiKey"
	apiRateOAuth           apiRateCategory = "oauth"
	apiRateUnauthenticated apiRateCategory = "unauthenticated"
	apiRateSession         apiRateCategory = "session"
	// Agent run tokens (agent_run_tokens.go) spend two budgets on /mcp: their run's and their workspace's, so a
	// runaway run is stopped early and one workspace cannot use the whole sidecar's share of the API.
	apiRateAgentRun       apiRateCategory = "agentRun"
	apiRateAgentWorkspace apiRateCategory = "agentWorkspace"
)

type apiRateBudget struct {
	Requests   int
	Complexity int
}

type apiRateLimitConfig struct {
	Disabled      bool
	Period        time.Duration
	MaxComplexity int
	Budgets       map[apiRateCategory]apiRateBudget
	// AgentWorkspaceRequests overrides the agentWorkspace request budget per workspace URL key
	// (FLOW_API_RATE_LIMIT_AGENT_WORKSPACE_OVERRIDES="acme=100000,trial=2000").
	AgentWorkspaceRequests map[string]int
}

// tokenBucketBackend is satisfied by the in-memory limiter and by the Redis
// coordinator, which shares buckets between API instances.
type tokenBucketBackend interface {
	CountList(context.Context, []string, int64, time.Time, time.Duration) ([]int64, error)
	TakeTokens(ctx context.Context, key string, capacity float64, period time.Duration, cost float64, now time.Time) (bool, float64, error)
}

type apiRateLimiter struct {
	listWarning atomic.Int64
	lists       appconfig.ListReadLimits
	config      apiRateLimitConfig
	backend     tokenBucketBackend
	now         func() time.Time
}

func defaultAPIRateLimitConfig() apiRateLimitConfig {
	return apiRateLimitConfig{
		Period:        time.Hour,
		MaxComplexity: 10_000,
		Budgets: map[apiRateCategory]apiRateBudget{
			apiRateAPIKey:          {Requests: 2_500, Complexity: 3_000_000},
			apiRateOAuth:           {Requests: 5_000, Complexity: 2_000_000},
			apiRateUnauthenticated: {Requests: 600, Complexity: 100_000},
			apiRateSession:         {},
			// A chat run makes about 9 /mcp requests (5.5 tool calls, initialize and tools/list) and is capped at 24
			// model turns of at most ~9 parallel calls, so 1,200 per hour stops only a runaway run.
			apiRateAgentRun: {Requests: 1_200},
			// About 0.65 requests/s per active run (eval mean); a workspace holds at most 4-8 runs at a time, so
			// 36,000 per hour (10/s sustained, refilled continuously) is twice the steady load of 8 busy runs.
			apiRateAgentWorkspace: {Requests: 36_000},
		},
	}
}

func apiRateLimitConfigFromEnv() apiRateLimitConfig {
	config := defaultAPIRateLimitConfig()
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_API_RATE_LIMIT"))) {
	case "off", "false", "disabled", "0":
		config.Disabled = true
	}
	read := func(name string, fallback int) int {
		value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
		if err != nil || value < 0 {
			return fallback
		}
		return value
	}
	config.MaxComplexity = read("FLOW_API_MAX_COMPLEXITY", config.MaxComplexity)
	for category, prefix := range map[apiRateCategory]string{apiRateAPIKey: "API_KEY", apiRateOAuth: "OAUTH", apiRateUnauthenticated: "UNAUTHENTICATED", apiRateSession: "SESSION", apiRateAgentRun: "AGENT_RUN", apiRateAgentWorkspace: "AGENT_WORKSPACE"} {
		budget := config.Budgets[category]
		budget.Requests = read("FLOW_API_RATE_LIMIT_"+prefix+"_REQUESTS", budget.Requests)
		budget.Complexity = read("FLOW_API_RATE_LIMIT_"+prefix+"_COMPLEXITY", budget.Complexity)
		config.Budgets[category] = budget
	}
	config.AgentWorkspaceRequests = parseAgentWorkspaceRateOverrides(os.Getenv("FLOW_API_RATE_LIMIT_AGENT_WORKSPACE_OVERRIDES"))
	return config
}

// parseAgentWorkspaceRateOverrides reads "workspace=requests" pairs separated by commas; malformed pairs are
// skipped (and logged), so a typo never removes the default limit.
func parseAgentWorkspaceRateOverrides(value string) map[string]int {
	overrides := map[string]int{}
	for _, pair := range strings.Split(value, ",") {
		if strings.TrimSpace(pair) == "" {
			continue
		}
		key, raw, found := strings.Cut(pair, "=")
		requests, err := strconv.Atoi(strings.TrimSpace(raw))
		if key = strings.TrimSpace(key); !found || key == "" || err != nil || requests < 0 {
			slog.Warn("ignoring malformed FLOW_API_RATE_LIMIT_AGENT_WORKSPACE_OVERRIDES entry", "entry", pair)
			continue
		}
		overrides[key] = requests
	}
	return overrides
}

func newAPIRateLimiter(config apiRateLimitConfig, backend tokenBucketBackend) *apiRateLimiter {
	if backend == nil {
		backend = newMemoryTokenBuckets()
	}
	if config.Period <= 0 {
		config.Period = time.Hour
	}
	return &apiRateLimiter{config: config, backend: backend, now: time.Now, lists: appconfig.ListReads()}
}

// memoryTokenBuckets is the single-instance backend. Full buckets carry no
// state, so idle entries are swept once they would have refilled.
type memoryTokenBuckets struct {
	mu        sync.Mutex
	buckets   map[string]memoryTokenBucket
	lastSweep time.Time
	listMu    sync.Mutex
	listStart time.Time
	lists     map[string][2]int64
}

type memoryTokenBucket struct {
	tokens  float64
	updated time.Time
	period  time.Duration
}

func newMemoryTokenBuckets() *memoryTokenBuckets {
	return &memoryTokenBuckets{buckets: map[string]memoryTokenBucket{}}
}

func (m *memoryTokenBuckets) CountList(_ context.Context, keys []string, rows int64, now time.Time, window time.Duration) ([]int64, error) {
	m.listMu.Lock()
	defer m.listMu.Unlock()
	if start := now.Truncate(window); start.After(m.listStart) {
		m.listStart, m.lists = start, make(map[string][2]int64)
	} else if start.Before(m.listStart) {
		return nil, nil
	}
	size := len(m.lists)
	for _, key := range keys {
		if _, ok := m.lists[key]; !ok {
			size++
		}
	}
	if size > 200_000 {
		return nil, nil
	}
	counts := make([]int64, 0, 2*len(keys))
	for _, key := range keys {
		b := m.lists[key]
		b[0], b[1] = b[0]+1, b[1]+rows
		m.lists[key] = b
		counts = append(counts, b[:]...)
	}
	return counts, nil
}

func (m *memoryTokenBuckets) TakeTokens(_ context.Context, key string, capacity float64, period time.Duration, cost float64, now time.Time) (bool, float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now.Sub(m.lastSweep) > time.Minute || len(m.buckets) > 200_000 {
		for name, bucket := range m.buckets {
			if now.Sub(bucket.updated) >= bucket.period {
				delete(m.buckets, name)
			}
		}
		m.lastSweep = now
	}
	bucket, ok := m.buckets[key]
	if !ok {
		bucket = memoryTokenBucket{tokens: capacity, updated: now}
	}
	bucket.period = period
	if elapsed := now.Sub(bucket.updated); elapsed > 0 {
		bucket.tokens = math.Min(capacity, bucket.tokens+elapsed.Seconds()*capacity/period.Seconds())
		bucket.updated = now
	}
	allowed := bucket.tokens >= cost
	if allowed {
		bucket.tokens -= cost
	}
	m.buckets[key] = bucket
	return allowed, bucket.tokens, nil
}

// apiRateSubject identifies whose budget a request spends.
type apiRateSubject struct {
	Category apiRateCategory
	Key      string
	// Budget replaces the category's budget (a per-workspace override).
	Budget *apiRateBudget
}

func (l *apiRateLimiter) budget(subject apiRateSubject) apiRateBudget {
	if subject.Budget != nil {
		return *subject.Budget
	}
	return l.config.Budgets[subject.Category]
}

// subjectForAuthenticatedRequest runs after authentication. Personal API keys
// share one budget per user; OAuth tokens per user (or app user)
// and application; sessions per user.
func subjectForAuthenticatedRequest(r *http.Request) (apiRateSubject, bool) {
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		return subjectForVerifiedKey(key, authUser(r).ID), true
	}
	if user := authUser(r).ID; user != "" {
		return apiRateSubject{Category: apiRateSession, Key: "session:" + user}, true
	}
	return apiRateSubject{}, false
}

// subjectForVerifiedKey is the budget of a credential that has been checked
// against the key store: one per user for personal keys, shared with the REST
// API, and one per user and application for OAuth tokens.
func subjectForVerifiedKey(key domain.APIKey, userID string) apiRateSubject {
	if key.OAuthClientID != "" || key.AuthorizationID != "" || key.Actor == "app" || key.GrantType != "" {
		return apiRateSubject{Category: apiRateOAuth, Key: "oauth:" + key.OAuthClientID + ":" + userID}
	}
	if userID == "" {
		userID = key.ID
	}
	return apiRateSubject{Category: apiRateAPIKey, Key: "apikey:" + userID}
}

// subjectForPublicRequest covers routes that authenticate inside the handler
// (MCP, OAuth, upload tokens, signed file links). A token's prefix proves
// nothing, so ingress never picks an authenticated budget from it: every
// request spends its address's unauthenticated budget for that route class
// (publicRateRoute). The one exception is a bearer token on /mcp, which the
// MCP handler verifies right away: it spends the verified key's budget
// (limitVerifiedKey) or, for a token it rejects, the address's MCP budget
// (limitInvalidRunToken).
func subjectForPublicRequest(r *http.Request) (apiRateSubject, bool) {
	if !publicAPIRateLimitedPath(r.URL.Path) {
		return apiRateSubject{}, false
	}
	if path := r.URL.Path; path == "/mcp" || path == "/mcp/readonly" {
		if header := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(header), "bearer ") {
			return apiRateSubject{}, false
		}
	}
	return publicAddressSubject(r), true
}

// publicAddressSubject is the unauthenticated budget of the caller address for
// the request's route class. MCP clients retry /mcp until they hold a token, so
// sharing one bucket per address let those retries exhaust the OAuth exchange
// that issues the token. Behind a proxy whose forwarded address Flow does not
// trust, every caller shares the proxy address, which made that collision
// global. Each class keeps the full unauthenticated budget and reports its own
// Retry-After; replicas share the buckets through the limiter backend.
func publicAddressSubject(r *http.Request) apiRateSubject {
	return apiRateSubject{Category: apiRateUnauthenticated, Key: "ip:" + publicRateRoute(r.URL.Path) + ":" + authClientAddress(r)}
}

func publicRateRoute(path string) string {
	switch {
	case path == "/mcp" || path == "/mcp/readonly":
		return "mcp"
	case strings.HasPrefix(path, "/oauth/") || path == "/api/oauth/token":
		return "oauth"
	case strings.HasPrefix(path, "/api/files/signed/"):
		return "signed"
	case strings.HasPrefix(path, "/api/mcp/uploads/") || strings.HasPrefix(path, "/api/files/uploads/"):
		return "upload"
	}
	return "other"
}

// Public routes that integrations call without a session. Browser sign-in
// routes keep their own per-action limits (limitAuth); inbound provider
// webhooks are never limited here.
func publicAPIRateLimitedPath(path string) bool {
	return path == "/mcp" || path == "/mcp/readonly" || strings.HasPrefix(path, "/oauth/") || path == "/api/oauth/token" || strings.HasPrefix(path, "/api/mcp/uploads/") || strings.HasPrefix(path, "/api/files/uploads/") || strings.HasPrefix(path, "/api/files/signed/")
}

// apiRequestComplexity is the REST equivalent of the reference app's query complexity:
// one point per request plus one per object a list may return (the requested
// page size, default 50). Bootstrap-style snapshots cost a fixed large amount.
func apiRequestComplexity(r *http.Request) int {
	path := r.URL.Path
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if path == "/api/issues/batch" || path == "/api/issue-records/batch" || path == "/api/issues/batch/delete" || path == "/api/issue-records/batch/delete" {
			return 100
		}
		return 1
	}
	switch path {
	case "/api/bootstrap", "/api/issue-records/bootstrap":
		return 5_000
	case "/api/search", "/api/search/semantic":
		return 100
	}
	if strings.HasPrefix(path, "/api/exports/") && strings.HasSuffix(path, "/download") {
		return 5_000
	}
	query := r.URL.Query()
	size := -1
	for _, name := range []string{"first", "last", "limit"} {
		if value, err := strconv.Atoi(query.Get(name)); err == nil && value > 0 {
			size = value
			break
		}
	}
	if size < 0 {
		if !publicConnectionPath(path) {
			return 1
		}
		size = defaultPageSize
	}
	return 1 + min(size, maxRequestedPageSize)
}

// Endpoint limits (the reference app's X-RateLimit-Endpoint-*) for expensive operations.
type apiEndpointLimit struct {
	Name     string
	Requests int
}

func apiEndpointLimitFor(r *http.Request) (apiEndpointLimit, bool) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == "/api/files":
		return apiEndpointLimit{Name: "fileUpload", Requests: 1_000}, true
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/attachments/from-url"):
		return apiEndpointLimit{Name: "attachmentFromUrl", Requests: 250}, true
	case r.Method == http.MethodPost && path == "/api/exports":
		return apiEndpointLimit{Name: "exportCreate", Requests: 30}, true
	}
	return apiEndpointLimit{}, false
}

type apiRateDecision struct {
	subject    apiRateSubject
	keyID      string
	header     http.Header
	limited    string
	retryAfter time.Duration
	status     int
	message    string
}

// check spends the request and complexity budgets of one subject and returns
// the headers to send. Backend failures fail open and are logged.
func (l *apiRateLimiter) check(ctx context.Context, r *http.Request, subject apiRateSubject) apiRateDecision {
	decision := apiRateDecision{header: http.Header{}}
	budget := l.budget(subject)
	now := l.now()
	period := l.config.Period
	take := func(name string, limit int, cost float64) (bool, float64, bool) {
		if limit <= 0 {
			return true, 0, false
		}
		allowed, remaining, err := l.backend.TakeTokens(ctx, string(subject.Category)+":"+name+":"+subject.Key, float64(limit), period, cost, now)
		if err != nil {
			slog.WarnContext(ctx, "api rate limit backend unavailable", "error", err)
			return true, 0, false
		}
		return allowed, remaining, true
	}
	reset := func(limit int, remaining float64) string {
		missing := float64(limit) - remaining
		return strconv.FormatInt(now.Add(time.Duration(missing/float64(limit)*float64(period))).UnixMilli(), 10)
	}
	retry := func(limit int, remaining, cost float64) time.Duration {
		return time.Duration(math.Max(cost-remaining, 1) / float64(limit) * float64(period))
	}
	if allowed, remaining, ok := take("requests", budget.Requests, 1); ok {
		decision.header.Set("X-RateLimit-Requests-Limit", strconv.Itoa(budget.Requests))
		decision.header.Set("X-RateLimit-Requests-Remaining", strconv.Itoa(int(math.Floor(remaining))))
		decision.header.Set("X-RateLimit-Requests-Reset", reset(budget.Requests, remaining))
		if !allowed {
			decision.limited, decision.retryAfter = "requests", retry(budget.Requests, remaining, 1)
			decision.status, decision.message = http.StatusTooManyRequests, "Rate limit exceeded: too many API requests. Retry after the X-RateLimit-Requests-Reset time."
			return decision
		}
	}
	complexity := apiRequestComplexity(r)
	decision.header.Set("X-Complexity", strconv.Itoa(complexity))
	if l.config.MaxComplexity > 0 && complexity > l.config.MaxComplexity {
		decision.status, decision.message = http.StatusBadRequest, fmt.Sprintf("Request complexity %d exceeds the maximum of %d; request fewer items per page.", complexity, l.config.MaxComplexity)
		return decision
	}
	if allowed, remaining, ok := take("complexity", budget.Complexity, float64(complexity)); ok {
		decision.header.Set("X-RateLimit-Complexity-Limit", strconv.Itoa(budget.Complexity))
		decision.header.Set("X-RateLimit-Complexity-Remaining", strconv.Itoa(int(math.Floor(remaining))))
		decision.header.Set("X-RateLimit-Complexity-Reset", reset(budget.Complexity, remaining))
		if !allowed {
			decision.limited, decision.retryAfter = "complexity", retry(budget.Complexity, remaining, float64(complexity))
			decision.status, decision.message = http.StatusTooManyRequests, "Rate limit exceeded: request complexity budget exhausted. Request fewer items per page or retry later."
			return decision
		}
	}
	if endpoint, ok := apiEndpointLimitFor(r); ok && subject.Category != apiRateSession {
		if allowed, remaining, ok := take("endpoint:"+endpoint.Name, endpoint.Requests, 1); ok {
			decision.header.Set("X-RateLimit-Endpoint-Name", endpoint.Name)
			decision.header.Set("X-RateLimit-Endpoint-Requests-Limit", strconv.Itoa(endpoint.Requests))
			decision.header.Set("X-RateLimit-Endpoint-Requests-Remaining", strconv.Itoa(int(math.Floor(remaining))))
			decision.header.Set("X-RateLimit-Endpoint-Requests-Reset", reset(endpoint.Requests, remaining))
			if !allowed {
				decision.limited, decision.retryAfter = "endpoint", retry(endpoint.Requests, remaining, 1)
				decision.status, decision.message = http.StatusTooManyRequests, "Rate limit exceeded for "+endpoint.Name+". Retry after the X-RateLimit-Endpoint-Requests-Reset time."
			}
		}
	}
	return decision
}

func (l *apiRateLimiter) exempt(subject apiRateSubject) bool {
	budget := l.budget(subject)
	return l.config.Disabled || budget.Requests <= 0 && budget.Complexity <= 0
}

func (d apiRateDecision) write(w http.ResponseWriter) bool {
	for name, values := range d.header {
		for _, value := range values {
			w.Header().Set(name, value)
		}
	}
	// Once per response, also when an agent run's request spends two budgets.
	if !strings.Contains(strings.Join(w.Header().Values("Access-Control-Expose-Headers"), ","), "X-RateLimit-Requests-Limit") {
		w.Header().Add("Access-Control-Expose-Headers", "X-RateLimit-Requests-Limit, X-RateLimit-Requests-Remaining, X-RateLimit-Requests-Reset, X-Complexity, X-RateLimit-Complexity-Limit, X-RateLimit-Complexity-Remaining, X-RateLimit-Complexity-Reset, Retry-After")
	}
	if d.status == 0 {
		return true
	}
	code := apiErrorRateLimited
	if d.status == http.StatusBadRequest {
		code = apiErrorInvalidInput
	} else {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(d.retryAfter.Seconds())))))
	}
	writeAPIError(w, d.status, code, d.message)
	return false
}

func (s *server) apiRateLimits() *apiRateLimiter {
	s.apiRateLimiterOnce.Do(func() {
		if s.apiRateLimiter == nil {
			var backend tokenBucketBackend
			if s.coordinator != nil {
				backend = s.coordinator
			}
			s.apiRateLimiter = newAPIRateLimiter(apiRateLimitConfigFromEnv(), backend)
		}
	})
	return s.apiRateLimiter
}

func apiRateLimitedRoute(path string) bool {
	return strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/uploads/") || path == "/mcp" || path == "/mcp/readonly" || strings.HasPrefix(path, "/oauth/")
}

type readRateChargedKey struct{}
type readRateRetryKey struct{ url *url.URL }

func (retry *issueReadRetry) charge(w http.ResponseWriter, r *http.Request, limiter *apiRateLimiter, subject apiRateSubject) bool {
	if outer, _ := r.Context().Value(readRateRetryKey{r.URL}).(*issueReadRetry); outer != nil && subject.Category != apiRateUnauthenticated {
		retry.rate = outer.rate
		defer func() { outer.rate = retry.rate }()
	}
	key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	if retry.rate == nil || retry.rate.subject != subject || retry.rate.keyID != key.ID {
		decision := limiter.check(r.Context(), r, subject)
		decision.subject, decision.keyID = subject, key.ID
		retry.rate = &decision
	}
	return retry.rate.write(w)
}

type listDecision struct {
	entries      []domain.AuditLogEntry
	reset, delay int64
	scim         bool
}

func (s *server) countAPIList(r *http.Request) *listDecision {
	rows := listReadRows(r)
	if rows == 0 {
		return nil
	}
	subject, _ := subjectForAuthenticatedRequest(r)
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	return s.countList(r, string(subject.Category), cmp.Or(key.ID, credential.sessionToken), rows)
}

// Count after identity resolution. Apply the decision only after workspace authorization.
func (s *server) countList(r *http.Request, kind, id string, rows int) *listDecision {
	l := s.apiRateLimits()
	if l.config.Disabled || r.Method != http.MethodGet {
		return nil
	}
	outer, _ := r.Context().Value(readRateRetryKey{r.URL}).(*issueReadRetry)
	installed, _ := r.Context().Value(installedReadKey{}).(*issueReadRetry)
	retry := cmp.Or(outer, installed, new(issueReadRetry))
	if retry.list != nil {
		return retry.list
	}
	result := &listDecision{scim: kind == "scim"}
	retry.list = result
	now, limits, window := l.now(), l.lists, time.Duration(l.lists.WindowSeconds)*time.Second
	reset := now.Truncate(window).Add(window)
	stamp := "list:" + strconv.FormatInt(reset.UnixMilli(), 10)
	subjects, keys := []string{"address"}, []string{stamp + ":address:" + strconv.FormatBool(id != "") + secretHash(authClientAddress(r))}
	if id != "" {
		subjects, keys = append(subjects, kind), append(keys, stamp+":"+kind+":"+secretHash(id))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
	counts, err := l.backend.CountList(ctx, keys, int64(rows), now, window)
	cancel()
	if err != nil || len(counts) != 2*len(keys) {
		if minute := now.Unix() / 60; l.listWarning.Swap(minute+1) != minute+1 {
			slog.Warn("list read count unavailable or at capacity")
		}
		return result
	}
	for i, subject := range subjects {
		pages, total := counts[i*2], counts[i*2+1]
		if used := pages + total; used >= limits.Signal && used-int64(rows)-1 < limits.Signal {
			slog.Warn("list read signal", "subject", subject, "pages", pages, "rows", total)
			s.telemetry.RecordListReadSignal()
			if id != "" {
				entry := newAuditEntry(authUser(r), "signal", "list_read", subject, map[string]any{"subject": subject, "pages": pages, "rows": total})
				if result.scim {
					entry.ActorType, entry.ActorID = store.AuditActorSCIM, id
				}
				result.entries = append(result.entries, entry)
			}
		}
	}
	// The last pair belongs to the credential, or to the address for anonymous reads.
	if limits.Refuse && counts[len(counts)-2]+counts[len(counts)-1] > limits.Refusal {
		result.reset, result.delay = reset.UnixMilli(), reset.Unix()-now.Unix()
	}
	return result
}

func (s *server) allowList(w http.ResponseWriter, r *http.Request, workspace string, result *listDecision) bool {
	if result == nil {
		return true
	}
	if len(result.entries) > 0 && s.store != nil && (!accountScopedPath(r) || accountWorkspacePath(r)) {
		if path, ok := strings.CutPrefix(r.URL.Path, "/api/workspaces/"); ok {
			workspace, _, _ = strings.Cut(path, "/")
		}
		details, _ := store.AuditRequestFrom(r.Context())
		entries := result.entries
		result.entries = nil
		s.queueListAudit(len(entries), func(ctx context.Context) {
			s.recordAuditWith(store.WithAuditRequest(ctx, details), workspace, s.store.AppendListAuditEntries, entries)
		})
	}
	if result.reset == 0 {
		return true
	}
	w.Header().Set("X-RateLimit-List-Limit", strconv.FormatInt(s.apiRateLimits().lists.Refusal, 10))
	w.Header().Set("X-RateLimit-List-Remaining", "0")
	w.Header().Set("X-RateLimit-List-Reset", strconv.FormatInt(result.reset, 10))
	w.Header().Add("Access-Control-Expose-Headers", "X-RateLimit-List-Limit, X-RateLimit-List-Remaining, X-RateLimit-List-Reset, Retry-After")
	w.Header().Set("Retry-After", strconv.FormatInt(result.delay, 10))
	write, code := writeAPIError, apiErrorRateLimited
	if result.scim {
		write, code = writeSCIMError, ""
	}
	write(w, http.StatusTooManyRequests, code, "List read limit exceeded")
	return false
}

// limitAuthenticatedAPI runs after authentication so the bucket belongs to
// the resolved user or application rather than to an individual token.
func (s *server) limitAuthenticatedAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subject, ok := subjectForAuthenticatedRequest(r)
		installed, _ := r.Context().Value(installedReadKey{}).(*issueReadRetry)
		if s.authDisabled || r.Context().Value(readRateChargedKey{}) != nil || r.Method == http.MethodOptions || r.URL.Path == "/api/health" || !apiRateLimitedRoute(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		state := commentRetryFrom(r)
		if state != nil && state.retry != nil && !state.sameSession(r) {
			respondMutation(w, store.ErrAuthForbidden, http.StatusCreated, nil)
			return
		}
		limiter := s.apiRateLimits()
		if !ok {
			subject, ok = subjectForPublicRequest(r)
		}
		if !ok || limiter.exempt(subject) {
			next.ServeHTTP(w, r)
			return
		}
		if restart := writeRestartFrom(r); restart != nil {
			if restart.rate == nil || restart.rateSubject.Category != subject.Category || restart.rateSubject.Key != subject.Key {
				decision := limiter.check(r.Context(), r, subject)
				restart.rate, restart.rateSubject = &decision, subject
			}
			if !restart.rate.write(w) {
				return
			}
		} else if installed != nil {
			if !installed.charge(w, r, limiter, subject) {
				return
			}
		} else if state != nil && subject.Category == apiRateSession {
			if state.retry == nil || state.rate == nil {
				decision := limiter.check(r.Context(), r, subject)
				state.rate = &decision
			}
			if !state.rate.write(w) {
				return
			}
		} else if !new(issueReadRetry).charge(w, r, limiter, subject) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// limitAgentRun spends an agent run token's /mcp budgets after the MCP handler resolved it: the run's own bucket,
// then its workspace's (shared by every run of the workspace, on every worker). Headers name both: the run's as
// X-RateLimit-Requests-*, the workspace's as X-RateLimit-Workspace-Requests-*. It reports false after writing a 429.
func (s *server) limitAgentRun(w http.ResponseWriter, r *http.Request, run store.AgentRun) bool {
	if s.authDisabled {
		return true
	}
	limiter := s.apiRateLimits()
	subjects := []apiRateSubject{{Category: apiRateAgentRun, Key: "run:" + run.ID}, {Category: apiRateAgentWorkspace, Key: "workspace:" + run.WorkspaceKey}}
	if requests, ok := limiter.config.AgentWorkspaceRequests[run.WorkspaceKey]; ok {
		budget := limiter.config.Budgets[apiRateAgentWorkspace]
		budget.Requests = requests
		subjects[1].Budget = &budget
	}
	for index, subject := range subjects {
		if limiter.exempt(subject) {
			continue
		}
		decision := limiter.check(r.Context(), r, subject)
		if index == 1 {
			renamed := http.Header{}
			for name, values := range decision.header {
				renamed[strings.Replace(name, "X-Ratelimit-", "X-Ratelimit-Workspace-", 1)] = values
			}
			decision.header = renamed
			if decision.limited != "" {
				decision.message = "Rate limit exceeded: this workspace's agent runs made too many requests. Retry after the X-RateLimit-Workspace-Requests-Reset time."
			}
		}
		if !decision.write(w) {
			return false
		}
	}
	return true
}

// limitVerifiedKey spends the budget of an API key or OAuth token the MCP
// handler verified (the user's key budget shared with the REST API). It
// reports false after writing a 429.
func (s *server) limitVerifiedKey(w http.ResponseWriter, r *http.Request, key domain.APIKey, userID string) bool {
	if s.authDisabled {
		return true
	}
	limiter := s.apiRateLimits()
	subject := subjectForVerifiedKey(key, userID)
	if limiter.exempt(subject) {
		return true
	}
	return limiter.check(r.Context(), r, subject).write(w)
}

// limitInvalidRunToken spends the caller address's unauthenticated budget for the route (the MCP budget on /mcp) on a
// rejected run token, so tokens cannot be probed at full speed. It reports false after writing a 429.
func (s *server) limitInvalidRunToken(w http.ResponseWriter, r *http.Request) bool {
	if s.authDisabled {
		return true
	}
	limiter := s.apiRateLimits()
	subject := publicAddressSubject(r)
	if limiter.exempt(subject) {
		return true
	}
	return limiter.check(r.Context(), r, subject).write(w)
}

// limitFailedAuthentication spends the unauthenticated (per address) budget on
// rejected credentials so a client cannot probe tokens at full speed; once the
// budget is empty, further credentialed requests from that address get 429.
func (s *server) limitFailedAuthentication(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.authDisabled || strings.TrimSpace(r.Header.Get("Authorization")) == "" || !strings.HasPrefix(r.URL.Path, "/api/") || publicAuthPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		limiter := s.apiRateLimits()
		subject := apiRateSubject{Category: apiRateUnauthenticated, Key: "failed-auth:" + authClientAddress(r)}
		budget := limiter.config.Budgets[apiRateUnauthenticated]
		if limiter.exempt(subject) || budget.Requests <= 0 {
			next.ServeHTTP(w, r)
			return
		}
		key := string(subject.Category) + ":requests:" + subject.Key
		if _, remaining, err := limiter.backend.TakeTokens(r.Context(), key, float64(budget.Requests), limiter.config.Period, 0, limiter.now()); err == nil && remaining < 1 {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(limiter.config.Period.Seconds()/float64(budget.Requests)))))
			writeAPIError(w, http.StatusTooManyRequests, apiErrorRateLimited, "Too many requests with invalid credentials. Retry later.")
			return
		}
		recorder := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(recorder, r)
		if recorder.status == http.StatusUnauthorized {
			_, _, _ = limiter.backend.TakeTokens(context.WithoutCancel(r.Context()), key, float64(budget.Requests), limiter.config.Period, 1, limiter.now())
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *statusRecorder) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *statusRecorder) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}
func (w *statusRecorder) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }
func (w *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}
