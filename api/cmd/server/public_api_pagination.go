package main

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

// Relay-style cursor pagination shared by the public REST list endpoints:
// first/after, last/before, pageInfo{hasNextPage,hasPreviousPage,startCursor,
// endCursor}, orderBy=createdAt (default) | updatedAt, newest first.

const (
	defaultPageSize = 50
	maxPageSize     = publicapi.MaxIssuePageSize
	// Preserve the input range and complexity pricing of existing clients.
	maxRequestedPageSize = 250
)

// listPageSize bounds the result before choosing the continuation cursor.
// Some older routes reset out-of-range sizes to a smaller default.
// Internal tools pass nil. Browser windows use the authenticated session.
func listPageSize(r *http.Request, requested int, fallback ...int) int {
	if len(fallback) != 0 && (requested < 1 || requested > maxPageSize) {
		return min(fallback[0], maxPageSize)
	}
	if r != nil && requested > maxPageSize {
		if r.URL.Path == "/api/events" {
			return min(requested, 500)
		}
		credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
		if credential.sessionToken != "" && credential.apiKey == nil && r.Context().Value(apiKeyContextKey{}) == nil {
			if r.URL.Path == "/api/notifications" || r.URL.Path == "/api/issue-records" && !connectionRequested(r) {
				return min(requested, 500)
			}
			switch r.Pattern {
			case "GET /api/projects/{id}/history", "GET /api/initiatives/{id}/history", "GET /api/documents/{id}/history":
				return min(requested, 200)
			}
		}
	}
	return min(requested, maxPageSize)
}

var errPageArgs = errors.New("invalid pagination arguments")

type pageInfo = publicapi.PageInfo

// connection is the list envelope. Nodes keep the resource's full JSON shape.
type connection[T any] = publicapi.Connection[T]

type pageArgs struct {
	Size     int
	Backward bool
	After    *pageCursor
	Before   *pageCursor
	OrderBy  string
	// IncludeArchived returns archived (and retired) resources too.
	IncludeArchived bool
	FilterKey       string
}

type pageCursor struct {
	FilterKey  string `json:"f,omitempty"`
	OrderBy    string `json:"o"`
	At         string `json:"t"`
	ID         string `json:"i"`
	Occurrence int    `json:"n,omitempty"`
}

// pageKey orders by timestamp, ID, then source order for repeated nodes.
type pageKey struct {
	At         time.Time
	ID         string
	Occurrence int
}

func (k pageKey) cursor(orderBy string) string {
	return (pageArgs{OrderBy: orderBy}).cursor(k)
}

func (args pageArgs) cursor(k pageKey) string {
	raw, _ := json.Marshal(pageCursor{FilterKey: args.FilterKey, OrderBy: args.OrderBy, At: k.At.UTC().Format(time.RFC3339Nano), ID: k.ID, Occurrence: k.Occurrence})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodePageCursor(value, orderBy string) (*pageCursor, error) {
	if value == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	var cursor pageCursor
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == "" || cursor.Occurrence < 0 {
		return nil, fmt.Errorf("%w: cursor is malformed", errPageArgs)
	}
	if cursor.OrderBy != orderBy {
		return nil, fmt.Errorf("%w: cursor was issued for orderBy=%s", errPageArgs, cursor.OrderBy)
	}
	if _, err := time.Parse(time.RFC3339Nano, cursor.At); err != nil {
		return nil, fmt.Errorf("%w: cursor is malformed", errPageArgs)
	}
	return &cursor, nil
}

func (c pageCursor) key() pageKey {
	at, _ := time.Parse(time.RFC3339Nano, c.At)
	return pageKey{At: at, ID: c.ID, Occurrence: c.Occurrence}
}

func (c pageCursor) afterKey() pageKey {
	key := c.key()
	if key.Occurrence == 0 {
		// Older cursors resume after all rows with the same timestamp and ID.
		key.Occurrence = math.MaxInt
	}
	return key
}

// parsePageArgs reads first/after/last/before/orderBy/includeArchived. `limit`
// and `cursor` are accepted as aliases of first/after for Flow clients.
func parsePageArgs(r *http.Request, orderings ...string) (pageArgs, error) {
	query := r.URL.Query()
	args := pageArgs{Size: defaultPageSize, OrderBy: "createdAt"}
	if len(orderings) == 0 {
		orderings = []string{"createdAt", "updatedAt"}
	}
	if value := strings.TrimSpace(query.Get("orderBy")); value != "" {
		if !slices.Contains(orderings, value) {
			return args, fmt.Errorf("%w: orderBy must be one of %s", errPageArgs, strings.Join(orderings, ", "))
		}
		args.OrderBy = value
	}
	readSize := func(names ...string) (int, bool, error) {
		for _, name := range names {
			raw := strings.TrimSpace(query.Get(name))
			if raw == "" {
				continue
			}
			value, err := strconv.Atoi(raw)
			if err != nil || value < 1 || value > maxRequestedPageSize {
				return 0, true, fmt.Errorf("%w: %s must be between 1 and %d", errPageArgs, name, maxRequestedPageSize)
			}
			return listPageSize(r, value), true, nil
		}
		return 0, false, nil
	}
	first, hasFirst, err := readSize("first", "limit")
	if err != nil {
		return args, err
	}
	last, hasLast, err := readSize("last")
	if err != nil {
		return args, err
	}
	if hasFirst && hasLast {
		return args, fmt.Errorf("%w: use either first or last, not both", errPageArgs)
	}
	after := query.Get("after")
	if after == "" {
		after = query.Get("cursor")
	}
	before := query.Get("before")
	if after != "" && before != "" {
		return args, fmt.Errorf("%w: use either after or before, not both", errPageArgs)
	}
	if hasLast || before != "" && !hasFirst {
		args.Backward = true
		if hasLast {
			args.Size = last
		}
	} else if hasFirst {
		args.Size = first
	}
	if args.After, err = decodePageCursor(after, args.OrderBy); err != nil {
		return args, err
	}
	if args.Before, err = decodePageCursor(before, args.OrderBy); err != nil {
		return args, err
	}
	if raw := strings.TrimSpace(query.Get("includeArchived")); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return args, fmt.Errorf("%w: includeArchived must be true or false", errPageArgs)
		}
		args.IncludeArchived = value
	}
	pageFilters := false
	if r.URL.Path == "/api/documents" {
		fields := documentPageFilters(query)
		pageFilters = fields != (documentPageFilter{})
		team, archived := strings.TrimSpace(query.Get("teamId")), includeArchived(r)
		search, filter := strings.TrimSpace(query.Get("query")), strings.TrimSpace(query.Get("filter"))
		// Also without filters, so that only cursors of older servers lack the key.
		raw, _ := json.Marshal([]any{fields, team, search, filter, archived})
		sum := sha256.Sum256(raw)
		args.FilterKey = encodeCursorBytes(sum[:])
	}
	for _, cursor := range []*pageCursor{args.After, args.Before} {
		// Servers before this check issued cursors without a key, also for the older filters.
		if cursor != nil && cursor.FilterKey != args.FilterKey && (cursor.FilterKey != "" || pageFilters) {
			return args, fmt.Errorf("%w: cursor was issued for different filters", errPageArgs)
		}
	}
	return args, nil
}

// comparePageKeys orders newest first and breaks ties by descending ID, then
// by ascending occurrence for directories that can repeat an ID.
func comparePageKeys(left, right pageKey) int {
	if order := comparePageKeyValues(left, right); order != 0 {
		return order
	}
	return cmp.Compare(left.Occurrence, right.Occurrence)
}

func comparePageKeyValues(left, right pageKey) int {
	if order := right.At.Compare(left.At); order != 0 {
		return order
	}
	return cmp.Compare(right.ID, left.ID)
}

// Scan ties in source order. Only the cursor's group needs a count outside
// the retained page.
type pageOccurrences struct {
	bound *pageKey
	seen  int
}

func newPageOccurrences(args pageArgs) *pageOccurrences {
	cursor := args.After
	if cursor == nil {
		cursor = args.Before
	}
	count := &pageOccurrences{}
	if cursor != nil && cursor.Occurrence > 0 {
		key := cursor.key()
		count.bound = &key
	}
	return count
}

func (o *pageOccurrences) atBoundary(key pageKey) pageKey {
	if o.bound != nil && key.ID == o.bound.ID && key.At.Equal(o.bound.At) {
		o.seen++
		key.Occurrence = o.seen
	}
	return key
}

// A retained tie follows the last retained row with that key. Once the
// whole group falls outside the page, later rows with that key cannot win.
func (k pageKey) afterOccurrence(previous pageKey) pageKey {
	if k.Occurrence == 0 {
		k.Occurrence = 1
		if k.ID == previous.ID && k.At.Equal(previous.At) {
			k.Occurrence += previous.Occurrence
		}
	}
	return k
}

// paginateConnection pages an in-memory (already authorized and filtered)
// collection. Nodes are ordered by comparePageKeys.
func paginateConnection[T any](items []T, key func(T) pageKey, args pageArgs) connection[T] {
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(left, right T) int { return comparePageKeys(key(left), key(right)) })
	// The stable sort keeps equal keys in source order. Number only the
	// positions needed for the search and the two returned cursors.
	keyAt := func(i int) pageKey {
		k := key(sorted[i])
		first := sort.Search(i, func(j int) bool { return comparePageKeyValues(key(sorted[j]), k) >= 0 })
		k.Occurrence = i - first + 1
		return k
	}
	start, end := 0, len(sorted)
	if args.After != nil {
		cursor := args.After.afterKey()
		start = sort.Search(end, func(i int) bool { return comparePageKeys(keyAt(i), cursor) > 0 })
	}
	if args.Before != nil {
		cursor := args.Before.key()
		end = sort.Search(end, func(i int) bool { return comparePageKeys(keyAt(i), cursor) >= 0 })
		end = max(end, start)
	}
	// Nodes occupy sorted[from:to]; page info reports whether anything exists
	// on either side of the returned slice.
	from, to := start, min(end, start+args.Size)
	if args.Backward {
		from, to = max(start, end-args.Size), end
	}
	result := connection[T]{Nodes: sorted[from:to]}
	result.PageInfo.HasPreviousPage = from > 0
	result.PageInfo.HasNextPage = to < len(sorted)
	if result.Nodes == nil {
		result.Nodes = []T{}
	}
	if len(result.Nodes) > 0 {
		startCursor := args.cursor(keyAt(from))
		endCursor := args.cursor(keyAt(to - 1))
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &startCursor, &endCursor
	}
	return result
}

// orderedKey picks createdAt or updatedAt for a resource.
func orderedKey(orderBy, id string, created, updated time.Time) pageKey {
	if orderBy == "updatedAt" && !updated.IsZero() {
		return pageKey{At: updated, ID: id}
	}
	return pageKey{At: created, ID: id}
}

func timeValue(value *time.Time) time.Time {
	if value == nil {
		return time.Time{}
	}
	return *value
}

// connectionRequested reports whether a legacy list endpoint was called with
// connection arguments; those endpoints keep their original array/page shape
// otherwise. `connection=1` (or true) asks for the connection explicitly, so a
// client can page with the defaults.
func connectionRequested(r *http.Request) bool {
	query := r.URL.Query()
	for _, name := range []string{"first", "last", "after", "before", "orderBy"} {
		if query.Has(name) {
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(query.Get("connection"))) {
	case "1", "true":
		return true
	}
	return false
}

// connectionOr dispatches a legacy list route to its connection variant when
// pagination arguments are present.
func connectionOr(legacy, paginated http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if connectionRequested(r) {
			paginated(w, r)
			return
		}
		legacy(w, r)
	}
}

// publicConnectionPath lists routes that always return connections (used to
// price the default page size in the complexity budget).
func publicConnectionPath(path string) bool {
	switch path {
	case "/api/teams", "/api/users", "/api/workflow-states", "/api/issue-labels", "/api/cycles", "/api/project-milestones", "/api/initiatives", "/api/comments", "/api/attachments", "/api/customers", "/api/customer-requests", "/api/customer-needs", "/api/issue-records", "/api/issues":
		return true
	}
	return false
}

func writePageArgsError(w http.ResponseWriter, err error) {
	writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, err.Error())
}

func encodeCursorBytes(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

// Match registered routes before parsing the size. Fixed lists ignore size hints.
func listReadRows(r *http.Request) int {
	if r.Method != http.MethodGet || r.URL.Path == "/api/notifications" && r.URL.RawQuery == "limit=1" {
		return 0
	}
	path := r.URL.Path
	if mux, ok := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux); ok {
		_, pattern := mux.Handler(r)
		r = r.WithContext(r.Context())
		r.Pattern = pattern
		path = strings.TrimPrefix(pattern, "GET ")
	}
	route := strings.TrimPrefix(path, "/api/")
	provider, _, _ := strings.Cut(strings.TrimPrefix(route, "integrations/"), "/")
	switch route {
	case provider + "/links", provider + "/remote/projects", provider + "/remote/projects/{projectId}/statuses", "integrations/" + provider + "/available-installations",
		"issue-records/{id}/related", "issue-records/{id}/history", "issue-records/{id}/context", "issue-records/groups", "drafts", "agent/sessions", "loops/{id}/runs/{runId}/events", "agent-tasks", "agent-tasks/{id}", "coding/sessions",
		"auth/providers", "account/code-host-accounts", "account/connections", "account/data-exports", "account/identities", "account/passkeys", "account/sessions", "api-keys", "application-installations", "application-policies", "identity-providers", "scim/tokens",
		"oauth/installation-teams", "oauth/authorized-applications", "oauth-applications", "oauth-applications/{id}/failures", "oauth-applications/{id}/installs", "oauth-applications/{id}/sync-groups", "workspace/agent-feedback", "workspace/audit-log/types", "workspaces/{workspaceKey}/deleted-teams",
		"notification-deliveries", "push-subscriptions", "customer-taxonomy", "teams/{id}/default-favorites", "teams/{id}/email-intake-addresses", "teams/{id}/labels", "teams/{id}/members", "teams/{id}/recurring-issues", "teams/{id}/resources", "teams/{id}/states", "teams/{id}/templates", "teams/{id}/triage-responsibilities", "teams/{id}/triage-rules",
		"labels", "issue-templates", "issues/{id}/comment-actions", "issues/{id}/permissions", "issues/{id}/suggestions", "issue-records/{id}/comment-actions", "issue-records/{id}/permissions", "issue-records/{id}/suggestions", "issue-suggestions", "search/filter-suggestions",
		"project-templates", "document-templates", "documents/{id}/comments", "documents/{id}/permissions", "documents/{id}/subscribers", "agent/skills", "coding/environments", "coding/models", "coding/sessions/{id}/artifacts", "loop-templates", "loops", "loops/{id}/versions", "release-pipelines", "integrations", "integrations/{provider}/chat/initiatives/{initiativeId}/bindings", "integrations/{provider}/chat/projects/{projectId}/groups":
		return maxPageSize
	case "loops/{id}/runs", "webhooks/{id}/failures", "integrations/{provider}/chat/chats":
		return 50
	case "issue-records/{id}/similar":
		n, _ := syncPageNumber(r.URL.Query().Get("limit"), 5, 1, 20)
		return cmp.Or(n, 5)
	case "dashboards", "posts", "feed", "meetings", "search", "search/semantic":
		return listPageSize(r, intFromAny(r.URL.Query().Get("limit")), 30)
	case "webhooks/{id}/deliveries", "coding/environments/{id}/snapshots", "workflows", "workflow-runs", "imports", "exports", "migrations":
		return listPageSize(r, intFromAny(r.URL.Query().Get("limit")), defaultPageSize)
	case "projects/{id}/history", "initiatives/{id}/history", "documents/{id}/history", "projects/{id}/relations", "initiatives/{id}/relations", "documents/{id}/drafts", "releases/{id}/notes", "releases/{id}/history", "agent/activities", "ai/conversations", "reviews", "issues":
		_, limit := pageRequest(r)
		return limit
	case "coding/repositories":
		_, limit := repositoryPage(r)
		return limit
	case "documents", "releases", "webhooks", "workspace/audit-log":
		if !connectionRequested(r) {
			return maxPageSize
		}
	case "issue-records", "projects":
		if !connectionRequested(r) {
			return listPageSize(r, cmp.Or(max(0, intFromAny(r.URL.Query().Get("limit"))), maxPageSize))
		}
	case "projects/{id}/updates", "initiatives/{id}/updates":
		q := r.URL.Query()
		if q.Get("window") != "1" {
			return maxPageSize
		}
		if q.Get("update") != "" {
			return 0
		}
		return listPageSize(r, cmp.Or(max(0, intFromAny(q.Get("limit"))), updatePageSize))
	case "issue-records/search-ids":
		return store.IssueIDSearchLimit(intFromAny(r.URL.Query().Get("limit")))
	case "notifications", "events", "projects/{id}/progress-history", "resource-windows/members", "resource-windows/trash", "sync/records", "pulse/feed":
		q := r.URL.Query()
		if route == "resource-windows/trash" && q.Get("resourceId") != "" {
			return 0
		}
		fallback := maxPageSize
		if route == "pulse/feed" {
			fallback = pulseFeedDefaultLimit
		}
		if route == "sync/records" && q.Get("surface") == "local-store" {
			fallback = defaultPageSize
		}
		return listPageSize(r, cmp.Or(max(0, intFromAny(q.Get("limit"))), fallback))
	default:
		if !publicConnectionPath(path) {
			return 0
		}
	}
	args, _ := parsePageArgs(r, strings.TrimSpace(r.URL.Query().Get("orderBy")))
	return args.Size
}
