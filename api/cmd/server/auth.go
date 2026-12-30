package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

const sessionCookieName = "flow_clone_session"

type authRateWindow struct {
	count int
	reset time.Time
}

type authRateLimiter struct {
	mu      sync.Mutex
	windows map[string]authRateWindow
}

type authRateLimitBackend interface {
	Allow(context.Context, string, int, time.Duration) (bool, time.Duration, error)
}

func newAuthRateLimiter() *authRateLimiter {
	return &authRateLimiter{windows: map[string]authRateWindow{}}
}

func (s *server) limitAuth(action string, limit int, window time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowed, retryAfter, err := s.authLimiter.Allow(r.Context(), action+":"+authClientAddress(r), limit, window)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "Authentication rate limiting is temporarily unavailable")
			return
		}
		if !allowed {
			seconds := max(1, int(retryAfter.Round(time.Second)/time.Second))
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			writeError(w, http.StatusTooManyRequests, "Too many attempts. Try again later.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (l *authRateLimiter) Allow(_ context.Context, key string, limit int, duration time.Duration) (bool, time.Duration, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for itemKey, item := range l.windows {
		if now.After(item.reset) {
			delete(l.windows, itemKey)
		}
	}
	item, ok := l.windows[key]
	if !ok {
		l.windows[key] = authRateWindow{count: 1, reset: now.Add(duration)}
		return true, 0, nil
	}
	if item.count >= limit {
		return false, time.Until(item.reset), nil
	}
	item.count++
	l.windows[key] = item
	return true, 0, nil
}

type authUserContextKey struct{}
type apiKeyContextKey struct{}
type workspaceKeyContextKey struct{}
type inferredAccountWorkspaceKey struct{}
type authenticatedCredentialKey struct{}
type credentialInPolicyKey struct{}

// An internal tool request can have a different actor and headers. Keep the
// credential that admitted the HTTP request for later revocation checks.
type authenticatedCredential struct {
	userID       string
	sessionToken string
	apiKey       *domain.APIKey
	// checkedAt is a time before the credential was read.
	checkedAt time.Time
}

func (s *server) authenticate(next http.Handler) http.Handler {
	return s.retryAuthorizationRead(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.store != nil && s.store.BoundedMetadataEnabled() {
			var release func()
			r, release = beginRequestResourceReads(r)
			if r.Method == http.MethodPost && r.URL.Path == "/api/issue-records" {
				defer finishIssueCreateRead(r.Context(), release)
			} else {
				defer release()
			}
		}
		if s.authDisabled {
			viewer := s.store.DefaultViewer()
			ctx := context.WithValue(s.withAuditRequest(r, viewer, nil), authUserContextKey{}, viewer)
			ctx = store.ContextWithServerViewer(ctx, viewer)
			ctx = store.ContextWithRealtimeClient(ctx, r.Header.Get("X-Client-ID"))
			r = r.WithContext(ctx)
			if list := s.countAPIList(r); !s.authorizeWorkspaceRequest(w, r, viewer) || !s.allowList(w, r, workspaceKey(r), list) {
				return
			}
			s.stampLocalStoreResponse(w, r, workspaceKey(r))
			releaseColdWriteProjection(r)
			recordFileSigningPrincipal(r.Context(), viewer, nil, workspaceKey(r))
			next.ServeHTTP(w, r)
			return
		}
		if publicAuthPath(r.URL.Path) {
			if r.URL.Path == "/api/auth/session" {
				s.stampLocalStoreResponse(w, r, "")
			}
			if s.allowList(w, r, "", s.countAPIList(r)) {
				next.ServeHTTP(w, r.WithContext(s.withAuditRequest(r, domain.User{}, nil)))
			}
			return
		}
		// Never silently fall back to a browser cookie when an Authorization
		// header was supplied. Otherwise a bearer token that lacks a required
		// scope could be accidentally upgraded by an ambient cookie session.
		authorizationHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		checkedAt := time.Now()
		var user domain.User
		var apiKey *domain.APIKey
		var apiWorkspace string
		var keyErr error
		if authorizationHeader != "" {
			user, apiKey, apiWorkspace, keyErr = s.authenticateAPIKey(r)
		}
		var sessionToken string
		if doc := requestDocumentBody(r); authorizationHeader == "" && r.Method == http.MethodPost && doc != nil && doc.err != nil {
			// A document encoding error follows the same gates as a syntax error.
			prepareAuthorizationBody(r).afterAccess = true
		}
		if !deferredBodyError(r) && writeAuthorizationBodyError(w, r) {
			return
		}
		if apiKey == nil {
			if authorizationHeader != "" {
				if !writeAuthCheckFailure(w, keyErr) {
					writeError(w, http.StatusUnauthorized, "Invalid authorization credentials")
				}
				return
			}
			var ok bool
			var sessionActivity func()
			user, sessionToken, sessionActivity, ok = s.authenticateSession(w, r)
			if !ok {
				return
			}
			if sessionActivity != nil {
				defer sessionActivity()
			}
		}
		if apiKey != nil && oauthCredentialPath(r.URL.Path) {
			// Application credentials are available to admin API keys only
			// (the admin-route check below also requires an admin owner);
			// every use is audited by the handlers.
			if denial := apiKeyOAuthCredentialDenial(*apiKey); denial != "" {
				writeError(w, http.StatusForbidden, denial)
				return
			}
		} else if apiKey != nil && apiKeyRestrictedPersonalPath(r.URL.Path) {
			// Personal credentials, sessions, and account preferences must be
			// managed from an interactive account session. Allowing a bearer key
			// to mint or revoke credentials would turn a leaked scoped key into
			// an account takeover primitive.
			writeError(w, http.StatusForbidden, "Personal account security requires an interactive session")
			return
		}
		if apiKey != nil {
			// OAuth tokens attribute what they create to "<User> via <App>".
			via, err := s.oauthRequestAttribution(r, *apiKey)
			if err != nil {
				if !writeAuthorizationBodyError(w, r) {
					writeErrorFor(w, r, http.StatusBadRequest, err)
				}
				return
			}
			user.Via = via
		}
		ctx := context.WithValue(s.withAuditRequest(r, user, apiKey), authUserContextKey{}, user)
		ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{userID: user.ID, sessionToken: sessionToken, apiKey: apiKey, checkedAt: checkedAt})
		if apiKey != nil {
			ctx = context.WithValue(ctx, apiKeyContextKey{}, *apiKey)
			ctx = context.WithValue(ctx, workspaceKeyContextKey{}, apiWorkspace)
		}
		ctx = store.ContextWithActor(ctx, user)
		ctx = store.ContextWithRealtimeClient(ctx, r.Header.Get("X-Client-ID"))
		r = r.WithContext(ctx)
		if list := s.countAPIList(r); !s.authorizeWorkspaceRequest(w, r, user) || !s.allowList(w, r, workspaceKey(r), list) {
			return
		}
		s.stampLocalStoreResponse(w, r, workspaceKey(r))
		releaseColdWriteProjection(r)
		recordFileSigningPrincipal(r.Context(), user, apiKey, apiWorkspace)
		next.ServeHTTP(w, r)
	}))
}

func (s *server) authenticateSession(w http.ResponseWriter, r *http.Request) (domain.User, string, func(), bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		writeError(w, http.StatusUnauthorized, "Sign in required")
		return domain.User{}, "", nil, false
	}
	timing := telemetry.Begin(r.Context(), telemetry.Authentication)
	sessionTiming := telemetry.Begin(r.Context(), telemetry.AuthenticationSession)
	ctx := telemetry.WithWork(r.Context(), telemetry.WorkAuth)
	var user domain.User
	var activity func()
	switch {
	case projectDetailRequest(r):
		user, activity, err = s.store.AuthenticatePointReadSession(ctx, cookie.Value)
	case r.Method == http.MethodPatch && documentBodyRoute(r):
		// A due session touch should not delay the save or race its SQL snapshot.
		user, activity, err = s.store.AuthenticateSessionDeferredActivity(ctx, cookie.Value)
	case agentTaskPoll(r) && r.Context().Value(legacyAgentTaskCredentialsKey{}) == nil:
		user, err = s.store.AuthenticatePollingSession(ctx, cookie.Value)
	default:
		user, err = s.store.AuthenticateSession(ctx, cookie.Value)
	}
	sessionTiming.End()
	timing.End()
	if err != nil {
		if !writeAuthCheckFailure(w, err) {
			clearSessionCookie(w, r)
			writeError(w, http.StatusUnauthorized, "Your session has expired")
		}
		return domain.User{}, "", nil, false
	}
	return user, cookie.Value, activity, true
}

func apiKeyRestrictedPersonalPath(path string) bool {
	if path == "/api/oauth/authorization-request" || strings.HasPrefix(path, "/api/oauth/authorizations/") || strings.HasPrefix(path, "/api/oauth/authorized-applications/") {
		return true
	}
	if strings.HasPrefix(path, "/api/application-policies/") && (strings.HasSuffix(path, "/oauth/start") || strings.HasSuffix(path, "/headers") || strings.HasSuffix(path, "/connect")) {
		return true
	}
	return path == "/api/api-keys" || strings.HasPrefix(path, "/api/api-keys/") || path == "/api/account" || strings.HasPrefix(path, "/api/account/")
}

// writeAuthCheckFailure handles store errors that cannot establish a
// credential decision. Callers retain their existing credential denials.
func writeAuthCheckFailure(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil, errors.Is(err, store.ErrAuthInvalid), errors.Is(err, store.ErrAuthExpired),
		errors.Is(err, store.ErrAuthForbidden), errors.Is(err, sql.ErrNoRows):
		return false
	case writeRequestCanceled(w, err), writeStoreReadUnavailable(w, err):
		return true
	default:
		writeStoreFailure(w, err, internalErrorMessage)
		return true
	}
}

func (s *server) authenticateAPIKey(r *http.Request) (domain.User, *domain.APIKey, string, error) {
	defer telemetry.Begin(r.Context(), telemetry.Authentication).End()
	defer telemetry.Begin(r.Context(), telemetry.AuthenticationBearer).End()
	user, key, workspace, err := s.apiKeyForRequest(r)
	if err == nil {
		recordUse := func() {
			if agentTaskPoll(r) {
				defer telemetry.Begin(r.Context(), telemetry.CredentialActivity).End()
			}
			// After a short request's answer the client may have gone.
			_ = s.store.RecordAPIKeyUse(context.WithoutCancel(r.Context()), workspace, key.ID, key.AuthorizationID)
		}
		// Credential activity can advance the metadata revision used by the
		// request's own authorization and write. Queue it after short requests.
		stream := r.URL.Path == "/api/realtime/events" || strings.HasSuffix(r.URL.Path, "/stream") || strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
		if stream || !registerRequestReadClose(r.Context(), recordUse) {
			recordUse()
		}
	}
	return user, key, workspace, err
}

func (s *server) apiKeyForRequest(r *http.Request) (domain.User, *domain.APIKey, string, error) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(strings.ToLower(header), "bearer ") {
		return domain.User{}, nil, "", store.ErrAuthInvalid
	}
	secret := strings.TrimSpace(header[len("Bearer "):])
	ctx := r.Context()
	if agentTaskPoll(r) && r.Context().Value(legacyAgentTaskCredentialsKey{}) == nil {
		ctx = s.store.PollingCredentialContext(ctx)
	}
	auth, err := s.store.AuthenticateAPIKeyRecord(ctx, workspaceKey(r), secretHash(secret), applicationApproved)
	if err != nil {
		return domain.User{}, nil, "", err
	}
	if !apiKeyAllowsRequest(r, auth.Key) {
		return domain.User{}, nil, "", store.ErrAuthForbidden
	}
	return auth.User, &auth.Key, auth.Workspace.URLKey, nil
}

// apiKeyAllowsRequest supports the granular scopes exposed by the API-key
// settings flow while retaining the legacy read/write scopes. Read access is
// not implied by create-only scopes: a caller must explicitly grant read (or
// the broader write/admin scope) to query workspace data.
func apiKeyAllowsRequest(r *http.Request, key domain.APIKey) bool {
	if key.Actor == "app" {
		if key.Scopes == nil {
			return false
		}
		if strings.HasPrefix(r.URL.Path, "/api/releases") || strings.HasPrefix(r.URL.Path, "/api/release-pipelines") {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				return apiKeyHasScope(key, "release:read")
			}
			if r.Method == http.MethodPost && r.URL.Path == "/api/releases" {
				return apiKeyHasScope(key, "release:create")
			}
			if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/releases/") && len(strings.Split(strings.Trim(r.URL.Path, "/"), "/")) == 3 && apiKeyHasScope(key, "releaseStage:update") {
				var input map[string]json.RawMessage
				if !peekRequestJSON(r, &input) || len(input) == 0 {
					return false
				}
				for field := range input {
					if field != "stage" && field != "stageFrozen" {
						return false
					}
				}
				return true
			}
			return false
		}
		for _, group := range []struct{ prefix, read, write string }{{"/api/customers", "customer:read", "customer:write"}, {"/api/customer-requests", "customer:read", "customer:write"}, {"/api/initiatives", "initiative:read", "initiative:write"}} {
			if strings.HasPrefix(r.URL.Path, group.prefix) {
				if r.Method == http.MethodGet || r.Method == http.MethodHead {
					return apiKeyHasScope(key, group.read) || apiKeyHasScope(key, group.write)
				}
				return apiKeyHasScope(key, group.write)
			}
		}
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/agent-tasks/") && strings.HasSuffix(r.URL.Path, "/activities") && (apiKeyHasScope(key, "app:assignable") || apiKeyHasScope(key, "app:mentionable")) {
		return true
	}
	if oauthCredentialPath(r.URL.Path) && key.Actor != "app" {
		// Decided after authentication, with a 403 that names the missing
		// requirement (apiKeyOAuthCredentialDenial).
		return true
	}
	if adminOnlyRequest(r) && !apiKeyHasScope(key, "admin") {
		return false
	}
	has := func(scope string) bool {
		return apiKeyHasScope(key, scope) || apiKeyHasScope(key, "write")
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions || r.Method == http.MethodPost && (r.URL.Path == "/api/issue-records/visibility" || r.URL.Path == "/api/sync/batch") {
		return has("read")
	}
	// A nil scope slice is the legacy full-access representation. Route it
	// through the same helper used by read checks so old keys retain write
	// access after granular scopes were introduced.
	if apiKeyHasScope(key, "write") {
		return true
	}
	if apiKeyHasScope(key, "create_issues") && issueWriteRequest(r) {
		return true
	}
	if apiKeyHasScope(key, "create_comments") && issueCommentCreateRequest(r) {
		return true
	}
	return false
}

// A nil scope is how the public API represents a full-access personal key.
// Keep an explicit empty (but non-nil) list restricted, so callers cannot
// accidentally widen a deliberately empty policy by serializing [] instead
// of null.
func apiKeyHasScope(key domain.APIKey, scope string) bool {
	if key.Scopes == nil {
		return true
	}
	scope = canonicalAPIKeyScope(scope)
	for _, value := range key.Scopes {
		canonical := canonicalAPIKeyScope(value)
		if canonical == scope || canonical == "admin" {
			return true
		}
	}
	return false
}

// issueWriteRequest covers the two operations described by the create-issues
// permission: creating a new issue and updating an existing issue. It does
// not grant access to issue comments, reactions, attachments, relations, or
// destructive deletes.
func issueWriteRequest(r *http.Request) bool {
	path := strings.Trim(strings.TrimSpace(r.URL.Path), "/")
	parts := strings.Split(path, "/")
	if len(parts) == 2 && parts[0] == "api" && (parts[1] == "issues" || parts[1] == "issue-records") {
		return r.Method == http.MethodPost
	}
	return len(parts) == 3 && parts[0] == "api" && (parts[1] == "issues" || parts[1] == "issue-records") && parts[2] != "" && r.Method == http.MethodPatch
}

func issueCommentCreateRequest(r *http.Request) bool {
	path := strings.Trim(strings.TrimSpace(r.URL.Path), "/")
	parts := strings.Split(path, "/")
	return len(parts) == 4 && parts[0] == "api" && (parts[1] == "issues" || parts[1] == "issue-records") && parts[2] != "" && parts[3] == "comments" && r.Method == http.MethodPost
}

func apiKeyTeamRestrictionSelected(key domain.APIKey) bool {
	// Older records predate TeamRestriction and encoded a selected policy by
	// simply storing TeamIDs. Preserve that behavior while treating an
	// explicit "selected" policy with no IDs as an empty allow-list.
	return key.TeamRestriction == "selected" || key.TeamRestriction == "" && len(key.TeamIDs) > 0
}

func workspaceAdminRole(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	return role == "admin" || role == "owner"
}

// apiKeyDocumentOutOfTeams reports whether a document lies outside a team
// restricted key's teams, by the one rule every read applies (the bootstrap,
// the lists and the single reads): a document with teams of its own is inside
// when one of them is allowed. A document without a team of its own is
// outside, except for an application reading the documents attached to the
// issues and projects of its teams; even then a private team of its issue or
// project outside the key keeps it out. linkScope must be built from the
// key's teams only (apiKeyDocumentLinkScope). It ignores every grant the key's
// owner holds as a person.
func apiKeyDocumentOutOfTeams(key domain.APIKey, allowed map[string]bool, linkScope *store.DocumentLinkScope, document domain.Document) bool {
	inKey := func(id string) bool { return allowed[id] }
	if len(document.TeamIDs) > 0 {
		return !slices.ContainsFunc(document.TeamIDs, inKey)
	}
	if key.Actor != "app" || !slices.ContainsFunc(document.InheritedTeamIDs, inKey) {
		return true
	}
	closed := linkScope.ClosedTeams(document)
	return len(closed) > 0 && !slices.ContainsFunc(closed, inKey)
}

// apiKeyDocumentLinkScope is the document link scope a key sees: its teams
// alone, so a team outside the key scopes a document like a private one.
func apiKeyDocumentLinkScope(data domain.Bootstrap, allowed map[string]bool) *store.DocumentLinkScope {
	teams := make([]domain.Team, 0, len(allowed))
	for _, team := range data.Teams {
		if allowed[team.ID] {
			teams = append(teams, team)
		}
	}
	return store.NewDocumentLinkScope(teams, data.TeamSettings)
}

// apiKeyDocumentOutsideScope applies the request key's team restriction over
// the grants its owner holds as a person (creator, workspace admin, subscriber,
// explicit user grant): a restricted key never reaches a document outside its
// teams. A session and an unrestricted key are never out of scope.
func apiKeyDocumentOutsideScope(r *http.Request, data domain.Bootstrap, document domain.Document) bool {
	return documentOutsideCredentialScope(r.Context(), data, document)
}

func documentOutsideCredentialScope(ctx context.Context, data domain.Bootstrap, document domain.Document) bool {
	key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey)
	if !ok || !apiKeyTeamRestrictionSelected(key) {
		return false
	}
	allowed := make(map[string]bool, len(key.TeamIDs))
	for _, id := range key.TeamIDs {
		allowed[id] = true
	}
	return apiKeyDocumentOutOfTeams(key, allowed, apiKeyDocumentLinkScope(data, allowed), document)
}

// apiKeyTrashOutsideScope is apiKeyDocumentOutsideScope for a deleted
// resource: a restricted key restores or purges only entries within its teams,
// whoever deleted them.
func apiKeyTrashOutsideScope(r *http.Request, data domain.Bootstrap, entry domain.TrashEntry) bool {
	key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	if !ok || !apiKeyTeamRestrictionSelected(key) {
		return false
	}
	if len(entry.TeamIDs) > 0 && !slices.ContainsFunc(entry.TeamIDs, func(id string) bool { return slices.Contains(key.TeamIDs, id) }) {
		return true
	}
	if entry.ResourceType != "document" {
		return false
	}
	var document domain.Document
	return json.Unmarshal(entry.Payload, &document) == nil && apiKeyDocumentOutsideScope(r, data, document)
}

// applyAPIKeyProjection applies team restrictions after the normal user
// projection. API keys are often narrower than the creator's membership, so
// returning the unrestricted bootstrap would expose unrelated resources.
func applyAPIKeyProjection(data *domain.Bootstrap, key domain.APIKey) {
	if !apiKeyTeamRestrictionSelected(key) {
		filterApplicationScopeProjection(data, key)
		return
	}
	// Direct callers have not run filterKeyDocuments to own the rows.
	data.Documents = slices.Clone(data.Documents)
	finishAPIKeyProjection(data, key, apiKeyTeamSet(key))
}

func apiKeyTeamSet(key domain.APIKey) map[string]bool {
	allowed := make(map[string]bool, len(key.TeamIDs))
	for _, id := range key.TeamIDs {
		allowed[id] = true
	}
	return allowed
}

// Keep team filtering and final reference redaction together on every response.
// Only references verified against the returned rows go on the wire.
func finishAPIKeyProjection(data *domain.Bootstrap, key domain.APIKey, allowed map[string]bool) {
	filterApplicationScopeProjection(data, key)
	if !apiKeyTeamRestrictionSelected(key) {
		return
	}
	applyAPIKeyProjectionWithTeams(data, key, allowed)
	redactAPIKeyReferences(data, allowed)
}

func applyAPIKeyProjectionWithTeams(data *domain.Bootstrap, key domain.APIKey, allowed map[string]bool) {
	data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !allowed[team.ID] })
	data.Issues = slices.DeleteFunc(data.Issues, func(issue domain.Issue) bool { return !allowed[issue.Team.ID] })
	data.Cycles = slices.DeleteFunc(data.Cycles, func(cycle domain.Cycle) bool { return !allowed[cycle.TeamID] })
	data.Projects = slices.DeleteFunc(data.Projects, func(project domain.Project) bool {
		if len(project.TeamIDs) == 0 {
			return true
		}
		return !slices.ContainsFunc(project.TeamIDs, func(id string) bool { return allowed[id] })
	})
	for index := range data.Projects {
		if slices.ContainsFunc(data.Projects[index].TeamIDs, func(id string) bool { return !allowed[id] }) {
			store.RedactProjectProgress(&data.Projects[index])
			id := data.Projects[index].ID
			updates := slices.Clone(data.ProjectUpdates[id])
			for i := range updates {
				updates[i].Diff = redactPulseReferences(updates[i].Diff, func(string) bool { return true }, func(string) bool { return true }, true)
			}
			if updates != nil {
				data.ProjectUpdates[id] = updates
			}
		}
		data.Projects[index].TeamIDs = slices.DeleteFunc(data.Projects[index].TeamIDs, func(id string) bool { return !allowed[id] })
	}
	data.ReleasePipelines = slices.DeleteFunc(data.ReleasePipelines, func(pipeline domain.ReleasePipeline) bool {
		return len(pipeline.TeamIDs) > 0 && !slices.ContainsFunc(pipeline.TeamIDs, func(id string) bool { return allowed[id] })
	})
	for index := range data.ReleasePipelines {
		data.ReleasePipelines[index].TeamIDs = slices.DeleteFunc(data.ReleasePipelines[index].TeamIDs, func(id string) bool { return !allowed[id] })
	}
	visibleProjects, visibleIssues := map[string]bool{}, map[string]bool{}
	for _, project := range data.Projects {
		visibleProjects[project.ID] = true
	}
	for _, issue := range data.Issues {
		visibleIssues[issue.ID] = true
	}
	data.Releases = slices.DeleteFunc(data.Releases, func(release domain.Release) bool {
		return release.PipelineID != "" && !slices.ContainsFunc(data.ReleasePipelines, func(p domain.ReleasePipeline) bool { return p.ID == release.PipelineID })
	})
	for index := range data.Releases {
		data.Releases[index].ProjectIDs = slices.DeleteFunc(data.Releases[index].ProjectIDs, func(id string) bool { return !visibleProjects[id] })
		if !data.IssueCollectionPaged {
			data.Releases[index].IssueIDs = slices.DeleteFunc(data.Releases[index].IssueIDs, func(id string) bool { return !visibleIssues[id] })
		}
	}
	// The one document rule of every key read (apiKeyDocumentOutOfTeams).
	linkScope := apiKeyDocumentLinkScope(*data, allowed)
	var hiddenRestricted map[string]bool
	data.Documents = slices.DeleteFunc(data.Documents, func(document domain.Document) bool {
		hidden := apiKeyDocumentOutOfTeams(key, allowed, linkScope, document)
		if hidden && document.Restricted {
			if hiddenRestricted == nil {
				hiddenRestricted = make(map[string]bool)
			}
			hiddenRestricted[document.ID] = true
		}
		return hidden
	})
	store.HideRestrictedDocumentLinks(data, hiddenRestricted)
	visibleIssue := func(id string) bool {
		return visibleIssues[id] || (data.IssueCollectionPaged && len(data.Issues) == 0)
	}
	if len(data.Documents) > 0 {
		for index := range data.Documents {
			doc := &data.Documents[index]
			// Final reference redaction needs owned slices even when the
			// project rows were not loaded for team filtering.
			doc.ProjectIDs = slices.Clone(doc.ProjectIDs)
			doc.InheritedTeamIDs = slices.Clone(doc.InheritedTeamIDs)
			doc.Permissions = slices.Clone(doc.Permissions)
			if len(doc.TeamIDs) > 0 {
				doc.TeamIDs = slices.DeleteFunc(slices.Clone(doc.TeamIDs), func(id string) bool { return !allowed[id] })
			}
			if data.Projects != nil && len(doc.ProjectIDs) > 0 {
				doc.ProjectIDs = slices.DeleteFunc(doc.ProjectIDs, func(id string) bool { return !visibleProjects[id] })
			}
			if doc.IssueID != "" && !visibleIssue(doc.IssueID) {
				doc.IssueID = ""
			}
		}
	}
	if len(data.ProjectTemplates) > 0 {
		data.ProjectTemplates = slices.DeleteFunc(slices.Clone(data.ProjectTemplates), func(item domain.ProjectTemplate) bool {
			return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, func(id string) bool { return allowed[id] })
		})
		for index := range data.ProjectTemplates {
			if len(data.ProjectTemplates[index].TeamIDs) > 0 {
				data.ProjectTemplates[index].TeamIDs = slices.DeleteFunc(slices.Clone(data.ProjectTemplates[index].TeamIDs), func(id string) bool { return !allowed[id] })
			}
		}
	}
	if len(data.TeamParents) > 0 {
		filteredParents := make(map[string]string, len(data.TeamParents))
		for id, parentID := range data.TeamParents {
			if allowed[id] && (parentID == "" || allowed[parentID]) {
				filteredParents[id] = parentID
			}
		}
		data.TeamParents = filteredParents
	}
	// Templates, team settings and team page collections stay within the
	// key's teams; release notes and history follow the releases left above.
	store.FilterTeamScopedCollections(data, func(id string) bool { return allowed[id] }, func(id string) bool { return allowed[id] })
	store.BlankHiddenTemplateDefaults(data)
	if len(data.WorkflowRuns) > 0 {
		data.WorkflowRuns = slices.DeleteFunc(slices.Clone(data.WorkflowRuns), func(item domain.WorkflowRun) bool {
			if item.ResourceID == "" {
				return false
			}
			switch item.ResourceType {
			case "issue":
				return !visibleIssue(item.ResourceID)
			case "project":
				return data.Projects != nil && !visibleProjects[item.ResourceID]
			default:
				return false
			}
		})
	}
	if len(data.TriageAssignments) > 0 {
		data.TriageAssignments = slices.DeleteFunc(slices.Clone(data.TriageAssignments), func(item domain.TriageAssignment) bool {
			return item.IssueID != "" && !visibleIssue(item.IssueID)
		})
	}
	if len(data.EmailIntakeMessages) > 0 {
		data.EmailIntakeMessages = slices.DeleteFunc(slices.Clone(data.EmailIntakeMessages), func(item domain.EmailIntakeMessage) bool {
			return item.IssueID != "" && !visibleIssue(item.IssueID)
		})
	}
	if len(data.AgentActivities) > 0 {
		data.AgentActivities = slices.DeleteFunc(slices.Clone(data.AgentActivities), func(item domain.AgentActivity) bool {
			return item.IssueID != "" && !visibleIssue(item.IssueID)
		})
	}
	data.SavedViews = slices.DeleteFunc(data.SavedViews, func(view domain.SavedView) bool {
		return view.Scope == "team" && !allowed[view.TeamID] || view.ProjectID != "" && !visibleProjects[view.ProjectID]
	})
	if data.Settings != nil {
		dashboards := store.DecodeSetting[domain.Dashboard](data.Settings, dashboardsSettingsKey)
		for index := range dashboards {
			dashboards[index].TeamIDs = slices.DeleteFunc(slices.Clone(dashboards[index].TeamIDs), func(id string) bool { return !allowed[id] })
		}
		dashboards = slices.DeleteFunc(dashboards, func(item domain.Dashboard) bool { return item.Visibility == "team" && len(item.TeamIDs) == 0 })
		saveSettingCollection(data, dashboardsSettingsKey, dashboards)
		posts := store.DecodeSetting[domain.Post](data.Settings, postsSettingsKey)
		posts = slices.DeleteFunc(posts, func(item domain.Post) bool {
			return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, func(id string) bool { return allowed[id] })
		})
		saveSettingCollection(data, postsSettingsKey, posts)
		meetings := store.DecodeSetting[domain.Meeting](data.Settings, meetingsSettingsKey)
		meetings = slices.DeleteFunc(meetings, func(item domain.Meeting) bool {
			return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, func(id string) bool { return allowed[id] }) || slices.ContainsFunc(item.IssueIDs, func(id string) bool { return !visibleIssues[id] })
		})
		saveSettingCollection(data, meetingsSettingsKey, meetings)
	}
}

type teamMembershipUpdateInput struct {
	Role   string `json:"role"`
	Member *bool  `json:"member"`
	// Origin replaces the stored origin when explicitly supplied.
	Origin string `json:"origin,omitempty"`
}

// membershipSelfServiceAction returns whether the caller is joining (true) or
// leaving (false) their own team membership. Owner role changes are never
// self-service operations.
func membershipSelfServiceAction(r *http.Request, userID string) (bool, bool) {
	if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/api/workspaces/") || !strings.Contains(r.URL.Path, "/teams/") || !strings.HasSuffix(r.URL.Path, "/members/"+userID) {
		return false, false
	}
	var input teamMembershipUpdateInput
	if !peekRequestJSON(r, &input) || input.Member == nil {
		return false, false
	}
	if role := strings.TrimSpace(input.Role); role != "" && !strings.EqualFold(role, "member") {
		return false, false
	}
	return *input.Member, true
}

func publicAuthPath(path string) bool {
	for _, provider := range []string{"feishu", "lark"} {
		base := "/api/integrations/" + provider + "/chat"
		if path == base || strings.HasPrefix(path, base+"/") {
			return path == base+"/identity/oauth/callback"
		}
	}
	if strings.HasPrefix(path, "/scim/") {
		// SCIM uses its own bearer token validator in scim.go; do not require a
		// browser session for IdP provisioning requests.
		return true
	}
	if strings.HasPrefix(path, "/api/release-pipelines/") && strings.HasSuffix(path, "/events") || strings.HasPrefix(path, "/api/release-ci/") {
		return true
	}
	if strings.HasPrefix(path, "/internal/agent-runtime/") {
		// Agent workers authenticate with the worker secret or a run token (agent_runtime_api.go).
		return true
	}
	if strings.HasPrefix(path, "/internal/coding-runtime/") || strings.HasPrefix(path, "/internal/llm-proxy/") {
		// Sandboxes authenticate with their sandbox token (coding_runtime_api.go, coding_llm_proxy.go).
		return true
	}
	if path == "/api/connector-oauth/callback" || path == "/api/connector-oauth/client-metadata" || path == "/mcp" || path == "/mcp/readonly" || path == "/oauth/register" || path == "/oauth/token" || path == "/oauth/revoke" || path == "/oauth/introspect" || strings.HasPrefix(path, "/.well-known/oauth-") || strings.HasPrefix(path, "/api/mcp/uploads/") || strings.HasPrefix(path, "/api/files/uploads/") || strings.HasPrefix(path, "/api/files/signed/") {
		return true
	}
	return path == "/api/health" || path == "/api/oauth/token" || path == "/api/auth/register" || path == "/api/auth/verify-email" || path == "/api/auth/resend-verification" || path == "/api/auth/login" || path == "/api/auth/logout" || path == "/api/auth/session" || path == "/api/auth/forgot-password" || path == "/api/auth/reset-password" || path == "/api/auth/providers" || path == "/api/auth/discovery" || strings.HasPrefix(path, "/api/auth/enterprise/") || strings.HasPrefix(path, "/api/auth/google/") || strings.HasPrefix(path, "/api/auth/oidc/") || strings.HasPrefix(path, "/api/auth/saml/") || strings.HasPrefix(path, "/api/invitations/preview/") || strings.HasPrefix(path, "/api/invite-links/preview/") || strings.HasPrefix(path, "/api/calendar/cycles/") || strings.HasPrefix(path, "/api/email-intake/") || strings.HasPrefix(path, "/api/integrations/") && (strings.HasSuffix(path, "/webhook") || strings.HasSuffix(path, "/oauth/callback")) || chatMessageActionRoute(path) || strings.HasPrefix(path, "/api/shared/views/") || strings.HasPrefix(path, "/api/shared/dashboards/") || strings.HasPrefix(path, "/api/shared/issues/") || path == "/api/auth/token-login" || path == "/api/auth/magic-link" || path == "/api/email/unsubscribe"
}

// accountScopedPath includes account operations with workspace-backed data.
// Those also need a selected workspace when one is available.
func accountScopedPath(r *http.Request) bool {
	path := r.URL.Path
	if r.Method == http.MethodPost && path == "/api/workspaces" {
		return true
	}
	for _, prefix := range []string{"/api/account/", "/api/auth/", "/api/invitations/", "/api/invite-links/", "/api/oauth/", "/api/connector-oauth/", "/api/push-subscriptions", "/api/desktop-notifications"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return path == "/api/account"
}

// accountWorkspacePath selects only handlers that use the request workspace.
// Account security, bootstrap and invitations have their own scopes. Link
// callbacks use the workspace saved when authorization began.
func accountWorkspacePath(r *http.Request) bool {
	path := r.URL.Path
	switch path {
	case "/api/account/settings", "/api/account/profile", "/api/account/signing-key",
		"/api/push-subscriptions", "/api/desktop-notifications/ack":
		return true
	case codeHostLinkCallbackPath, googleCalendarCallbackPath:
		return false
	}
	factor := accountFactorRoute(r)
	return factor == factorRename || factor == factorRemoval ||
		strings.HasPrefix(path, "/api/account/identities/link/enterprise/") ||
		strings.HasPrefix(path, "/api/account/code-host-accounts") ||
		strings.HasPrefix(path, "/api/account/connections/") ||
		strings.HasPrefix(path, "/api/push-subscriptions/")
}

// Reauthorization keeps the selected workspace, even when the browser supplied none.
func inferredAccountWorkspace(r *http.Request) bool {
	selected, _ := r.Context().Value(inferredAccountWorkspaceKey{}).(domain.Workspace)
	return selected.URLKey != "" && selected.URLKey == workspaceKey(r) && accountScopedPath(r)
}

// Without an active membership, serve account defaults or allow a handler
// that has its own account-only path. No workspace is selected here.
func (s *server) accountWithoutWorkspace(w http.ResponseWriter, r *http.Request, user domain.User) bool {
	path := r.URL.Path
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		switch path {
		case "/api/account/settings":
			writeJSON(w, http.StatusOK, store.DefaultUserSettings(user.ID))
			return false
		case "/api/account/signing-key":
			writeJSON(w, http.StatusOK, nil)
			return false
		case "/api/push-subscriptions":
			writeJSON(w, http.StatusOK, []domain.PushSubscription{})
			return false
		}
	}
	if path == "/api/account/profile" || path == "/api/desktop-notifications/ack" ||
		strings.HasPrefix(path, "/api/account/code-host-accounts") ||
		strings.HasPrefix(path, "/api/account/connections/") {
		return true
	}
	writeError(w, http.StatusForbidden, "Workspace access required")
	return false
}

func (s *server) authorizeWorkspaceRequest(w http.ResponseWriter, r *http.Request, user domain.User) bool {
	defer telemetry.Begin(r.Context(), telemetry.Authorization).End()
	enterIssueBootstrapStage(r.Context(), telemetry.Authorization)
	if oauthAuthorizationEndpoint(r) {
		// Consent may select a different workspace than the browser header. Its
		// handler checks that selection; revocation checks only its target scope.
		if r.URL.Path == "/api/oauth/authorization-request" {
			return true
		}
		// The record writer checks the browser, membership and grant in SQL.
		if !s.store.SmallRecordWritesEnabled() && !s.requireCurrentWorkspace(w, r, workspaceKey(r)) {
			return false
		}
		_, ok := s.oauthWorkspaceForRequest(w, r, workspaceKey(r), user)
		return ok
	}
	if !s.authorizeAccountFactorChange(w, r, user) {
		return false
	}
	if r.Method == http.MethodDelete && r.URL.Path == "/api/account" {
		// Account deletion may already have left the browser's workspace.
		return true
	}
	if r.URL.Path == linkPreviewPath && r.Context().Value(apiKeyContextKey{}) == nil {
		workspace, _, _, _ := previewAddress(w, r)
		if workspace == "" {
			return false
		}
		*r = *r.WithContext(context.WithValue(r.Context(), workspaceKeyContextKey{}, workspace))
	}
	key := workspaceKey(r)
	if key == "" && s.authDisabled && r.URL.Path == "/api/workspace/preferences" {
		if metadata, ok := s.store.WorkspaceSettingsMetadata(""); ok {
			key = metadata.Workspace.URLKey
			*r = *r.WithContext(context.WithValue(r.Context(), workspaceKeyContextKey{}, key))
		}
	}
	if strings.HasPrefix(r.URL.Path, "/api/workspaces/") {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) >= 3 {
			key = parts[2]
		}
	}
	// Enrollment uses an active workspace for storage. For an account request
	// the factor checks above decide whether the session may enroll a key.
	inferred := key == "" && !s.authDisabled && strings.HasPrefix(r.URL.Path, "/api/")
	enrollment := inferred && accountFactorRoute(r) == factorRegistration
	if inferred && (!accountScopedPath(r) || accountWorkspacePath(r) || enrollment) {
		// Store reads treat an empty workspace key as the most recently written
		// workspace, which can belong to another tenant. A session request that
		// names no workspace acts in the viewer's own (last used) workspace and is
		// authorized for it below; without one it cannot reach workspace data.
		// (Files under /uploads/ resolve their workspace from the file itself.)
		if selected, err := s.store.LastActiveWorkspace(r.Context(), user.ID); err == nil && selected.URLKey != "" {
			key = selected.URLKey
			ctx := context.WithValue(r.Context(), workspaceKeyContextKey{}, key)
			if accountScopedPath(r) {
				ctx = context.WithValue(ctx, inferredAccountWorkspaceKey{}, selected)
			}
			*r = *r.WithContext(ctx)
		} else if err == nil && accountWorkspacePath(r) {
			return s.accountWithoutWorkspace(w, r, user)
		} else {
			if !writeAuthCheckFailure(w, err) {
				writeError(w, http.StatusForbidden, "You don't have access to this workspace")
			}
			return false
		}
	}
	if r.URL.Path == "/api/realtime/events" && r.URL.Query().Has("workspaceId") {
		if !s.matchStreamWorkspace(w, r, key, r.URL.Query().Get("workspaceId")) {
			return false
		}
	}
	// Signed-in bootstrap reads live account rows. Creation refreshes the
	// catalog under its own lock. Neither uses the selected workspace's copy.
	if (!s.authDisabled && r.URL.Path == "/api/account/bootstrap") || (r.Method == http.MethodPost && r.URL.Path == "/api/workspaces") {
		return s.requireKnownWorkspace(w, r, key)
	}
	// A browser upload can outlive the sign-in policy checked below.
	// Start the fence before refreshing the policy, not after transferring
	// the file. Key-backed uploads perform their own live policy check.
	var uploadEpoch string
	var uploadSessionStart time.Time
	if r.Method == http.MethodPost && !s.authDisabled && key != "" {
		if _, upload := scaleEscapedRouteParts(r, "/api/documents/{id}/attachments"); upload {
			credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
			if credential.sessionToken != "" && credential.apiKey == nil {
				var err error
				uploadEpoch, err = s.store.DocumentBodySocketEpoch(r.Context(), key)
				if errors.Is(err, store.ErrAuthForbidden) {
					// The workspace stamp had no row.
					writeError(w, http.StatusNotFound, "workspace not found")
					return false
				}
				if err == nil {
					uploadSessionStart, err = s.store.SessionCreatedAt(r.Context(), credential.sessionToken)
					if errors.Is(err, sql.ErrNoRows) {
						// Keep the same denial as the document resource policy for
						// a browser session revoked during an agent turn.
						writeError(w, http.StatusForbidden, "This resource is outside your teams")
						return false
					}
				}
				if err != nil {
					if !writeAuthorizationReadFailure(w, r, err) {
						writeError(w, http.StatusForbidden, "Session unavailable")
					}
					return false
				}
			}
		}
	}
	bootstrapSQL := s.sessionBootstrapUsesSQL(r, key)
	admittedWrite := s.writeAdmissionFor(r, key)
	if restart, _ := r.Context().Value(writeRestartKey{}).(*writeRestart); restart != nil && restart.admitted != nil && admittedWrite == nil && writeAdmissionFrom(r.Context()) == nil {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return false
	}
	// Only a current installed policy and a live session within its duration
	// can replace the pinned read. Role, sign-in and feature checks follow.
	editorIdentity := admittedWrite
	editorPolicy, checkedAge := s.browserTextSession(r, admittedWrite)
	if checkedAge {
		admittedWrite = nil
	}
	editorSave := checkedAge
	if !editorSave && admittedWrite == nil && r.Method == http.MethodPatch && s.canUseDocumentPointSave(r) {
		if _, point := scaleEscapedRouteParts(r, "/api/documents/{id}"); point {
			if !s.decodeRequestDocumentBody(w, r) {
				return false
			}
			editorSave = s.recheckedDocumentSave(r, requestDocumentBody(r).input)
		}
	}
	streamRead := s.realtimeSessionRead(r, key)
	rule := s.readMode(r, key)
	probed := rule.probe && !streamRead && !bootstrapSQL && admittedWrite == nil
	if probed {
		// Only leave the original freshness wait for an eligible snapshot.
		choose := sync.OnceValue(func() bool {
			probe := r.WithContext(context.WithValue(r.Context(), peerReadProbe{}, true))
			rule = s.readMode(probe, key)
			streamRead = s.realtimeSessionRead(probe, key)
			bootstrapSQL = s.sessionBootstrapUsesSQL(probe, key)
			admittedWrite = s.writeAdmissionFor(probe, key)
			return rule.mode == snapshotOnly || streamRead || bootstrapSQL || admittedWrite != nil
		})
		ctx := context.WithValue(r.Context(), peerReadProbe{}, choose)
		started, timing := workspaceCheckStart(), telemetry.Begin(ctx, telemetry.WorkspaceFreshness)
		err := s.ensureCurrentWorkspace(ctx, key)
		timing.End()
		if err == nil && s.peerSnapshot(r, key) {
			choose()
		}
		if err != errPeerReadAdmitted && !s.workspaceCheckResult(w, r, key, started, err) {
			return false
		}
	}
	installed, _ := r.Context().Value(installedReadKey{}).(*issueReadRetry)
	snapshot := rule.mode == snapshotOnly
	if bootstrapSQL || snapshot || streamRead || admittedWrite != nil {
		if installed != nil && installed.workspaceID != "" {
			*r = *r.WithContext(context.WithValue(r.Context(), issueReadRetryKey{}, *installed))
		}
		// Reserve the directory projection before taking the SQL connection.
		// A delivery retry shares this request's slot until holdProjections
		// releases it, including on cancellation or failed authorization.
		if snapshot && (r.URL.Path == "/api/labels" || r.URL.Path == "/api/initiatives" ||
			r.URL.Path == "/api/issue-labels" && !s.pointRoute(r)) && !acquireProjection(r) {
			if retryAfter, refused := projectionRefused(r); refused {
				writeProjectionBusy(w, retryAfter)
			}
			return false
		}
		if _, tool := w.(*toolRecorder); (rule.early || streamRead || bootstrapSQL) && !tool && !s.authDisabled && r.Context().Value(readRateChargedKey{}) == nil {
			limiter := s.apiRateLimits()
			if subject, ok := subjectForAuthenticatedRequest(r); ok && !limiter.exempt(subject) {
				retry, _ := r.Context().Value(issueReadRetryKey{}).(issueReadRetry)
				state := cmp.Or(installed, &retry)
				if !state.charge(w, r, limiter, subject) {
					return false
				}
				if outer, _ := r.Context().Value(authorizationRetryKey{}).(*authorizationRetry); outer != nil {
					outer.read.rate = state.rate
				}
			}
			*r = *r.WithContext(context.WithValue(r.Context(), readRateChargedKey{}, true))
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/issue-records/visibility" && bufferedAuthorizationJSON(r) == nil {
			body := prepareAuthorizationBody(r)
			body.afterAccess = true
			body.err = json.NewDecoder(&jsonNULReader{source: http.MaxBytesReader(w, r.Body, jsonRequestLimit())}).Decode((*json.RawMessage)(&body.raw))
		}
		if !s.pinIssueRead(w, r, key) {
			return false
		}
	} else if !editorSave {
		if projectDetailRequest(r) {
			*r = *r.WithContext(context.WithValue(r.Context(), authorizationRetryKey{}, nil))
			if installed == nil {
				installed = &issueReadRetry{}
				*r = *r.WithContext(context.WithValue(r.Context(), installedReadKey{}, installed))
			}
		}
		// Authorization and handlers that depend on installed metadata must
		// wait for the committed state. Without authentication the key may be
		// empty and selects the default workspace.
		if !probed && !s.requireCurrentWorkspace(w, r, key) {
			return false
		}
		if anchor, ok := r.Context().Value(installedAnchorKey{}).(*store.IssueReadSnapshot); ok {
			attempt, err := anchor.InstalledAttempt(r.Context())
			if err != nil {
				issueRecordsErrorFor(w, r, err)
				return false
			}
			// The first check can wait for a refresh, so read the epoch after
			// it. Check again, or access removed in between would be decided
			// on the older image and still match this epoch at delivery.
			if !s.requireCurrentWorkspace(w, r, key) {
				return false
			}
			*r = *r.WithContext(context.WithValue(r.Context(), installedAnchorKey{}, attempt))
		}
	}
	// Authorization and handlers share the visible issue's canonical ID.
	if err := s.resolveIssuePathReference(r); writeAuthorizationReadFailure(w, r, err) {
		return false
	}
	if key == "" || r.URL.Path == "/api/account/bootstrap" || r.URL.Path == "/api/invitations/accept" {
		return true
	}
	// Access-status must work for authenticated non-members (OrganizationNotFound).
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/workspaces/") && strings.HasSuffix(r.URL.Path, "/access-status") {
		return true
	}
	// Workspace membership and feature gates require metadata only. Resource
	// authorization below loads the entities required by the specific route.
	var data domain.Bootstrap
	var ok bool
	_, settingsPatch := teamSettingsPatchRef(r)
	settingsRead := settingsReadRequest(r)
	manageTeam := teamManagementRequest(r) && !settingsRead
	// A pinned project list reads workspace policy from its snapshot, as
	// issue reads do: the installed copy can be behind.
	issuePolicy := snapshot || boundedIssueAuthorizationRequest(r) && !s.ownedIssueBootstrap(r) && !(s.pointRoute(r) && recentPointRequest(r))
	issuePolicy = issuePolicy || streamRead
	var streamAccess store.IssueRecordAccess
	if issuePolicy || boundedSettingsDeletionRequest(r) {
		var accessErr error
		data, streamAccess, accessErr = s.requestIssueQueryAccess(r)
		ok = accessErr == nil
		if writeAuthorizationReadFailure(w, r, accessErr) {
			return false
		}
		if accessErr != nil && data.Workspace.ID != "" {
			writeError(w, http.StatusForbidden, "You don't have access to this workspace")
			return false
		}
	} else if checkedAge {
		data, ok = editorPolicy, true
	} else if bootstrapSQL || admittedWrite != nil {
		data, ok = s.store.IssueAccessMetadata(r.Context(), key)
	} else {
		data, ok = s.store.WorkspaceSettingsMetadata(key)
		if ok && manageTeam && !settingsPatch {
			teamID := s.store.ResolveTeamID(key, teamIDFromWorkspacePath(r.URL.Path))
			if settings, found := s.store.TeamSettingsFor(key, teamID); found {
				data.TeamSettings = map[string]domain.TeamSettings{teamID: settings}
			}
		}
		if ok && r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/trash/") {
			repository, err := s.trashRestoreAuthorizationRepository(r, key)
			if err != nil {
				if !writeAuthorizationReadFailure(w, r, err) {
					respondMutation(w, err, http.StatusOK, nil)
				}
				return false
			}
			if repository != nil {
				data.Trash = repository.TrashSnapshot(key)
			}
		}
	}
	if installed != nil && !snapshot && !bootstrapSQL && ok {
		if installed.workspaceID != "" && installed.workspaceID != data.Workspace.ID {
			writeError(w, http.StatusForbidden, "Workspace access required")
			return false
		}
		installed.workspaceID = data.Workspace.ID
	}
	if retry, again := r.Context().Value(issueReadRetryKey{}).(issueReadRetry); again && !snapshot && !bootstrapSQL {
		id, err := s.store.WorkspaceIDForKey(r.Context(), key)
		if writeAuthorizationReadFailure(w, r, err) {
			return false
		}
		if !retry.anchorRetry || r.Context().Value(installedAnchorKey{}) == nil || id == "" || id != retry.workspaceID || data.Workspace.ID != id {
			writeError(w, http.StatusForbidden, "Workspace access required")
			return false
		}
	}
	// The membership selection precedes both the settings snapshot and
	// write admission. Keep its identity through installed retries too.
	if selected, inferred := r.Context().Value(inferredAccountWorkspaceKey{}).(domain.Workspace); inferred {
		ok = ok && selected.ID != "" && selected.URLKey == key && selected.ID == data.Workspace.ID
		if read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned {
			id, _ := read.Authority()
			ok = ok && selected.ID == id
		}
	}
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return false
	}
	var evidence *store.SessionAuthentication
	var checkedPoint, documentPoint bool
	role, status := data.ViewerRole, "active"
	if !s.authDisabled && !enrollment {
		if _, apiAuthenticated := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); !apiAuthenticated {
			identity, chatAuthenticated := chatIdentityFromRequest(r)
			cookie, err := r.Cookie(sessionCookieName)
			durationDays := data.WorkspaceSettings.SessionDurationDays
			if durationDays < 1 {
				durationDays = 30
			}
			if chatAuthenticated {
				if !chatIdentityWithinSession(identity, workspaceSessionDuration(data.WorkspaceSettings), time.Now()) {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": chatReconnectMessage, "code": "chat_identity_expired"})
					return false
				}
			} else {
				preserveSession := inferredAccountWorkspace(r)
				if err == nil && !checkedAge {
					checkedPoint = !preserveSession && !snapshot && !streamRead && r.Method == http.MethodGet
					documentPoint = checkedPoint && strings.HasPrefix(r.URL.Path, "/api/documents/") && documentPointRead(r)
					if documentPoint || checkedPoint && issuePolicy && isIssueRecordsRequest(r) {
						var auth store.SessionAuthentication
						var memberRole, memberStatus string
						auth, memberRole, memberStatus, err = s.store.EnforceReadSession(r.Context(), cookie.Value, durationDays, data.Workspace.ID, user.ID, !issuePolicy)
						if err != nil && err != store.ErrAuthInvalid && err != store.ErrAuthExpired {
							// Only the document role has its own statement deadline.
							// A failed evidence read leaves the session intact.
							switch {
							case !issuePolicy && r.Context().Err() == nil && errors.Is(err, context.DeadlineExceeded):
								writeAuthorizationReadFailure(w, r, err)
							case r.Context().Err() == context.Canceled && errors.Is(err, context.Canceled):
								writeRequestCanceled(w, err)
							default:
								s.workspaceAuthenticationFailure(r.Context(), key, data, role, policyPrincipal{err: err}, false).write(w)
							}
							return false
						}
						evidence = &auth
						if !issuePolicy {
							role, status = memberRole, memberStatus
						}
					} else if preserveSession {
						err = s.store.CheckSessionDuration(r.Context(), cookie.Value, durationDays)
					} else {
						err = s.store.EnforceSessionDuration(r.Context(), cookie.Value, durationDays)
					}
					if writeAuthCheckFailure(w, err) {
						return false
					}
					if err != nil && !preserveSession {
						if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok {
							// The read-only snapshot cannot delete an expired session.
							if live, closeErr := read.End(); closeErr == nil {
								_ = s.store.EnforceSessionDuration(live, cookie.Value, durationDays)
							}
						}
					}
				}
				if err != nil {
					if !preserveSession {
						clearSessionCookie(w, r)
					}
					writeError(w, http.StatusUnauthorized, "Your workspace session has expired")
					return false
				}
			}
		}
	}
	var err error
	if evidence == nil && !issuePolicy && !boundedSettingsDeletionRequest(r) {
		role, status, err = s.store.WorkspaceRole(r.Context(), data.Workspace.ID, user.ID)
	}
	if err != nil || status != "active" {
		if !writeAuthorizationReadFailure(w, r, err) {
			writeError(w, http.StatusForbidden, "You don't have access to this workspace")
		}
		return false
	}
	if aiPolicyPath(r.URL.Path) && agentWorkspacePolicy(data.WorkspaceSettings, role) != nil {
		writeAIPolicyRefusal(w)
		return false
	}
	if !enrollment && !s.authorizeSignIn(w, r, data, role, evidence) {
		return false
	}
	if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok && read.browser {
		read.browserPolicyChecked = true
	}
	if r.Method == http.MethodPost {
		if _, upload := scaleEscapedRouteParts(r, "/api/documents/{id}/attachments"); upload {
			credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
			ctx := store.WithDocumentAttachmentAuthority(r.Context(), data.Workspace.ID, credential.userID, credential.sessionToken)
			if credential.sessionToken != "" && credential.apiKey == nil {
				deadline := uploadSessionStart.Add(workspaceSessionDuration(data.WorkspaceSettings))
				ctx, err = store.WithAttachmentSessionPolicy(ctx, uploadEpoch, deadline)
				if err != nil {
					writeError(w, http.StatusForbidden, "Session unavailable")
					return false
				}
			}
			*r = *r.WithContext(ctx)
		}
	}
	trashResourceType := trashRestoreResourceType(data, r)
	if trashResourceType == "release_pipeline" && !workspaceAdminRole(role) && !s.trashedReleasePipelineAdministrable(r, data, role, user.ID) {
		writeError(w, http.StatusForbidden, "Only admins and team owners can restore this pipeline")
		return false
	}
	if adminOnlyRequest(r) && !workspaceAdminRole(role) {
		if chatIntegrationRequest(r) {
			writeChatError(w, http.StatusForbidden, chatWorkspacePermissionMessage)
		} else {
			writeError(w, http.StatusForbidden, "Workspace admin access required")
		}
		return false
	}
	joining, selfService := membershipSelfServiceAction(r, user.ID)
	if !deferredBodyError(r) && writeAuthorizationBodyError(w, r) {
		return false
	}
	if manageTeam && !settingsPatch && !workspaceAdminRole(role) && !selfService {
		teamID := s.store.ResolveTeamID(key, teamIDFromWorkspacePath(r.URL.Path))
		allowed := teamOperationPermission(data.TeamSettings[teamID], r)
		if writeAuthorizationBodyError(w, r) {
			return false
		}
		teamRole, err := s.store.TeamRole(r.Context(), data.Workspace.ID, teamID, user.ID)
		if writeStoreReadUnavailable(w, err) {
			return false
		}
		if !teamOperationAllowed(data.TeamSettings[teamID], allowed, teamRole, role) {
			writeError(w, http.StatusForbidden, teamOperationDeniedMessage(allowed, role))
			return false
		}
	}
	// Workspace admins are team owners of every team (the reference app: "All workspace
	// admins are automatically considered team owners"), so they may add
	// themselves to a private team from its member settings.
	if selfService && joining && !workspaceAdminRole(role) {
		teamID := s.store.ResolveTeamID(key, teamIDFromWorkspacePath(r.URL.Path))
		settings := data.TeamSettings[teamID]
		if teamNeedsInvitation(settings, role) {
			writeError(w, http.StatusForbidden, teamInvitationRequired.Error())
			return false
		}
	}
	if role == "guest" && guestRestrictedPath(r.URL.Path) {
		writeError(w, http.StatusForbidden, "Guests cannot access this workspace resource")
		return false
	}
	if permission := permissionForRequest(r); permission != "" && !manageTeam && !workspacePermissionAllows(data.WorkspaceSettings, permission, role) {
		writeError(w, http.StatusForbidden, "Your workspace role cannot perform this action")
		return false
	}
	feature := featureForPath(r.URL.Path)
	if feature == "" && (trashResourceType == "release" || trashResourceType == "release_pipeline") {
		feature = "releases"
	}
	if feature != "" {
		if !workspaceFeatureEnabled(data.WorkspaceSettings, feature) {
			writeError(w, http.StatusForbidden, "This workspace feature is disabled")
			return false
		}
	}
	if settingsRead || settingsPatch {
		membership := settingsReadMembership{workspace: key, workspaceID: data.Workspace.ID, userID: user.ID, role: role}
		*r = *r.WithContext(context.WithValue(r.Context(), settingsReadMembershipKey{}, membership))
	}
	if admittedWrite != nil {
		return s.grantWrite(w, r, admittedWrite, data)
	}
	if checkedAge {
		editorIdentity.workspaceID, editorIdentity.documentID = data.Workspace.ID, editorIdentity.target
		requestDocumentBody(r).editorIdentity = editorIdentity
	}
	if editorSave || installedDocumentTextSave(r) {
		// The writer checks the edit grant and key scope, including earlier
		// slugs. Installed saves have also passed the workspace wait above.
		return true
	}
	if _, _, tail, _ := issuePathReference(r.URL.Path); snapshot && tail == "/suggestions" && !s.endRealtimeSessionRead(w, r, data, streamAccess) {
		return false
	}
	historySnapshot := false
	if snapshot && rule.cookie {
		_, pattern := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux).Handler(r)
		switch pattern {
		case "GET /api/documents/{id}/comments", "GET /api/documents/{id}/permissions",
			"GET /api/documents/{id}/history", "GET /api/documents/{id}/history/{revisionId}",
			"GET /api/initiatives/{id}", "GET /api/initiatives/{id}/history", "GET /api/initiatives/{id}/updates", "GET /api/resource-windows/trash",
			"GET /api/teams/{id}/settings", "GET /api/integrations", "GET /api/push-subscriptions",
			"GET /api/webhooks", "GET /api/webhooks/{id}/deliveries":
			attempt := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
			historySnapshot = strings.HasPrefix(pattern, "GET /api/documents/{id}/history")
			err := attempt.PrepareBrowserSource(key)
			if err == nil && historySnapshot && s.store.DocumentCheckpointRecoveryEnabled() {
				// Folding writes the base. Leave the policy transaction before the installed barrier.
				ref := strings.Split(r.URL.Path, "/")[3]
				var head store.DocumentCheckpoint
				head, err = s.store.DocumentCheckpointForRef(r.Context(), key, ref)
				if err == nil && head.Receipt != "" {
					err = store.ErrPeerSnapshotRequired
				}
			}
			if ok := err == nil && s.authorizeResourceRequest(w, r, key, user.ID, &err); err == nil {
				return ok
			}
			if err != nil {
				anchor := strings.HasPrefix(pattern, "GET /api/documents/") || strings.HasPrefix(pattern, "GET /api/initiatives/")
				if !errors.Is(err, store.ErrPeerSnapshotRequired) || !anchor && r.Context().Value(issueReadRetryKey{}) != nil {
					issueRecordsErrorFor(w, r, err)
					return false
				}
				id, _ := attempt.Authority()
				attempt.Close()
				live := attempt.request.Context()
				if anchor {
					live = context.WithValue(live, installedAnchorKey{}, attempt.IssueReadSnapshot)
				} else if !s.requireCurrentWorkspace(w, &attempt.request, key) {
					return false
				}
				*r = *attempt.request.WithContext(context.WithValue(live, issueReadRetryKey{}, issueReadRetry{workspaceID: id, anchorRetry: anchor}))
				return s.authorizeWorkspaceRequest(w, r, user)
			}
		}
	}
	if !s.authorizeResourceRoute(w, r, key, user.ID, documentPoint || !checkedPoint && documentPointRead(r)) {
		return false
	}
	if streamRead || snapshot && (projectPointReadFor(r) != nil || r.URL.Path == "/api/sync/manifest" || r.URL.Path == "/api/sync/records" ||
		r.URL.Path == "/api/resource-windows/members" || r.URL.Path == "/api/notifications" || s.notificationStateReadRequest(r) || draftRecordReadRequest(r)) {
		return s.endRealtimeSessionRead(w, r, data, streamAccess)
	}
	if snapshot && (r.URL.Path == "/api/documents" || r.URL.Path == "/api/sync/changes") {
		return s.authorizeAfterDocumentCheckpoints(w, r, key, user)
	}
	if err := s.documentCheckpointBarrier(r, key); err != nil {
		writeSyncError(w, err)
		return false
	}
	if bootstrapSQL {
		// Release the policy-only transaction before admission, batching or
		// projection. The handler will check its own snapshot against this one.
		return finishSessionBootstrapAuthorization(w, r, data, role)
	}
	return true
}

func (s *server) authorizeResourceRequest(w http.ResponseWriter, r *http.Request, workspace, userID string, sourceErr ...*error) bool {
	return s.authorizeResourceRoute(w, r, workspace, userID, documentPointRead(r), sourceErr...)
}

func (s *server) authorizeResourceRoute(w http.ResponseWriter, r *http.Request, workspace, userID string, documentPoint bool, sourceErr ...*error) bool {
	if writeRequestCanceled(w, r.Context().Err()) {
		return false
	}
	// Route variants may clone the request during authorization. Keep their
	// read failures visible at this boundary even without a projection gate.
	if hold, _ := r.Context().Value(projectionHoldKey{}).(*projectionHold); hold == nil {
		*r = *r.WithContext(context.WithValue(r.Context(), projectionHoldKey{}, &projectionHold{}))
	}
	if body := requestDocumentBody(r); body != nil && !s.authDisabled && r.Method == http.MethodPost && body.decode(r.Context()) != nil {
		// The workspace and feature checks passed. Only the error response
		// may proceed, through the rate limiter and before receipt lookup.
		prepareAuthorizationBody(r).afterAccess = true
		return true
	}
	// A document body is decoded here, once the caller is authenticated, so
	// its errors (413, 400) answer as such rather than as a refused peek.
	if !s.authDisabled && !s.decodeRequestDocumentBody(w, r) {
		return false
	}
	// AUTH_DISABLED previously skipped authorizeWorkspaceRequest entirely, so
	// team-scoped resourceAllowed checks must not block local/dev fixtures.
	// Settings readers apply their own row policy after the membership check.
	_, settingsRead := checkedSettingsReadMembership(r, workspace, userID)
	if ref, patch := teamSettingsPatchRef(r); patch && !s.authDisabled {
		return s.authorizeTeamSettingsPatch(w, r, ref)
	}
	// These point reads apply resource visibility in the same snapshot as
	// their payload, after the workspace checks above.
	var allowed bool
	if ref, ok := pointTriageReference(r); ok && s.pointRoute(r) {
		allowed = s.triagePointAuthorization(r, ref)
	} else {
		allowed = s.authDisabled || documentPoint || projectProgressHistoryRead(r) || settingsRead || s.resourceAllowed(r, workspace, userID)
	}
	if !deferredBodyError(r) && writeAuthorizationBodyError(w, r) {
		return false
	}
	if allowed {
		return true
	}
	if !writeResourceAuthorizationFailure(w, r, sourceErr...) {
		if r.URL.Path == "/api/issue-records/batch/delete" {
			writeError(w, http.StatusNotFound, "Issue not found")
			return false
		}
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
	}
	return false
}

// trashedReleasePipelineAdministrable applies the reference app's canAdministerPipeline to
// a deleted pipeline: members must own every team it belonged to.
func (s *server) trashedReleasePipelineAdministrable(r *http.Request, data domain.Bootstrap, role, userID string) bool {
	if role != "member" {
		return false
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	for _, item := range data.Trash {
		if len(parts) < 3 || item.ID != parts[2] {
			continue
		}
		var pipeline domain.ReleasePipeline
		if json.Unmarshal(item.Payload, &pipeline) != nil || len(pipeline.TeamIDs) == 0 {
			return false
		}
		for _, teamID := range pipeline.TeamIDs {
			if teamRole, err := s.store.TeamRole(r.Context(), data.Workspace.ID, teamID, userID); err != nil || teamRole != "owner" {
				return false
			}
		}
		return true
	}
	return false
}

func trashRestoreResourceType(data domain.Bootstrap, r *http.Request) string {
	if r.Method != http.MethodPost {
		return ""
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 4 || parts[0] != "api" || parts[1] != "trash" || parts[3] != "restore" {
		return ""
	}
	for _, item := range data.Trash {
		if item.ID == parts[2] {
			return item.ResourceType
		}
	}
	return ""
}

func featureForPath(path string) string {
	if strings.HasPrefix(path, "/api/agent") {
		return "ai-agent"
	}
	if strings.HasPrefix(path, "/api/loops") || strings.HasPrefix(path, "/api/loop-templates") || path == "/api/loop-config" {
		return "loops"
	}
	if (strings.HasPrefix(path, "/api/issues/") || strings.HasPrefix(path, "/api/issue-records/")) && strings.HasSuffix(path, "/loop-runs") {
		return "loops"
	}
	if strings.HasPrefix(path, "/api/issue-suggestions") ||
		(strings.Contains(path, "/suggestions") && (strings.HasPrefix(path, "/api/issues/") || strings.HasPrefix(path, "/api/issue-records/"))) {
		return "triage-intelligence"
	}
	if (strings.HasPrefix(path, "/api/issues/") || strings.HasPrefix(path, "/api/issue-records/")) && strings.HasSuffix(path, "/releases") {
		return "releases"
	}
	if path == "/api/pulse" || strings.HasPrefix(path, "/api/pulse/") {
		return "pulse"
	}
	for prefix, feature := range map[string]string{"/api/documents": "documents", "/api/customers": "customer-requests", "/api/customer-requests": "customer-requests", "/api/releases": "releases", "/api/release-pipelines": "releases", "/api/asks": "asks", "/api/initiatives": "initiatives", "/api/dashboards": "dashboards"} {
		if strings.HasPrefix(path, prefix) {
			return feature
		}
	}
	return ""
}

func adminOnlyRequest(r *http.Request) bool {
	path := r.URL.Path
	if chatIntegrationRequest(r) {
		parts := strings.Split(strings.Trim(path, "/"), "/")
		return !chatMemberRoute(r.Method, parts[4:])
	}
	if strings.HasPrefix(path, "/api/application-installations") {
		return true
	}
	if strings.HasPrefix(path, "/api/integrations/") && strings.HasSuffix(path, "/configure") {
		return true
	}
	// Connecting GitLab or replacing/rotating its access token handles a
	// workspace credential, so only administrators may do it.
	if (path == "/api/integrations/gitlab" && r.Method == http.MethodPut) || (strings.HasPrefix(path, "/api/integrations/gitlab/") && strings.Contains(path, "/token")) {
		return true
	}
	// The OAuth application members link GitLab through is a workspace
	// credential too (members may read its id and redirect URL).
	if strings.HasPrefix(path, "/api/integrations/gitlab/") && strings.HasSuffix(path, "/oauth-application") && r.Method != http.MethodGet && r.Method != http.MethodHead {
		return true
	}
	if path == "/api/workspace/agent-guidance" {
		return false
	}
	// Turning the pull/merge request import on, approving its repositories
	// and running it ("Sync now") are workspace settings; members read status.
	if path == "/api/reviews/import" && r.Method != http.MethodGet && r.Method != http.MethodHead {
		return true
	}
	if strings.Contains(path, "/members/") && !strings.Contains(path, "/teams/") || path == "/api/events" {
		return true
	}
	if strings.HasPrefix(path, "/api/workspace/") {
		return true
	}
	if strings.HasPrefix(path, "/api/oauth-applications") || strings.HasPrefix(path, "/api/project-statuses") {
		return true
	}
	// Git automations and target branches are team settings: their handlers
	// apply the team "Settings management" permission (team owners, or all
	// team members when allowed), matching /api/teams/{id}/settings.
	if strings.HasPrefix(path, "/api/identity-providers") || strings.HasPrefix(path, "/api/integration-deliveries") {
		return true
	}
	if strings.HasPrefix(path, "/api/webhooks") {
		return true
	}
	if strings.HasPrefix(path, "/api/workspaces/") && strings.Contains(path, "/deleted-teams") {
		return true
	}
	if strings.HasPrefix(path, "/api/workflows") || strings.HasPrefix(path, "/api/workflow-runs") {
		return true
	}
	if strings.HasPrefix(path, "/api/migrations") && r.Method != http.MethodGet && r.Method != http.MethodHead {
		return true
	}
	// Workspace configuration members can view but not change (the reference app: slas,
	// scheduleManagement, customers and integrationManagement are admin-only).
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if strings.HasPrefix(path, "/api/sla-rules") || path == "/api/sla-settings" || path == "/api/project-update-settings" || strings.HasPrefix(path, "/api/customer-statuses") || strings.HasPrefix(path, "/api/customer-tiers") {
			return true
		}
		if integrationConfigurationRequest(r) {
			return true
		}
	}
	// Release pipelines follow the reference app: any member may create one and pipeline
	// handlers allow admins or owners of every pipeline team to change it.
	// Reordering the workspace-wide list stays an admin operation.
	if path == "/api/release-pipelines/reorder" {
		return true
	}
	if strings.HasPrefix(path, "/api/workspaces/") && (r.Method == http.MethodPatch || r.Method == http.MethodDelete) && !strings.Contains(path, "/teams/") {
		return true
	}
	if strings.HasPrefix(path, "/api/workspaces/") && (strings.HasSuffix(path, "/cancel-deletion") || strings.HasSuffix(path, "/logo")) {
		return true
	}
	if path == "/api/scim/tokens" || strings.HasPrefix(path, "/api/scim/tokens/") {
		return true
	}
	// Members may read the GitHub App's status and link their own account.
	// The setup callback checks its signed state.
	if path == "/api/integrations/github-app/install" || path == "/api/integrations/github-app/available-installations" || path == "/api/integrations/github-app/installations" || strings.HasPrefix(path, "/api/integrations/github-app/installations/") {
		return true
	}
	// Environment owners may change their environment, so only creation is here.
	return r.Method == http.MethodPost && path == "/api/coding/environments" || r.Method == http.MethodPatch && path == "/api/coding/settings"
}

// integrationConfigurationRequest reports workspace integration connect,
// update and disconnect calls (PUT/DELETE /api/integrations/{provider},
// PATCH/DELETE /api/integrations/{provider}/{id}). OAuth callbacks, webhooks and
// connection tests are excluded; OAuth completion checks the admin role itself.
func integrationConfigurationRequest(r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "api" || parts[1] != "integrations" {
		return false
	}
	if len(parts) >= 4 && (parts[2] == "feishu" || parts[2] == "lark") && parts[3] == "chat" {
		return !chatMemberRoute(r.Method, parts[4:])
	}
	switch len(parts) {
	case 3:
		return r.Method == http.MethodPut || r.Method == http.MethodDelete
	case 4:
		switch parts[3] {
		case "webhook", "test", "oauth", "configure":
			return false
		}
		return r.Method == http.MethodPatch || r.Method == http.MethodDelete
	case 6:
		return r.Method == http.MethodDelete && parts[4] == "oauth" && parts[5] == "token"
	}
	return false
}

func chatIntegrationRequest(r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	return len(parts) >= 4 && parts[0] == "api" && parts[1] == "integrations" && chatProvider(parts[2]) && parts[3] == "chat"
}

// Only these routes delegate authorization to the owning team, initiative
// or signed-in account. New chat routes remain workspace-admin operations.
func chatMemberRoute(method string, path []string) bool {
	if method == http.MethodGet || method == http.MethodHead {
		return len(path) == 0 ||
			len(path) == 1 && path[0] == "chats" ||
			len(path) == 3 && path[0] == "identity" && path[1] == "oauth" && path[2] == "callback" ||
			len(path) == 3 && path[0] == "initiatives" && path[1] != "" && path[2] == "bindings" ||
			len(path) == 3 && path[0] == "projects" && path[1] != "" && path[2] == "groups"
	}
	switch {
	case len(path) == 1 && path[0] == "identity":
		return method == http.MethodDelete
	case len(path) == 2 && path[0] == "identity" && path[1] == "start":
		return method == http.MethodPost
	case len(path) == 1 && (path[0] == "bindings" || path[0] == "initiative-bindings"):
		return method == http.MethodPost
	case len(path) == 2 && (path[0] == "bindings" || path[0] == "initiative-bindings") && path[1] != "":
		return method == http.MethodDelete
	case len(path) == 3 && (path[0] == "bindings" || path[0] == "initiative-bindings") && path[1] != "" && path[2] == "revoke":
		return method == http.MethodPost
	}
	return false
}

func permissionForRequest(r *http.Request) string {
	// The join link is a credential: reading, rotating and disabling it all
	// need the same invite permission, GET included.
	if workspaceInviteLinkPath(r.URL.Path) {
		return "invite"
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return ""
	}
	path := r.URL.Path
	switch {
	case path == "/api/workspace/agent-guidance":
		return "agentGuidance"
	case strings.Contains(path, "/invitations"):
		return "invite"
	case strings.HasPrefix(path, "/api/workspaces/") && strings.HasSuffix(path, "/teams") && r.Method == http.MethodPost:
		return "team"
	case strings.HasPrefix(path, "/api/labels"), strings.HasPrefix(path, "/api/label-groups"), strings.Contains(path, "/labels/") || strings.HasSuffix(path, "/labels"):
		return "label"
	case strings.HasPrefix(path, "/api/issue-templates"), strings.HasPrefix(path, "/api/project-templates"), strings.HasPrefix(path, "/api/document-templates"), strings.Contains(path, "/templates/") || strings.HasSuffix(path, "/templates"):
		return "template"
	case strings.HasPrefix(path, "/api/api-keys"):
		return "apiKey"
	case strings.HasPrefix(path, "/api/initiatives"):
		return "initiative"
	case strings.HasPrefix(path, "/api/loops"):
		return "loop"
	case strings.HasPrefix(path, "/api/imports"), strings.HasPrefix(path, "/api/migrations"):
		return "import"
	case strings.HasPrefix(path, "/api/teams/") && (strings.Contains(path, "/resources") || strings.Contains(path, "/resource-sections")):
		return "pinnedView"
	default:
		return ""
	}
}

func workspaceInviteLinkPath(path string) bool {
	return strings.HasPrefix(path, "/api/workspaces/") && strings.HasSuffix(strings.TrimRight(path, "/"), "/invite-link")
}

func workspacePermissionAllows(settings domain.WorkspaceSettings, permission, role string) bool {
	if role == "app" && slices.Contains([]string{"initiative", "label", "template"}, permission) {
		role = "member"
	}
	if role == "guest" {
		return false
	}
	value := "admins"
	switch permission {
	case "invite":
		value = settings.InvitePermission
	case "team":
		value = settings.TeamCreatePermission
	case "label":
		value = settings.LabelPermission
	case "template":
		value = settings.TemplatePermission
	case "apiKey":
		value = settings.APIKeyPermission
	case "initiative":
		value = settings.InitiativePermission
		if value == "" {
			value = "members"
		}
	case "loop":
		value = settings.LoopPermission
		if value == "" {
			value = "members"
		}
	case "agentGuidance":
		value = settings.AgentGuidancePermission
		if value == "" {
			value = "admins"
		}
	case "import":
		value = settings.ImportPermission
		if value == "" {
			value = "admins"
		}
	case "pinnedView":
		value = settings.PinnedViewPermission
		if value == "" {
			value = "members"
		}
	}
	return roleSatisfiesWorkspacePermission(role, value)
}

// roleSatisfiesWorkspacePermission implements the LS-0764 matrix:
// members | owners_and_admins | owners | admins (+ legacy everyone / admins_only).
func roleSatisfiesWorkspacePermission(role, value string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "members", "everyone", "user":
		return role == "member" || role == "admin" || role == "owner"
	case "owners_and_admins", "admins":
		return role == "admin" || role == "owner"
	case "owners":
		return role == "owner"
	case "admins_only":
		return role == "admin"
	default:
		return role == "admin" || role == "owner"
	}
}

func teamManagementRequest(r *http.Request) bool {
	path := r.URL.Path
	return (strings.HasPrefix(path, "/api/workspaces/") && strings.Contains(path, "/teams/") || strings.HasPrefix(path, "/api/teams/")) && r.Method != http.MethodGet
}

func teamIDFromWorkspacePath(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 3 && parts[1] == "teams" {
		return parts[2]
	}
	if len(parts) >= 5 && parts[1] == "workspaces" && parts[3] == "teams" {
		return parts[4]
	}
	return ""
}

func guestRestrictedPath(path string) bool {
	return strings.HasPrefix(path, "/api/pulse/") || strings.HasPrefix(path, "/api/custom-emojis") || strings.HasPrefix(path, "/api/initiatives") || strings.HasPrefix(path, "/api/customers") || strings.HasPrefix(path, "/api/customer-requests") || strings.HasPrefix(path, "/api/views") || strings.HasPrefix(path, "/api/analytics") || strings.HasPrefix(path, "/api/dashboards")
}

func (s *server) resourceAllowed(r *http.Request, workspace string, userID string) bool {
	if documentTrashRestoreID(r) != "" {
		// The document writer checks the actor and the trash entry together.
		return true
	}
	if allowed, handled := s.projectPointAuthorization(r, workspace, userID); handled {
		return allowed
	}
	if _, _, ok := recordAccessRoute(r); ok {
		result := s.requestResourceRead(r, workspace, userID)
		defer result.releaseUnscoped()
		noteAuthorizationError(r, result.err)
		return result.err == nil && result.allowed
	}
	return s.resourceAllowedLegacy(r, workspace, userID)
}

func (s *server) resourceAllowedLegacy(r *http.Request, workspace string, userID string) bool {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/similar") && r.Context().Value(issueReadSnapshotKey{}) != nil {
		if parts, ok := scaleEscapedRouteParts(r, "/api/issue-records/{id}/similar"); ok {
			visible, err := s.readPagedIssueVisibility(r, parts[2])
			noteAuthorizationError(r, err)
			return err == nil && visible
		}
	}
	if (r.URL.Path == "/api/workspace/preferences" || r.URL.Path == "/api/reviews") && r.Context().Value(issueReadSnapshotKey{}) != nil {
		return true // The snapshot already checked active membership for these reads.
	}
	if syncReadRequest(r) || scaleReadRequest(r) || s.notificationStateReadRequest(r) || draftRecordReadRequest(r) && r.Context().Value(issueReadSnapshotKey{}) != nil {
		return true // Sync handlers resolve and validate AccessContext per batch.
	}
	if _, matched := scaleEscapedRouteParts(r, "/api/teams/{id}/default-favorites"); matched {
		teamID := s.store.ResolveTeamID(workspace, teamIDFromWorkspacePath(r.URL.Path))
		data, access, err := s.requestIssueQueryAccess(r)
		if err != nil {
			noteAuthorizationError(r, err)
			return false
		}
		// A team setting: workspace admins manage it for private teams they have not joined.
		return slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) && (access.Admin || access.WorkspaceAdmin || slices.Contains(access.VisibleTeamIDs, teamID))
	}
	// The pull/merge request import is a workspace setting, not a review:
	// "import" is not a review id, so the per-review team check must not see
	// it. Active members and admins read its status; changing or running it
	// is admin-only (adminOnlyRequest). Guests do not see it.
	if r.URL.Path == "/api/reviews/import" {
		data, ok := s.store.WorkspaceSettingsMetadata(workspace)
		if !ok {
			return false
		}
		role, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, userID)
		noteAuthorizationError(r, err)
		return err == nil && status == "active" && role != "guest"
	}
	listRead := r.Method == http.MethodGet || r.Method == http.MethodHead
	reviewList := listRead && r.URL.Path == "/api/reviews"
	legacyListRead := listRead && r.URL.Path == "/api/search/filter-suggestions"
	if r.URL.Path == "/api/workspace/preferences" || reviewList || draftRecordReadRequest(r) || !s.store.BoundedMetadataEnabled() && (draftRecordWriteRequest(r) || legacyListRead) {
		// The handlers decide resource visibility from their own projection.
		data, ok := s.store.WorkspaceSettingsMetadata(workspace)
		if !ok {
			return false
		}
		_, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, userID)
		noteAuthorizationError(r, err)
		return err == nil && status == "active"
	}
	if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/notifications/") && len(strings.Split(strings.Trim(r.URL.Path, "/"), "/")) == 3 {
		_, err := s.store.NotificationRecord(r.Context(), workspace, userID, strings.TrimPrefix(r.URL.Path, "/api/notifications/"))
		noteAuthorizationRecordError(r, err)
		return err == nil
	}
	// Bootstrap performs the viewer projection itself. Repeating it here loads
	// every issue and discussion once before the handler loads them again.
	if r.URL.Path == "/api/bootstrap" || s.ownedIssueBootstrap(r) {
		return true
	}
	// The collection has no resource in its path. Workspace membership and
	// credential scope were checked above; the list checks each task's anchor.
	if r.URL.Path == "/api/agent-tasks" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return true
	}
	// So do the detail of an issue-anchored task (or coding session) and the
	// activities posted to it: their handlers check the task and its issue
	// with scoped reads.
	if allowed, handled := s.legacyAgentTaskDetailAuthorization(r, workspace); handled {
		return allowed
	}
	if r.URL.Path == "/api/sync/changes" {
		return true
	}
	// Pulse handlers check visibility per update from the shared feed index
	// and summaries are read by recipient; no workspace projection is needed.
	if strings.HasPrefix(r.URL.Path, "/api/pulse/") {
		return true
	}
	// Loop handlers check loop permissions themselves; the request needs an
	// active membership only, not a projected workspace (the run page polls).
	if r.URL.Path == "/api/loops" || strings.HasPrefix(r.URL.Path, "/api/loops/") {
		data, ok := s.store.WorkspaceSettingsMetadata(workspace)
		if !ok {
			return false
		}
		_, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, userID)
		noteAuthorizationError(r, err)
		return err == nil && status == "active"
	}
	if s.store.BoundedMetadataEnabled() && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/api/search/filter-suggestions" {
		_, _, err := s.requestIssueQueryAccess(r)
		noteAuthorizationError(r, err)
		return err == nil
	}
	if allowed, handled := s.boundedHotCollectionAuthorization(r, workspace, userID); handled {
		return allowed
	}
	if s.pointRoute(r) && recentPointRequest(r) {
		return true // The body names the resource, after the workspace membership check.
	}
	if boundedIssueAuthorizationRequest(r) {
		_, _, err := s.requestIssueQueryAccess(r)
		noteAuthorizationError(r, err)
		return err == nil
	}
	if allowed, handled := s.boundedIssueLabelPointAuthorization(r, workspace, userID); handled {
		return allowed
	}
	if allowed, handled := s.boundedPointResourceAuthorization(r, workspace, userID); handled {
		return allowed
	}
	if allowed, handled := s.boundedTeamResourceAuthorization(r, workspace, userID); handled {
		return allowed
	}
	if boundedSettingsDeletionRequest(r) {
		data, access, err := s.requestIssueQueryAccess(r)
		if err != nil {
			noteAuthorizationError(r, err)
			return false
		}
		teamID := s.store.ResolveTeamID(workspace, teamIDFromWorkspacePath(r.URL.Path))
		if teamID == "" {
			return true
		}
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) && !slices.Contains(key.TeamIDs, teamID) {
			return false
		}
		// Labels and statuses are team settings, which admins manage without joining.
		return slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) && (access.Admin || access.WorkspaceAdmin || slices.Contains(access.VisibleTeamIDs, teamID))
	}
	// Notifications are per-recipient records, and realtime routes check every
	// payload against the viewer's access themselves. Neither reads the
	// viewer's workspace projection below, which copies every project,
	// document and trash entry of the workspace (tens of MiB in a large one)
	// on each poll. authorizeWorkspaceRequest has checked the active membership.
	if parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/"); len(parts) >= 2 && (parts[1] == "notifications" || parts[1] == "realtime") {
		if parts[1] == "notifications" && len(parts) >= 3 && parts[2] != "batch" {
			metadata, ok := s.store.WorkspaceSettingsMetadata(workspace)
			if !ok {
				return false
			}
			_, err := s.store.NotificationRecord(r.Context(), metadata.Workspace.URLKey, userID, parts[2])
			noteAuthorizationRecordError(r, err)
			return err == nil
		}
		return true
	}
	if allowed, handled := s.boundedMembershipAuthorization(r, workspace, userID); handled {
		return allowed
	}
	if allowed, handled := s.boundedTeamMembershipAuthorization(r, workspace, userID); handled {
		return allowed
	}
	if allowed, handled := s.boundedEmptyLegacyIssueDenial(r, workspace); handled {
		return allowed
	}
	var data domain.Bootstrap
	var ok bool
	var err error
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if s.store.BoundedMetadataEnabled() {
		// A summary probe defers its decode error until the project is visible.
		if body := projectRecordAuthorizationBody(r, parts); body != nil && !peekRequestJSON(r, body) {
			if deferredBodyError(r) && len(parts) == 3 && parts[1] == "projects" && s.boundedPointResourceDecision(r, workspace, userID, "projects", parts[2]) {
				prepareAuthorizationBody(r).afterAccess = false
			}
			return false
		}
	}
	if selected, readErr, handled := s.projectRecordAuthorizationMetadata(r, workspace, userID); handled {
		data, err, ok = selected, readErr, readErr == nil
	} else if selected, readErr, handled := s.documentHistoryAuthorization(r, workspace, userID); handled {
		data, err, ok = selected, readErr, readErr == nil
	} else if selected, readErr, handled := s.documentAuthorizationMetadata(r, workspace, userID, false); handled {
		data, err, ok = selected, readErr, readErr == nil
	} else if isIssueRecordsRequest(r) {
		data, err = s.issueRecordAuthorizationData(r)
		ok = err == nil
	} else if !s.store.BoundedMetadataEnabled() && r.Method == http.MethodPost && len(parts) == 4 && parts[1] == "teams" && parts[3] == "recurring-issues" {
		// Creation validates its targets after decoding. Authorization here
		// needs only the viewer's team settings access.
		data, err = s.store.LegacyIssueViewerPolicy(r.Context(), workspace, userID)
		ok = err == nil
	} else {
		// With bounded metadata, the reviewed readers decide every shape that
		// has one; the remaining shapes keep the literal projection below.
		if allowed, handled := s.boundedFallbackAuthorization(r, workspace, userID); handled {
			return allowed
		}
		// The viewer's whole projection: bounded by the projection gate (projection_gate.go).
		if !acquireProjection(r) {
			return false
		}
		repo := s.store
		if repo.BoundedMetadataEnabled() {
			repo, err = s.legacyColdAuthorizationRepository(r, true)
			if err != nil {
				noteAuthorizationError(r, err)
				return false
			}
		}
		// Draft saves check membership here. The handler checks ownership,
		// and draftRecordValidator projects current references with the
		// credential's scope after decoding the body on this same facade.
		if route, cold := scaleColdAuthorizationRoute(r); cold && s.store.BoundedMetadataEnabled() &&
			(route.writer == "draft.created" || route.writer == "draft.updated") {
			data, err = repo.LegacyIssueViewerPolicy(r.Context(), workspace, userID)
		} else {
			data, err = repo.PagedWorkspaceMetadata(r.Context(), workspace, userID)
		}
		ok = err == nil
	}
	if err != nil || !ok {
		noteAuthorizationError(r, err)
		return false
	}
	if read, _ := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead); read.HasPointPolicy() && read.ResolvedPathID != "" {
		parts[2] = read.ResolvedPathID
	}
	documentCommentWrite := len(parts) >= 5 && parts[1] == "documents" && parts[3] == "comments" && (r.Method == http.MethodPatch || r.Method == http.MethodDelete)
	if r.Method == http.MethodPatch && len(parts) == 3 && parts[1] == "documents" && s.store.BoundedMetadataEnabled() {
		// The update handler refuses an edit this viewer cannot make before it
		// takes the workspace write lock (updateDocument).
		handOffMetadata(r, documentWriteMetadataKey{}, workspace, userID, data)
	}
	headerOnly := s.store.DocumentCheckpointRecoveryEnabled() && documentPointRead(r)
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !isIssueRecordsRequest(r) && !resourcePreferenceRequest(r) && !documentCommentWrite && !headerOnly {
		// Below, the projection is only read: a read handler may take it
		// instead of building the same one again (request_metadata.go).
		// Writes rebuild it, since they read the state around their change.
		handOffPagedMetadata(r, workspace, userID, data)
	}
	legacyReleaseEdit := r.Method == http.MethodPut && len(parts) == 4 && parts[1] == "issues" && parts[3] == "releases"
	if resourcePreferenceRequest(r) || legacyReleaseEdit {
		// The filter removes rows in place. The copy handed to updateDocument
		// keeps the rows that decide the document's role.
		data.Teams, data.TeamMembers, data.TeamSettings = slices.Clone(data.Teams), slices.Clone(data.TeamMembers), maps.Clone(data.TeamSettings)
		filterBootstrapForAPIKey(&data, r)
	}
	if !deferredBodyError(r) && authorizationBodyError(r) != nil {
		return false
	}
	if len(parts) > 1 && parts[1] == "issue-records" {
		parts[1] = "issues"
	}
	if documentCommentWrite {
		comment, readErr := s.store.ResourceComment(r.Context(), data.Workspace.URLKey, parts[2], parts[4])
		if readErr != nil {
			noteAuthorizationRecordError(r, readErr)
			return false
		}
		data.Comments[parts[2]] = []domain.Comment{comment}
	}
	// teamRowAllowed covers a team's settings and members; teamAllowed its
	// content (issues, projects, documents, views...). They differ only for a
	// workspace admin outside a private team:, the admin manages
	// the team without joining but reads or adds content only as a member.
	teamRowAllowed := func(teamID string) bool {
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) && !slices.Contains(key.TeamIDs, teamID) {
			return false
		}
		return slices.ContainsFunc(data.Teams, func(item domain.Team) bool { return item.ID == teamID })
	}
	// keyTeamOK is the API key's team restriction alone, which person-level
	// grants (creator, owner, explicit grants) never widen.
	keyTeamOK := func(teamID string) bool {
		key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
		return !ok || !apiKeyTeamRestrictionSelected(key) || slices.Contains(key.TeamIDs, teamID)
	}
	teamAllowed := func(teamID string) bool {
		if !teamRowAllowed(teamID) {
			return false
		}
		return s.authDisabled || teamContentVisible(data, teamID)
	}
	issueAllowed := func(issueID string) bool {
		if isIssueRecordsRequest(r) {
			return slices.ContainsFunc(data.Issues, func(item domain.Issue) bool {
				return issueAnswersTo(item, issueID) && keyTeamOK(item.Team.ID) && (teamAllowed(item.Team.ID) || issueRole(s, data, item) != "none")
			})
		}
		visible, err := s.readPagedIssueVisibility(r, issueID)
		noteAuthorizationError(r, err)
		return visible
	}
	// Project and initiative paths take an id or a slug (GET /api/projects/{id}
	// accepts a current, stale-prefix or legacy slug); the record it names is checked.
	projectAllowed := func(projectID string) bool {
		index := domain.ProjectIndexBySlugRef(data.Projects, projectID)
		if index < 0 {
			return false
		}
		item := data.Projects[index]
		return len(item.TeamIDs) == 0 || slices.ContainsFunc(item.TeamIDs, teamAllowed)
	}
	initiativeAllowed := func(initiativeID string) bool {
		index := domain.InitiativeIndexBySlugRef(data.Initiatives, initiativeID)
		return index >= 0 && func(item domain.Initiative) bool {
			if item.LeadTeamID != "" && !teamAllowed(item.LeadTeamID) {
				return false
			}
			if len(item.ProjectIDs) == 0 && len(item.ContributingTeamIDs) == 0 && item.LeadTeamID == "" {
				return data.ViewerRole != "guest"
			}
			if item.LeadTeamID != "" && teamAllowed(item.LeadTeamID) {
				return true
			}
			if slices.ContainsFunc(item.ContributingTeamIDs, teamAllowed) {
				return true
			}
			return slices.ContainsFunc(item.ProjectIDs, projectAllowed)
		}(data.Initiatives[index])
	}
	viewAllowed := func(viewID string) bool {
		return slices.ContainsFunc(data.SavedViews, func(item domain.SavedView) bool {
			if item.ID != viewID && item.SlugID != viewID {
				return false
			}
			if item.Scope == "personal" {
				// A restricted key reaches its owner's personal view only
				// when the project the view is bound to lies within the
				// key's teams; sessions and unrestricted keys are unchanged.
				if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) && item.ProjectID != "" && !projectAllowed(item.ProjectID) {
					return false
				}
				return item.OwnerID == userID || workspaceAdminRole(data.ViewerRole)
			}
			if item.Scope == "team" && item.TeamID != "" && !teamAllowed(item.TeamID) {
				return false
			}
			return item.ProjectID == "" || projectAllowed(item.ProjectID)
		})
	}
	dashboardAllowed := func(dashboardID string) bool {
		items := settingCollection[domain.Dashboard](data, dashboardsSettingsKey)
		return slices.ContainsFunc(items, func(item domain.Dashboard) bool {
			return item.ID == dashboardID && dashboardVisible(data, userID, item)
		})
	}
	cycleAllowed := func(cycleID string) bool {
		return slices.ContainsFunc(data.Cycles, func(item domain.Cycle) bool { return item.ID == cycleID && teamAllowed(item.TeamID) })
	}
	customerAllowed := func(customerID string) bool {
		// Customer records are workspace-level, but guests and API keys scoped to
		// teams must not access customer data outside their visible issues.
		if data.ViewerRole == "guest" {
			return false
		}
		return slices.ContainsFunc(data.Customers, func(item domain.Customer) bool { return item.ID == customerID })
	}
	// A request may be referenced to a customer, issue and project the caller can see; requests
	// without a customer ("Unknown customer") only need a non-guest caller.
	customerRequestTargetsAllowed := func(input customerRequestInput) bool {
		if data.ViewerRole == "guest" {
			return false
		}
		if id := trimmedValue(input.CustomerID); id != "" && !customerAllowed(id) {
			return false
		}
		if input.IssueID != nil && *input.IssueID != "" && !issueAllowed(*input.IssueID) {
			return false
		}
		return input.ProjectID == nil || *input.ProjectID == "" || projectAllowed(*input.ProjectID)
	}
	customerRequestAllowed := func(requestID string) bool {
		return slices.ContainsFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool {
			if item.ID != requestID || item.CustomerID == "" && data.ViewerRole == "guest" || item.CustomerID != "" && !customerAllowed(item.CustomerID) {
				return false
			}
			if item.IssueID != "" && !issueAllowed(item.IssueID) {
				return false
			}
			if item.ProjectID != "" && !projectAllowed(item.ProjectID) {
				return false
			}
			return true
		})
	}
	askAllowed := func(askID string) bool {
		return slices.ContainsFunc(data.Asks, func(item domain.Ask) bool {
			return item.ID == askID && (item.TeamID == "" || teamAllowed(item.TeamID))
		})
	}
	pipelineAllowed := func(pipelineID string) bool {
		return slices.ContainsFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool {
			return item.ID == pipelineID && (len(item.TeamIDs) == 0 || slices.ContainsFunc(item.TeamIDs, keyTeamOK))
		})
	}
	// The key of a change has to name every team of the pipeline. The bounded
	// reader (boundedPipelineChangeAllowed) also sees the teams that this
	// projection hides from the viewer.
	pipelineChangeAllowed := func(pipelineID string) bool {
		return !slices.ContainsFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool {
			return item.ID == pipelineID && slices.ContainsFunc(item.TeamIDs, func(teamID string) bool { return !keyTeamOK(teamID) })
		})
	}
	releaseAllowed := func(releaseID string) bool {
		return slices.ContainsFunc(data.Releases, func(item domain.Release) bool {
			return item.ID == releaseID && (item.PipelineID == "" || pipelineAllowed(item.PipelineID))
		})
	}
	releaseMutationAllowed := func(input releaseInput) bool {
		if input.PipelineID != nil && strings.TrimSpace(*input.PipelineID) != "" && !pipelineAllowed(strings.TrimSpace(*input.PipelineID)) {
			return false
		}
		if input.ProjectIDs != nil && slices.ContainsFunc(*input.ProjectIDs, func(id string) bool { return strings.TrimSpace(id) != "" && !projectAllowed(strings.TrimSpace(id)) }) {
			return false
		}
		if input.IssueIDs != nil && slices.ContainsFunc(*input.IssueIDs, func(id string) bool { return strings.TrimSpace(id) != "" && !issueAllowed(strings.TrimSpace(id)) }) {
			return false
		}
		return true
	}
	pipelineMutationAllowed := func(input releasePipelineInput) bool {
		return input.TeamIDs == nil || !slices.ContainsFunc(*input.TeamIDs, func(id string) bool { return strings.TrimSpace(id) != "" && !teamAllowed(strings.TrimSpace(id)) })
	}
	knownPerson := func(id string) bool {
		if read, _ := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead); read.HasPointPolicy() {
			return slices.ContainsFunc(data.Users, func(user domain.User) bool { return user.ID == id })
		}
		known, err := s.workspacePersonKnown(r.Context(), workspace, data.Users, id)
		noteAuthorizationError(r, err)
		return known
	}
	reviewReferenceAllowed := func(id string) bool {
		visible, err := s.preferenceReviewVisible(r, id)
		noteAuthorizationError(r, err)
		return visible
	}
	mutationAllowed := func(input domain.IssueUpdateInput) bool {
		if input.TeamID != nil && *input.TeamID != "" && !teamAllowed(*input.TeamID) {
			return false
		}
		if input.ProjectID != nil && *input.ProjectID != "" && !projectAllowed(*input.ProjectID) {
			return false
		}
		if input.CycleID != nil && *input.CycleID != "" && !slices.ContainsFunc(data.Cycles, func(item domain.Cycle) bool { return item.ID == *input.CycleID }) {
			return false
		}
		if input.AssigneeID != nil && *input.AssigneeID != "" && !knownPerson(*input.AssigneeID) {
			return false
		}
		if input.ParentID != nil && *input.ParentID != "" && !issueAllowed(*input.ParentID) {
			return false
		}
		return true
	}
	projectMutationAllowed := func(input domain.ProjectMutationInput) bool {
		if slices.ContainsFunc(input.TeamIDs, func(id string) bool { return !teamAllowed(id) }) || slices.ContainsFunc(input.DependencyIDs, func(id string) bool { return !projectAllowed(id) }) {
			return false
		}
		// The viewer's directory leaves removed people out; the write decides
		// whether naming one keeps a reference (allowed) or adds one (400).
		if input.LeadID != nil && *input.LeadID != "" && !knownPerson(*input.LeadID) {
			return false
		}
		if slices.ContainsFunc(input.MemberIDs, func(id string) bool {
			return !knownPerson(id)
		}) || slices.ContainsFunc(input.Initiatives, func(id string) bool {
			return !slices.ContainsFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id })
		}) || slices.ContainsFunc(input.Customers, func(id string) bool {
			return !slices.ContainsFunc(data.Customers, func(item domain.Customer) bool { return item.ID == id })
		}) {
			return false
		}
		return true
	}
	resourceReferenceAllowed := func(kind, id string) bool {
		kind = strings.ToLower(strings.TrimSpace(kind))
		switch kind {
		case "issue":
			return issueAllowed(id)
		case "team":
			return teamAllowed(id) && slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == id && team.RetiredAt == nil })
		case "label":
			return slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == id && label.ArchivedAt == nil })
		case "release_pipeline":
			return pipelineAllowed(id)
		case "review":
			if resourcePreferenceRequest(r) {
				return reviewReferenceAllowed(id)
			}
			return slices.ContainsFunc(data.Reviews, func(review domain.CodeReview) bool {
				return (review.ID == id || review.SlugID == id) && (len(review.IssueIDs) == 0 || slices.ContainsFunc(review.IssueIDs, issueAllowed))
			})
		case "project":
			return projectAllowed(id)
		case "initiative":
			return initiativeAllowed(id)
		case "view":
			return viewAllowed(id)
		case "dashboard":
			return dashboardAllowed(id)
		case "cycle":
			return cycleAllowed(id)
		case "release":
			return releaseAllowed(id)
		case "document":
			return slices.ContainsFunc(data.Documents, func(item domain.Document) bool {
				return (item.ID == id || item.SlugID == id) && s.requestDocumentRole(r.Context(), data, item) != "none" && !apiKeyDocumentOutsideScope(r, data, item)
			})
		case "customer":
			return customerAllowed(id)
		case "customer_request":
			return customerRequestAllowed(id)
		case "ask":
			return askAllowed(id)
		default:
			return false
		}
	}
	if len(parts) < 2 {
		return true
	}
	switch parts[1] {
	case "issues":
		if len(parts) == 2 && r.Method == http.MethodPost {
			var input domain.IssueCreateInput
			if !peekRequestJSON(r, &input) {
				return false
			}
			if input.TeamID != "" && !teamAllowed(input.TeamID) || input.ParentID != nil && !issueAllowed(*input.ParentID) {
				return false
			}
			return mutationAllowed(domain.IssueUpdateInput{ProjectID: input.ProjectID, CycleID: input.CycleID, AssigneeID: input.AssigneeID})
		}
		if len(parts) < 3 {
			return true
		}
		if parts[2] == "batch" {
			var input domain.BatchIssueUpdateInput
			if len(parts) == 4 && parts[3] == "delete" {
				input.IssueIDs, _ = issueAuthorizationReferences(r, parts)
			} else if !peekStrictRequestJSON(r, &input) {
				return false
			}
			if slices.ContainsFunc(input.IssueIDs, func(id string) bool { return !issueAllowed(id) }) {
				return false
			}
			if isIssueRecordsRequest(r) && slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool {
				denied := slices.Contains(input.IssueIDs, issue.ID) && issuePermissionRank(issueRole(s, data, issue)) < issuePermissionRank("editor")
				if denied && len(parts) == 4 && parts[3] == "delete" && len(input.IssueIDs) > 1 && store.IssueDeleteAncestorLimit(data.Issues, issue) {
					noteAuthorizationError(r, store.ErrIssueDeleteAncestors)
				}
				return denied
			}) {
				return false
			}
			return mutationAllowed(input.Update)
		}
		if !issueAllowed(parts[2]) {
			return false
		}
		issueIndex := slices.IndexFunc(data.Issues, func(item domain.Issue) bool { return issueAnswersTo(item, parts[2]) })
		if issueIndex < 0 {
			return false
		}
		issue := data.Issues[issueIndex]
		roleRank := issuePermissionRank(issueRole(s, data, issue))
		if len(parts) >= 4 && parts[3] == "comment-actions" {
			return roleRank >= issuePermissionRank("editor")
		}
		canComment := canCommentIssue(data, issue, roleRank)
		// Issue collaborators need at least commenter access to mutate a
		// discussion. Viewers may still read the issue and its comments, but
		// cannot create, edit, or delete comments or reactions.
		if len(parts) >= 4 && parts[3] == "comments" {
			if len(parts) == 4 && r.Method == http.MethodPost {
				return canComment
			}
			if len(parts) >= 5 {
				if len(parts) == 6 && parts[5] == "reactions" && r.Method == http.MethodPost {
					return canComment
				}
				commentIndex := slices.IndexFunc(data.Comments[parts[2]], func(comment domain.Comment) bool { return comment.ID == parts[4] })
				if commentIndex < 0 {
					return false
				}
				if r.Method == http.MethodPatch || r.Method == http.MethodDelete {
					comment := data.Comments[parts[2]][commentIndex]
					return roleRank >= issuePermissionRank("editor") || comment.User.ID == userID
				}
			}
		}
		if len(parts) >= 4 && parts[3] == "suggestions" && r.Method != http.MethodGet {
			return roleRank >= issuePermissionRank("editor")
		}
		// Adding, editing and removing an attachment or a link take the same edit access.
		if len(parts) >= 4 && parts[3] == "attachments" && (r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
			return roleRank >= issuePermissionRank("editor")
		}
		if len(parts) >= 4 && (parts[3] == "links" || parts[3] == "link-attachments") && r.Method == http.MethodPost {
			return roleRank >= issuePermissionRank("editor")
		}
		if len(parts) >= 4 && parts[3] == "relations" {
			if roleRank < issuePermissionRank("editor") {
				return false
			}
			if r.Method == http.MethodPost {
				var input domain.RelationCreateInput
				return peekRequestJSON(r, &input) && issueAllowed(input.RelatedIssueID)
			}
			return true
		}
		if len(parts) >= 4 && parts[3] == "releases" && r.Method == http.MethodPut {
			if roleRank < issuePermissionRank("editor") {
				return false
			}
			var input issueReleasesInput
			return peekRequestJSON(r, &input) && !slices.ContainsFunc(input.ReleaseIDs, func(id string) bool { return !releaseAllowed(id) })
		}
		if len(parts) >= 4 && (parts[3] == "reminders" || parts[3] == "loop-runs") && r.Method == http.MethodPost {
			return roleRank >= issuePermissionRank("editor")
		}
		if len(parts) == 3 && r.Method == http.MethodDelete {
			return roleRank >= issuePermissionRank("editor")
		}
		if r.Method == http.MethodPatch {
			if issueIndex := slices.IndexFunc(data.Issues, func(item domain.Issue) bool { return issueAnswersTo(item, parts[2]) }); issueIndex >= 0 && issuePermissionRank(issueRole(s, data, data.Issues[issueIndex])) < issuePermissionRank("editor") {
				return false
			}
			var input domain.IssueUpdateInput
			if len(parts) == 3 {
				return peekStrictRequestJSON(r, &input) && mutationAllowed(input)
			}
			return peekRequestJSON(r, &input) && mutationAllowed(input)
		}
		return true
	case "projects":
		if r.Method == http.MethodPost && len(parts) == 2 {
			var input domain.ProjectMutationInput
			if !peekRequestJSON(r, &input) {
				return false
			}
			return projectMutationAllowed(input)
		}
		if len(parts) < 3 {
			return true
		}
		if !projectAllowed(parts[2]) {
			return false
		}
		if len(parts) >= 4 && parts[3] == "relations" && r.Method == http.MethodPost {
			var input domain.ProjectRelation
			return peekRequestJSON(r, &input) && projectAllowed(input.RelatedProjectID)
		}
		if len(parts) >= 5 && parts[3] == "relations" {
			return slices.ContainsFunc(data.ProjectRelations, func(relation domain.ProjectRelation) bool {
				return relation.ID == parts[4] && relation.ProjectID == parts[2] && projectAllowed(relation.RelatedProjectID)
			})
		}
		if r.Method == http.MethodPatch {
			var input domain.ProjectMutationInput
			return peekRequestJSON(r, &input) && projectMutationAllowed(input)
		}
		return true
	case "initiatives":
		if len(parts) == 2 && r.Method == http.MethodPost {
			var input domain.InitiativeMutationInput
			if data.ViewerRole == "guest" || !peekRequestJSON(r, &input) {
				return false
			}
			return (input.LeadTeamID == nil || *input.LeadTeamID == "" || teamAllowed(*input.LeadTeamID)) &&
				(input.ContributingTeamIDs == nil || !slices.ContainsFunc(*input.ContributingTeamIDs, func(id string) bool { return !teamAllowed(id) })) &&
				(input.ProjectIDs == nil || !slices.ContainsFunc(*input.ProjectIDs, func(id string) bool { return !projectAllowed(id) })) &&
				(input.ParentInitiativeIDs == nil || !slices.ContainsFunc(*input.ParentInitiativeIDs, func(id string) bool { return !initiativeAllowed(id) }))
		}
		if len(parts) < 3 {
			return data.ViewerRole != "guest"
		}
		if !initiativeAllowed(parts[2]) {
			return false
		}
		if len(parts) >= 4 && parts[3] == "relations" && r.Method == http.MethodPost {
			var input domain.InitiativeRelation
			return peekRequestJSON(r, &input) && initiativeAllowed(input.RelatedInitiativeID)
		}
		if len(parts) >= 5 && parts[3] == "relations" {
			return slices.ContainsFunc(data.InitiativeRelations, func(relation domain.InitiativeRelation) bool {
				return relation.ID == parts[4] && relation.InitiativeID == parts[2] && initiativeAllowed(relation.RelatedInitiativeID)
			})
		}
		if r.Method == http.MethodPatch {
			var input domain.InitiativeMutationInput
			if !peekRequestJSON(r, &input) {
				return false
			}
			if input.LeadTeamID != nil && *input.LeadTeamID != "" && !teamAllowed(*input.LeadTeamID) {
				return false
			}
			if input.ContributingTeamIDs != nil && slices.ContainsFunc(*input.ContributingTeamIDs, func(id string) bool { return !teamAllowed(id) }) {
				return false
			}
			if input.ParentInitiativeIDs != nil && slices.ContainsFunc(*input.ParentInitiativeIDs, func(id string) bool { return !initiativeAllowed(id) }) {
				return false
			}
			if input.ProjectIDs != nil && slices.ContainsFunc(*input.ProjectIDs, func(id string) bool { return !projectAllowed(id) }) {
				return false
			}
		}
		return true
	case "views":
		if len(parts) == 2 && r.Method == http.MethodPost {
			if data.ViewerRole == "guest" {
				return false
			}
			var input domain.SavedViewMutationInput
			if !peekRequestJSON(r, &input) {
				return false
			}
			if input.TeamID != nil && *input.TeamID != "" && !teamAllowed(*input.TeamID) {
				return false
			}
			if input.ProjectID != nil && *input.ProjectID != "" && !projectAllowed(*input.ProjectID) {
				return false
			}
			return true
		}
		if len(parts) < 3 {
			return true
		}
		if !viewAllowed(parts[2]) {
			return false
		}
		if r.Method == http.MethodPatch || r.Method == http.MethodDelete || strings.HasSuffix(r.URL.Path, "/share") {
			item, err := savedViewByID(&data, parts[2])
			if err != nil || (item.OwnerID != userID && !workspaceAdminRole(data.ViewerRole)) {
				return false
			}
			if r.Method == http.MethodPatch {
				var input domain.SavedViewMutationInput
				if !peekRequestJSON(r, &input) {
					return false
				}
				if input.OwnerID != nil && *input.OwnerID != "" && *input.OwnerID != item.OwnerID && !workspaceAdminRole(data.ViewerRole) {
					return false
				}
				if input.TeamID != nil && *input.TeamID != "" && !teamAllowed(*input.TeamID) {
					return false
				}
				if input.ProjectID != nil && *input.ProjectID != "" && !projectAllowed(*input.ProjectID) {
					return false
				}
			}
			return true
		}
		return true
	case "dashboards":
		if len(parts) == 2 && r.Method == http.MethodPost {
			if data.ViewerRole == "guest" {
				return false
			}
			var input dashboardInput
			if !peekRequestJSON(r, &input) {
				return false
			}
			if input.TeamIDs != nil && slices.ContainsFunc(*input.TeamIDs, func(id string) bool { return !teamAllowed(id) }) {
				return false
			}
			return true
		}
		if len(parts) < 3 {
			return true
		}
		if !dashboardAllowed(parts[2]) {
			return false
		}
		if r.Method == http.MethodPatch || r.Method == http.MethodDelete || strings.HasSuffix(r.URL.Path, "/share") {
			items := settingCollection[domain.Dashboard](data, dashboardsSettingsKey)
			if !slices.ContainsFunc(items, func(item domain.Dashboard) bool {
				return item.ID == parts[2] && (item.OwnerID == userID || workspaceAdminRole(data.ViewerRole))
			}) {
				return false
			}
			if r.Method == http.MethodPatch {
				var input dashboardInput
				if !peekRequestJSON(r, &input) {
					return false
				}
				if input.OwnerID != nil && *input.OwnerID != "" && *input.OwnerID != userID && !workspaceAdminRole(data.ViewerRole) {
					return false
				}
				if input.TeamIDs != nil && slices.ContainsFunc(*input.TeamIDs, func(id string) bool { return !teamAllowed(id) }) {
					return false
				}
			}
			return true
		}
		return true
	case "customers":
		if len(parts) < 3 {
			return data.ViewerRole != "guest"
		}
		return customerAllowed(parts[2])
	case "customer-requests":
		if len(parts) == 2 && r.Method == http.MethodPost {
			if data.ViewerRole == "guest" {
				return false
			}
			var input customerRequestInput
			if !peekRequestJSON(r, &input) {
				return false
			}
			return customerRequestTargetsAllowed(input)
		}
		if len(parts) < 3 {
			return data.ViewerRole != "guest"
		}
		if len(parts) == 3 && r.Method == http.MethodPatch {
			var input customerRequestInput
			if !peekRequestJSON(r, &input) || !customerRequestTargetsAllowed(input) {
				return false
			}
		}
		return customerRequestAllowed(parts[2])
	case "asks":
		if len(parts) == 2 && r.Method == http.MethodPost {
			if data.ViewerRole == "guest" {
				return false
			}
			var input domain.Ask
			if !peekRequestJSON(r, &input) {
				return false
			}
			return input.TeamID == "" || teamAllowed(input.TeamID)
		}
		if len(parts) < 3 {
			return true
		}
		return askAllowed(parts[2])
	case "favorites", "subscriptions":
		if len(parts) < 4 {
			return true
		}
		return resourceReferenceAllowed(parts[2], parts[3])
	case "reviews":
		if embeddedFavoriteRequest(r) {
			return reviewReferenceAllowed(parts[2])
		}
		if len(parts) < 3 {
			return true
		}
		return slices.ContainsFunc(data.Reviews, func(item domain.CodeReview) bool {
			if item.ID != parts[2] {
				return false
			}
			return len(item.IssueIDs) == 0 || slices.ContainsFunc(item.IssueIDs, issueAllowed)
		})
	case "documents":
		// Documents inherit visibility from their team scope. Keep both the
		// document itself and any team/project bindings inside the viewer's
		// allowed projection; this also protects comment and restore routes.
		documentAllowed := func(id string) bool {
			return slices.ContainsFunc(data.Documents, func(item domain.Document) bool {
				if item.ID != id && item.SlugID != id {
					return false
				}
				// The key's team restriction applies over the person-level
				// grants (creator, admin, user grants) of its owner.
				return !apiKeyDocumentOutsideScope(r, data, item) && (s.requestDocumentRole(r.Context(), data, item) != "none" ||
					!item.Restricted && (len(item.TeamIDs) == 0 || slices.ContainsFunc(item.TeamIDs, teamAllowed)))
			})
		}
		if len(parts) == 2 && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			return true
		}
		if len(parts) == 2 && r.Method == http.MethodPost {
			var input documentInput
			if !peekRequestJSON(r, &input) {
				return false
			}
			if input.TeamIDs != nil && slices.ContainsFunc(*input.TeamIDs, func(id string) bool { return !teamAllowed(strings.TrimSpace(id)) }) {
				return false
			}
			if input.ProjectIDs != nil && slices.ContainsFunc(*input.ProjectIDs, func(id string) bool { return !projectAllowed(strings.TrimSpace(id)) }) {
				return false
			}
			if input.IssueID != nil && strings.TrimSpace(*input.IssueID) != "" && !issueAllowed(strings.TrimSpace(*input.IssueID)) {
				return false
			}
			return true
		}
		if len(parts) == 3 && (r.Method == http.MethodGet || r.Method == http.MethodHead) || len(parts) == 4 && parts[3] == "restore" && r.Method == http.MethodPost {
			// Reading a document (also an old slug or a deleted one) and
			// restoring a deleted one are authorized by their handlers,
			// which check the document's role.
			return true
		}
		if len(parts) < 3 || !documentAllowed(parts[2]) {
			return false
		}
		documentIndex := slices.IndexFunc(data.Documents, func(item domain.Document) bool { return item.ID == parts[2] || item.SlugID == parts[2] })
		if documentIndex < 0 {
			return false
		}
		// Document comment threads: commenters may comment, react and resolve;
		// a comment's text is edited and deleted only by its author (or a
		// workspace admin) — the handlers check authorship against the
		// loaded thread. Viewers are read-only.
		if len(parts) >= 4 && parts[3] == "comments" {
			documentRoleRankValue := documentRoleRank(s.requestDocumentRole(r.Context(), data, data.Documents[documentIndex]))
			if len(parts) == 6 && parts[5] == "subscription" && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
				return documentRoleRankValue >= documentRoleRank("viewer")
			}
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				return true
			}
			return documentRoleRankValue >= documentRoleRank("commenter")
		}
		if r.Method == http.MethodPatch {
			var input documentInput
			if !peekRequestJSON(r, &input) {
				return false
			}
			if input.TeamIDs != nil && slices.ContainsFunc(*input.TeamIDs, func(id string) bool { return !teamAllowed(strings.TrimSpace(id)) }) {
				return false
			}
			if input.ProjectIDs != nil && slices.ContainsFunc(*input.ProjectIDs, func(id string) bool { return !projectAllowed(strings.TrimSpace(id)) }) {
				return false
			}
		}
		return true
	case "releases":
		if len(parts) == 2 && r.Method == http.MethodPost {
			var input releaseInput
			return peekRequestJSON(r, &input) && releaseMutationAllowed(input)
		}
		if len(parts) < 3 {
			return true
		}
		if parts[2] == "reorder" {
			var input reorderInput
			return peekRequestJSON(r, &input) && (input.PipelineID == "" || pipelineAllowed(input.PipelineID)) && !slices.ContainsFunc(input.IDs, func(id string) bool { return !releaseAllowed(id) })
		}
		if !releaseAllowed(parts[2]) {
			return false
		}
		if r.Method == http.MethodPatch {
			var input releaseInput
			return peekRequestJSON(r, &input) && releaseMutationAllowed(input)
		}
		return true
	case "release-pipelines":
		if len(parts) == 2 && r.Method == http.MethodPost {
			var input releasePipelineInput
			return peekRequestJSON(r, &input) && pipelineMutationAllowed(input)
		}
		if len(parts) < 3 {
			return true
		}
		if parts[2] == "reorder" {
			var input reorderInput
			return peekRequestJSON(r, &input) && !slices.ContainsFunc(input.IDs, func(id string) bool { return !pipelineAllowed(id) })
		}
		if !pipelineAllowed(parts[2]) || r.Method != http.MethodGet && r.Method != http.MethodHead && !pipelineChangeAllowed(parts[2]) {
			return false
		}
		if r.Method == http.MethodPatch {
			var input releasePipelineInput
			return peekRequestJSON(r, &input) && pipelineMutationAllowed(input)
		}
		return true
	case "cycles":
		if len(parts) < 3 {
			return true
		}
		return cycleAllowed(parts[2])
	case "teams":
		if len(parts) < 3 {
			return true
		}
		// Team settings (states, labels, templates, members...) stay open to
		// admins; the team page's pinned resources are content.
		teamID := s.store.ResolveTeamID(workspace, parts[2])
		if !teamRowAllowed(teamID) || len(parts) >= 4 && (parts[3] == "resources" || parts[3] == "resource-sections") && !teamAllowed(teamID) {
			return false
		}
		if r.Method == http.MethodGet && len(parts) == 4 && parts[3] == "resources" {
			// Carry only this team's authorized resource rows into the handler,
			// rather than projecting workspace metadata a second time.
			key, hasKey := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
			rows := projectTeamResources(data, teamID, func(project domain.Project) bool {
				if len(project.TeamIDs) == 0 {
					return !hasKey || !apiKeyTeamRestrictionSelected(key)
				}
				return slices.ContainsFunc(project.TeamIDs, teamAllowed)
			})
			*r = *r.WithContext(context.WithValue(r.Context(), teamResourcesReadKey{}, rows))
		}
		return true
	case "notifications":
		if len(parts) < 3 {
			return true
		}
		if parts[2] == "batch" {
			return true
		}
		_, err := s.store.NotificationRecord(r.Context(), data.Workspace.URLKey, userID, parts[2])
		noteAuthorizationRecordError(r, err)
		return err == nil
	case "workspaces":
		if len(parts) >= 5 && parts[3] == "teams" {
			return teamRowAllowed(s.store.ResolveTeamID(workspace, parts[4]))
		}
	}
	return true
}

func authUser(r *http.Request) domain.User {
	user, _ := r.Context().Value(authUserContextKey{}).(domain.User)
	return user
}

func (s *server) register(w http.ResponseWriter, r *http.Request) {
	var input struct{ Name, Email, Password, InvitationToken string }
	if !decodeJSON(w, r, &input) {
		return
	}
	user, token, err := s.store.Register(r.Context(), input.Name, input.Email, input.Password)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrAuthConflict) {
			status = http.StatusConflict
		}
		writeErrorFor(w, r, status, err)
		return
	}
	response := map[string]any{"user": user, "verificationRequired": true}
	if s.mailer != nil {
		if err := s.sendVerification(requestMailContext(r), user.Email, token, input.InvitationToken); err != nil {
			writeError(w, http.StatusBadGateway, "Account created, but the verification email could not be sent")
			return
		}
	}
	if devAuthTokens() {
		response["verificationToken"] = token
	}
	writeJSON(w, http.StatusCreated, response)
}

func (s *server) resendVerification(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email           string `json:"email"`
		InvitationToken string `json:"invitationToken"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	token, err := s.store.RequestEmailVerification(r.Context(), input.Email)
	if err != nil {
		writeStoreFailure(w, err, "Could not create verification request")
		return
	}
	if token != "" && s.mailer != nil {
		if err := s.sendVerification(requestMailContext(r), input.Email, token, input.InvitationToken); err != nil {
			writeError(w, http.StatusBadGateway, "Could not send verification email")
			return
		}
	}
	response := map[string]any{"sent": true}
	if token != "" && devAuthTokens() {
		response["verificationToken"] = token
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *server) verifyEmail(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if err := s.store.VerifyEmail(r.Context(), input.Token); err != nil {
		writeErrorFor(w, r, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"verified": true})
}

// Only a completed credential check can classify a sign-in as refused.
func writeSignInUnavailable(w http.ResponseWriter, err error) bool {
	if writeStoreReadUnavailable(w, err) || writeRequestCanceled(w, err) {
		return true
	}
	if store.IsDatabaseError(err) {
		writeError(w, http.StatusServiceUnavailable, databaseUnavailableMessage)
		return true
	}
	return false
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var input struct{ Email, Password string }
	if !decodeJSON(w, r, &input) {
		return
	}
	session, token, err := s.store.Login(r.Context(), input.Email, input.Password)
	if err != nil {
		if writeSignInUnavailable(w, err) {
			return
		}
		s.recordSignInFailure(r, input.Email, signInFailureReason(err))
		writeErrorFor(w, r, http.StatusUnauthorized, err)
		return
	}
	setSessionCookie(w, r, token, session.ExpiresAt)
	s.afterSignIn(w, r, session)
	writeJSON(w, http.StatusOK, session)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		user, authErr := s.store.AuthenticateSession(r.Context(), cookie.Value)
		if writeStoreReadUnavailable(w, authErr) {
			return
		}
		err := s.store.Logout(r.Context(), cookie.Value)
		if err != nil {
			writeStoreFailure(w, err, internalErrorMessage)
			return
		}
		if authErr == nil {
			s.recordAccountAudit(r, user, "", "signed_out", store.AuditResultSuccess, nil)
		}
	}
	clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) authSession(w http.ResponseWriter, r *http.Request) {
	defer telemetry.Begin(r.Context(), telemetry.Authentication).End()
	started := time.Now()
	if s.authDisabled {
		var account domain.AccountBootstrap
		if s.store.BoundedMetadataEnabled() {
			read, err := s.store.BeginAccountRead(r.Context())
			if err != nil {
				respondMutation(w, err, http.StatusOK, nil)
				return
			}
			defer read.Close()
			account = read.Account
		} else {
			account = s.store.Account()
		}
		writeJSON(w, http.StatusOK, domain.AuthSession{User: account.Viewer, Memberships: account.Workspaces, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)})
		return
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Sign in required")
		return
	}
	session, err := s.store.Session(r.Context(), cookie.Value)
	w.Header().Set("Server-Timing", fmt.Sprintf("session;dur=%.2f", float64(time.Since(started).Microseconds())/1000))
	if err != nil {
		if writeAuthCheckFailure(w, err) {
			return
		}
		clearSessionCookie(w, r)
		writeError(w, http.StatusUnauthorized, "Your session has expired")
		return
	}
	s.advertiseBrowserTelemetry(w)
	writeJSON(w, http.StatusOK, session)
}

func (s *server) setLastWorkspace(w http.ResponseWriter, r *http.Request) {
	var input struct {
		WorkspaceKey string `json:"workspaceKey"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	key := strings.TrimSpace(input.WorkspaceKey)
	if !s.authDisabled && key == "" {
		key = workspaceKey(r)
		if key == "" {
			writeError(w, http.StatusBadRequest, "Workspace key is required")
			return
		}
	}
	err := s.store.SetLastWorkspace(r.Context(), authUser(r).ID, key)
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) forgotPassword(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email string `json:"email"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	token, err := s.store.RequestPasswordReset(r.Context(), input.Email)
	if err != nil {
		writeStoreFailure(w, err, "Could not create reset request")
		return
	}
	response := map[string]any{"sent": true}
	if token != "" && s.mailer != nil {
		if err := s.mailer.sendPasswordReset(requestMailContext(r), input.Email, token); err != nil {
			writeError(w, http.StatusBadGateway, "Could not send password reset email")
			return
		}
	}
	if token != "" && devAuthTokens() {
		response["resetToken"] = token
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *server) resetPassword(w http.ResponseWriter, r *http.Request) {
	var input struct{ Token, Password string }
	if !decodeJSON(w, r, &input) {
		return
	}
	if err := s.store.ResetPassword(r.Context(), input.Token, input.Password); err != nil {
		writeErrorFor(w, r, http.StatusBadRequest, err)
		return
	}
	clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"reset": true})
}

func (s *server) tokenLogin(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email       string `json:"email"`
		AuthToken   string `json:"authToken"`
		Service     string `json:"service"`
		InviteLink  string `json:"inviteLink"`
		ForceReauth bool   `json:"forceReauth"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	_ = input.Service
	_ = input.InviteLink
	session, token, err := s.store.LoginWithAuthToken(r.Context(), input.Email, input.AuthToken, input.ForceReauth)
	if err != nil {
		if writeSignInUnavailable(w, err) {
			return
		}
		s.recordSignInFailure(r, input.Email, signInFailureReason(err))
		writeErrorFor(w, r, http.StatusUnauthorized, err)
		return
	}
	setSessionCookie(w, r, token, session.ExpiresAt)
	s.afterSignIn(w, r, session)
	writeJSON(w, http.StatusOK, session)
}

func (s *server) magicLink(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email string `json:"email"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	token, err := s.store.RequestLoginToken(r.Context(), input.Email)
	if err != nil {
		writeStoreFailure(w, err, "Could not create login link")
		return
	}
	if token != "" && s.mailer != nil {
		if err := s.mailer.sendMagicLink(requestMailContext(r), input.Email, token); err != nil {
			writeError(w, http.StatusBadGateway, "Could not send login email")
			return
		}
	}
	response := map[string]any{"sent": true}
	if token != "" && devAuthTokens() {
		response["loginToken"] = token
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *server) createInvitation(w http.ResponseWriter, r *http.Request) {
	data, ok := s.store.WorkspaceMetadata(r.PathValue("workspaceKey"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	var input struct {
		Emails  []string `json:"emails"`
		Role    string   `json:"role"`
		TeamIDs []string `json:"teamIds"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Role == "" {
		input.Role = "member"
	}
	// Every address is checked before the first invitation is written.
	for _, email := range input.Emails {
		if err := checkTextLength("email", strings.TrimSpace(email), domain.EmailMaxLength); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	input.TeamIDs = uniqueStrings(input.TeamIDs)
	if !s.checkInvitation(w, r, data, input.Role, input.TeamIDs) {
		markCreateReceiptRefused(w)
		return
	}
	if s.authDisabled {
		var created []domain.Invitation
		err := s.store.MutateWorkspace(r.Context(), r.PathValue("workspaceKey"), "workspace_invitations.created", strings.Join(input.Emails, ","), input, func(workspace *domain.Bootstrap) error {
			materializeDevelopmentMembers(workspace)
			if !validMemberRole(input.Role) || input.Role == "guest" && len(input.TeamIDs) == 0 || slices.ContainsFunc(input.TeamIDs, func(teamID string) bool {
				return !slices.ContainsFunc(workspace.Teams, func(team domain.Team) bool { return team.ID == teamID })
			}) {
				return errInvalid
			}
			seen := map[string]bool{}
			for _, rawEmail := range input.Emails {
				email := strings.ToLower(strings.TrimSpace(rawEmail))
				if !strings.Contains(email, "@") || seen[email] || slices.ContainsFunc(workspace.Members, func(member domain.WorkspaceMember) bool { return strings.EqualFold(member.User.Email, email) }) || slices.ContainsFunc(workspace.Invitations, func(invitation domain.Invitation) bool {
					return invitation.Status == "pending" && strings.EqualFold(invitation.Email, email)
				}) {
					return errInvalid
				}
				seen[email] = true
			}
			now := time.Now().UTC()
			for _, rawEmail := range input.Emails {
				email := strings.ToLower(strings.TrimSpace(rawEmail))
				invitation := domain.Invitation{ID: idgen.New("invite_"), WorkspaceID: workspace.Workspace.ID, Email: email, Role: input.Role, TeamIDs: slices.Clone(input.TeamIDs), Status: "pending", InviterID: workspace.Viewer.ID, Token: randomURLToken(24), ExpiresAt: now.Add(7 * 24 * time.Hour), CreatedAt: now}
				workspace.Invitations = append(workspace.Invitations, invitation)
				created = append(created, invitation)
			}
			return nil
		})
		respondMutation(w, err, http.StatusCreated, created)
		return
	}
	result := make([]domain.Invitation, 0, len(input.Emails))
	for _, email := range input.Emails {
		email = strings.ToLower(strings.TrimSpace(email))
		if !checkInvitationDomain(w, data, email) {
			return
		}
		item, err := s.store.Invite(r.Context(), data.Workspace.ID, authUser(r).ID, email, input.Role, input.TeamIDs)
		if errors.Is(err, store.ErrAuthForbidden) {
			respondMutation(w, err, http.StatusCreated, nil)
			return
		}
		if err != nil {
			writeErrorFor(w, r, http.StatusBadRequest, err)
			return
		}
		if s.mailer != nil {
			if err := s.mailer.sendInvitation(requestMailContext(r), item.Email, data.Workspace.Name, authUser(r), item.Token); err != nil {
				writeError(w, http.StatusBadGateway, "Invitation created, but the email could not be sent")
				return
			}
		}
		if !devAuthTokens() {
			item.Token = ""
		}
		result = append(result, item)
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *server) checkInvitation(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, role string, teamIDs []string) bool {
	if workspaceAdminRole(role) && !s.authDisabled {
		if key := documentRecordCredential(r); key != nil && key.Actor != "app" && !apiKeyHasScope(*key, "admin") {
			writeError(w, http.StatusUnauthorized, "Invalid authorization credentials")
			return false
		}
		role, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, authUser(r).ID)
		if writeAuthCheckFailure(w, err) {
			return false
		}
		if err != nil || status != "active" || !workspaceAdminRole(role) {
			writeError(w, http.StatusForbidden, "Only workspace owners and admins can invite owners and admins")
			return false
		}
	}
	if role == "guest" && !data.WorkspaceSettings.GuestsAllowed {
		writeError(w, http.StatusForbidden, "Guest accounts are disabled for this workspace")
		return false
	}
	if !s.authDisabled {
		denied, unknown, err := s.inviteTeamDenied(r, data, teamIDs, role)
		if err != nil {
			respondMutation(w, store.PreWriteDatabaseError(err), http.StatusCreated, nil)
			return false
		}
		if denied != nil {
			writeError(w, http.StatusForbidden, fmt.Sprintf("You can't add people to %s", denied.Name))
			return false
		}
		if unknown {
			writeError(w, http.StatusBadRequest, "invalid team")
			return false
		}
	}
	return true
}

func checkInvitationDomain(w http.ResponseWriter, data domain.Bootstrap, email string) bool {
	if len(data.WorkspaceSettings.AllowedDomains) > 0 {
		parts := strings.Split(email, "@")
		if len(parts) != 2 || !slices.Contains(data.WorkspaceSettings.AllowedDomains, parts[1]) {
			writeError(w, http.StatusForbidden, "Email domain is not approved for this workspace")
			return false
		}
	}
	return true
}

// inviteTeamDenied reports the first team an invitation names that the inviter may not add people to. Invitations
// of any role can name teams (the invitee joins them when they accept), under the rule for adding a member to a
// team directly: workspace admins may use any team, private ones included; anyone else needs the team's member
// management permission, which also requires being on a private team. Everyone but a guest also joins the parent
// teams, so these need it too; the answer names the team of the invitation. A team that does not exist is left to
// the store, which refuses it as an invalid team. unknown reports a refused team that the inviter or their key is
// not shown: it has to be answered like one that does not exist.
func (s *server) inviteTeamDenied(r *http.Request, data domain.Bootstrap, teamIDs []string, invitedRole string) (denied *domain.Team, unknown bool, err error) {
	if len(teamIDs) == 0 {
		return nil, false, nil
	}
	actorID := authUser(r).ID
	role, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, actorID)
	if err != nil {
		return nil, false, err
	}
	if status != "active" {
		return nil, false, store.ErrAuthForbidden
	}
	key := documentRecordCredential(r)
	limited := key != nil && apiKeyTeamRestrictionSelected(*key)
	if workspaceAdminRole(role) && !limited {
		return nil, false, nil
	}
	allowed := map[string]bool{}
	refused := func(teamID string) (bool, error) {
		seen := map[string]bool{}
		for id := teamID; id != "" && !seen[id]; id = data.TeamSettings[id].ParentTeamID {
			seen[id] = true
			if invitedRole == "guest" && id != teamID {
				break
			}
			if allowed[id] {
				continue
			}
			if limited && !slices.Contains(key.TeamIDs, id) {
				return true, nil
			}
			if !workspaceAdminRole(role) {
				settings := data.TeamSettings[id]
				teamRole, err := s.store.TeamRole(r.Context(), data.Workspace.ID, id, actorID)
				if err != nil && !errors.Is(err, store.ErrAuthForbidden) {
					return false, err
				}
				private := slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == id && team.Private })
				if private && id == teamID && teamRole == "" || !teamOperationAllowed(settings, settings.MemberPermission, teamRole, role) {
					return true, nil
				}
			}
			allowed[id] = true
		}
		return false, nil
	}
	var access *store.AccessContext
	for _, teamID := range teamIDs {
		index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID })
		if index < 0 {
			continue
		}
		if no, err := refused(teamID); err != nil {
			return nil, false, err
		} else if !no {
			continue
		}
		if access == nil {
			resolved, err := s.store.ResolveAccess(r.Context(), data.Workspace.URLKey, actorID, key)
			if err != nil {
				return nil, false, err
			}
			access = &resolved
		}
		if access.TeamRowAllowed(teamID) {
			return &data.Teams[index], false, nil
		}
		unknown = true
	}
	return nil, unknown, nil
}

func (s *server) invitationPreview(w http.ResponseWriter, r *http.Request) {
	if s.authDisabled {
		for _, key := range s.store.WorkspaceKeys() {
			data, ok := s.store.WorkspaceMetadata(key)
			if !ok {
				continue
			}
			if index := slices.IndexFunc(data.Invitations, func(item domain.Invitation) bool {
				return item.Token == r.PathValue("token") && item.Status == "pending" && item.ExpiresAt.After(time.Now())
			}); index >= 0 {
				item := data.Invitations[index]
				writeJSON(w, http.StatusOK, map[string]any{"id": item.ID, "email": item.Email, "role": item.Role, "teamIds": item.TeamIDs, "expiresAt": item.ExpiresAt, "workspace": s.signedWorkspaceLogo(r.Context(), data.Workspace)})
				return
			}
		}
		writeError(w, http.StatusNotFound, "This invitation is invalid or has expired")
		return
	}
	invitation, workspace, err := s.store.InvitationPreview(r.Context(), r.PathValue("token"))
	if err != nil {
		if writeStoreReadUnavailable(w, err) {
			return
		}
		writeError(w, http.StatusNotFound, "This invitation is invalid or has expired")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": invitation.ID, "email": invitation.Email, "role": invitation.Role,
		"teamIds": invitation.TeamIDs, "expiresAt": invitation.ExpiresAt, "workspace": s.signedWorkspaceLogo(r.Context(), workspace),
	})
}

func (s *server) revokeInvitation(w http.ResponseWriter, r *http.Request) {
	data, ok := s.store.WorkspaceMetadata(r.PathValue("workspaceKey"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if s.authDisabled {
		invitationID := r.PathValue("invitationId")
		err := s.store.MutateWorkspace(r.Context(), r.PathValue("workspaceKey"), "workspace_invitation.revoked", invitationID, nil, func(workspace *domain.Bootstrap) error {
			index := slices.IndexFunc(workspace.Invitations, func(item domain.Invitation) bool { return item.ID == invitationID && item.Status == "pending" })
			if index < 0 {
				return errNotFound
			}
			workspace.Invitations[index].Status = "revoked"
			return nil
		})
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	err := s.store.RevokeInvitation(r.Context(), data.Workspace.ID, r.PathValue("invitationId"))
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) resendInvitation(w http.ResponseWriter, r *http.Request) {
	data, ok := s.store.WorkspaceMetadata(r.PathValue("workspaceKey"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if s.authDisabled {
		invitationID := r.PathValue("invitationId")
		var resent domain.Invitation
		guestDisabled := errors.New("Guest accounts are disabled for this workspace")
		err := s.store.MutateWorkspace(r.Context(), r.PathValue("workspaceKey"), "workspace_invitation.resent", invitationID, nil, func(workspace *domain.Bootstrap) error {
			index := slices.IndexFunc(workspace.Invitations, func(item domain.Invitation) bool { return item.ID == invitationID && item.Status == "pending" })
			if index < 0 {
				return errNotFound
			}
			now := time.Now().UTC()
			if workspace.Invitations[index].Role == "guest" && !workspace.WorkspaceSettings.GuestsAllowed {
				return guestDisabled
			}
			workspace.Invitations[index].Token, workspace.Invitations[index].CreatedAt, workspace.Invitations[index].ExpiresAt = randomURLToken(24), now, now.Add(7*24*time.Hour)
			resent = workspace.Invitations[index]
			return nil
		})
		if errors.Is(err, guestDisabled) {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		respondMutation(w, err, http.StatusOK, resent)
		return
	}
	pending, err := s.store.PendingInvitation(r.Context(), data.Workspace.ID, r.PathValue("invitationId"))
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	if !s.checkInvitation(w, r, data, pending.Role, pending.TeamIDs) || !checkInvitationDomain(w, data, pending.Email) {
		return
	}
	invitation, err := s.store.ReissueInvitation(r.Context(), pending, authUser(r).ID)
	if errors.Is(err, store.ErrAuthForbidden) || errors.Is(err, store.ErrInvitationChanged) {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	if err != nil {
		writeErrorFor(w, r, http.StatusBadRequest, err)
		return
	}
	if s.mailer != nil {
		// The resent email comes from whoever resent it, so replies reach someone who is acting on it now.
		err = s.mailer.sendInvitation(requestMailContext(r), invitation.Email, data.Workspace.Name, authUser(r), invitation.Token)
	}
	if !devAuthTokens() {
		invitation.Token = ""
	}
	respondMutation(w, err, http.StatusOK, invitation)
}

func (s *server) acceptInvitation(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if s.authDisabled {
		for _, key := range s.store.WorkspaceKeys() {
			var membership domain.WorkspaceMembership
			found := false
			err := s.store.MutateWorkspace(r.Context(), key, "workspace_invitation.accepted", "", nil, func(workspace *domain.Bootstrap) error {
				materializeDevelopmentMembers(workspace)
				index := slices.IndexFunc(workspace.Invitations, func(item domain.Invitation) bool {
					return item.Token == input.Token && item.Status == "pending" && item.ExpiresAt.After(time.Now())
				})
				if index < 0 {
					return errNotFound
				}
				invitation := &workspace.Invitations[index]
				userIndex := slices.IndexFunc(workspace.Users, func(user domain.User) bool { return strings.EqualFold(user.Email, invitation.Email) })
				var user domain.User
				if userIndex >= 0 {
					user = workspace.Users[userIndex]
				} else {
					name := strings.Split(invitation.Email, "@")[0]
					user = domain.User{ID: idgen.New("user_"), Name: name, DisplayName: name, Email: invitation.Email, Active: true, EmailVerified: true}
					workspace.Users = append(workspace.Users, user)
				}
				now := time.Now().UTC()
				workspace.Members = append(workspace.Members, domain.WorkspaceMember{User: user, Role: invitation.Role, Status: "active", JoinedAt: now, LastSeenAt: &now})
				before := slices.Clone(workspace.TeamMembers)
				for _, teamID := range invitation.TeamIDs {
					teamRole := "member"
					if invitation.Role == "owner" {
						teamRole = "owner"
					}
					workspace.TeamMembers = append(workspace.TeamMembers, domain.TeamMember{TeamID: teamID, UserID: user.ID, Role: teamRole, JoinedAt: now, Origin: domain.TeamMemberOriginInvitation})
				}
				invitationActor := requestTeamMemberActor(r, "")
				invitationActor.actor, invitationActor.source = user, teamMemberSourceInvitation
				names := teamMemberNames{users: map[string]domain.User{user.ID: user}, teams: map[string]domain.Team{}}
				for _, team := range workspace.Teams {
					names.teams[team.ID] = team
				}
				changes := teamMemberDiff(before, workspace.TeamMembers, user.ID, "")
				names.decorate(changes)
				appendTeamMemberAudit(workspace, invitationActor, names, teamMemberReasonInvitationAccepted, changes, map[string]any{"invitationId": invitation.ID, "inviterId": invitation.InviterID})
				invitation.Status, invitation.AcceptedAt = "accepted", &now
				membership = domain.WorkspaceMembership{Workspace: workspace.Workspace, Role: invitation.Role, JoinedAt: now, IssueCount: len(workspace.Issues)}
				found = true
				return nil
			})
			if err == nil && found {
				writeJSON(w, http.StatusOK, membership)
				return
			}
		}
		writeError(w, http.StatusBadRequest, "This invitation is invalid or has expired")
		return
	}
	accepted, err := s.store.AcceptInvitationWithChanges(r.Context(), input.Token, authUser(r).ID)
	membership := accepted.Membership
	if err == nil {
		r = r.WithContext(context.WithoutCancel(r.Context()))
		actor := requestTeamMemberActor(r, "")
		actor.source = teamMemberSourceInvitation
		s.recordTeamMemberAudit(r.Context(), membership.Workspace.URLKey, actor, teamMemberReasonInvitationAccepted, accepted.Changes, map[string]any{"invitationId": accepted.InvitationID, "inviterId": accepted.InviterID})
		s.sendWelcomeMessage(r.Context(), membership.Workspace.URLKey, authUser(r).ID)
	}
	respondMutation(w, err, http.StatusOK, membership)
}

func (s *server) updateMemberRole(w http.ResponseWriter, r *http.Request) {
	data, ok := s.store.WorkspaceMetadata(r.PathValue("workspaceKey"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	var input struct {
		Role        string `json:"role"`
		DisplayName string `json:"displayName"`
		Username    string `json:"username"`
		Email       string `json:"email"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	userID := r.PathValue("userId")
	// The username is a Flow handle and stays editable; the role, name and
	// email of a SCIM-managed member come from the identity provider.
	if (input.Role != "" || input.DisplayName != "" || input.Email != "") && s.refuseSCIMManagedMember(w, r, data.Workspace.ID, userID) {
		return
	}
	var member domain.WorkspaceMember
	usernameOnly := input.Username != "" && input.Role == "" && input.DisplayName == "" && input.Email == ""
	if !s.authDisabled || usernameOnly {
		var err error
		member, err = s.store.WorkspaceMember(r.Context(), data.Workspace.ID, userID)
		if errors.Is(err, sql.ErrNoRows) {
			if !s.authDisabled {
				writeError(w, http.StatusNotFound, "member not found")
				return
			}
			member.User.ID = userID
		} else if err != nil {
			respondMutation(w, store.PreWriteDatabaseError(err), http.StatusOK, nil)
			return
		}
	}
	// A username is the workspace handle kept in the member's account settings,
	// validated like a self-service change; the account name stays as it is.
	username := ""
	if input.Username != "" {
		username = normalizeUsernameInput(input.Username)
		if !validUsername(username) {
			writeError(w, http.StatusBadRequest, "Usernames can only contain lowercase letters, numbers, periods, underscores and hyphens")
			return
		}
		// Members an identity provider provisioned may not be in the workspace's user list until they sign in.
		hasMembership, memberErr := s.store.HasWorkspaceMembership(r.Context(), data.Workspace.ID, userID)
		if memberErr != nil {
			respondMutation(w, store.PreWriteDatabaseError(memberErr), http.StatusOK, nil)
			return
		}
		err := s.store.MutateMemberUsername(r.Context(), r.PathValue("workspaceKey"), userID, username, func(workspace *domain.Bootstrap) error {
			if workspaceIdentityErased(workspace, userID) {
				return store.ErrAuthForbidden
			}
			if !hasMembership && !slices.ContainsFunc(bootstrapUsers(workspace), func(user domain.User) bool { return user.ID == userID }) {
				return errNotFound
			}
			if usernameTaken(*workspace, userID, username) {
				return errUsernameTaken
			}
			if workspace.UserSettings == nil {
				workspace.UserSettings = map[string]domain.UserSettings{}
			}
			settings, known := workspace.UserSettings[userID]
			if known && settings.Username == username {
				return store.ErrNoMutation
			}
			settings.UserID, settings.Username, settings.UpdatedAt = userID, username, time.Now().UTC()
			workspace.UserSettings[userID] = settings
			return nil
		})
		if err != nil {
			respondMutation(w, err, http.StatusOK, nil)
			return
		}
		input.Username = ""
		if usernameOnly {
			member.User.Username = username
			writeJSON(w, http.StatusOK, member)
			return
		}
	}
	if s.authDisabled {
		var updated domain.WorkspaceMember
		err := s.store.MutateWorkspace(r.Context(), r.PathValue("workspaceKey"), "workspace_member.updated", userID, input, func(workspace *domain.Bootstrap) error {
			materializeDevelopmentMembers(workspace)
			index := slices.IndexFunc(workspace.Members, func(member domain.WorkspaceMember) bool { return member.User.ID == userID })
			if index < 0 {
				return errNotFound
			}
			member := &workspace.Members[index]
			before, cascaded := *member, false
			if input.Role != "" {
				if !validMemberRole(input.Role) || workspaceAdminRole(member.Role) && !workspaceAdminRole(input.Role) && activeAdminCount(workspace) <= 1 {
					return errInvalid
				}
				member.Role = input.Role
				if before.Role != member.Role {
					appendAudit(workspace, "role_changed", "workspace_member", userID, map[string]any{"userId": userID, "roleBefore": before.Role, "roleAfter": member.Role})
				}
			}
			if input.DisplayName != "" || input.Username != "" || input.Email != "" {
				if workspaceIdentityErased(workspace, userID) {
					return store.ErrAuthForbidden
				}
				user := member.User
				if input.DisplayName != "" {
					user.DisplayName = strings.TrimSpace(input.DisplayName)
				}
				if input.Username != "" {
					user.Name = strings.TrimSpace(input.Username)
				}
				if input.Email != "" {
					user.Email = strings.ToLower(strings.TrimSpace(input.Email))
				}
				if user.DisplayName == "" || user.Name == "" || !strings.Contains(user.Email, "@") || slices.ContainsFunc(workspace.Members, func(other domain.WorkspaceMember) bool {
					return other.User.ID != user.ID && strings.EqualFold(other.User.Email, user.Email)
				}) {
					return errInvalid
				}
				member.User = user
				cascaded = cascadeUserIdentity(workspace, user)
			}
			updated = *member
			if unchangedEdit(before, *member) && !cascaded {
				return store.ErrNoMutation
			}
			return nil
		})
		if username != "" {
			updated.User.Username = username
		}
		respondMutation(w, err, http.StatusOK, updated)
		return
	}
	if input.Role != "" {
		if err := s.setMemberRole(r.Context(), data.Workspace.ID, data.Workspace.URLKey, userID, input.Role); err != nil {
			respondMutation(w, err, http.StatusOK, nil)
			return
		}
		if member.Role != input.Role {
			s.recordAudit(r.Context(), r.PathValue("workspaceKey"), newAuditEntry(requestActor(s, r), "role_changed", "workspace_member", userID, map[string]any{"userId": userID, "roleBefore": member.Role, "roleAfter": input.Role}))
		}
		member.Role = input.Role
	}
	if input.DisplayName != "" || input.Email != "" {
		displayName, email := firstNonEmpty(input.DisplayName, member.User.DisplayName), firstNonEmpty(input.Email, member.User.Email)
		// The current identity again leaves the account as it is.
		if strings.TrimSpace(displayName) != member.User.DisplayName || !strings.EqualFold(strings.TrimSpace(email), member.User.Email) {
			identity, err := s.store.UpdateMemberIdentity(r.Context(), userID, displayName, member.User.Name, email)
			if err != nil {
				respondMutation(w, err, http.StatusOK, nil)
				return
			}
			member.User.DisplayName, member.User.Name, member.User.Email = identity.DisplayName, identity.Name, identity.Email
		}
		_ = s.store.MutateWorkspace(r.Context(), r.PathValue("workspaceKey"), "workspace_member.identity_cascaded", userID, nil, func(workspace *domain.Bootstrap) error {
			if !cascadeUserIdentity(workspace, member.User) {
				return store.ErrNoMutation
			}
			return nil
		})
	}
	if username != "" {
		member.User.Username = username
	}
	writeJSON(w, http.StatusOK, member)
}

func materializeDevelopmentMembers(data *domain.Bootstrap) {
	if len(data.Members) == 0 {
		joined := data.Workspace.CreatedAt
		if joined.IsZero() {
			joined = time.Now().UTC()
			for _, issue := range data.Issues {
				if issue.CreatedAt.Before(joined) {
					joined = issue.CreatedAt
				}
			}
		}
		for _, user := range data.Users {
			role := "member"
			if user.ID == data.Viewer.ID {
				role = "admin"
			}
			member := domain.WorkspaceMember{User: user, Role: role, Status: "active", JoinedAt: joined}
			if user.ID == data.Viewer.ID {
				now := time.Now().UTC()
				member.LastSeenAt = &now
			}
			data.Members = append(data.Members, member)
		}
	}
	if len(data.TeamMembers) == 0 {
		joined := data.Workspace.CreatedAt
		if joined.IsZero() {
			joined = time.Now().UTC()
		}
		for _, team := range data.Teams {
			for _, member := range data.Members {
				if member.Status == "active" {
					data.TeamMembers = append(data.TeamMembers, domain.TeamMember{TeamID: team.ID, UserID: member.User.ID, Role: "member", JoinedAt: joined})
				}
			}
		}
	}
}

func validMemberRole(role string) bool {
	return role == "owner" || role == "admin" || role == "member" || role == "guest"
}

func activeAdminCount(data *domain.Bootstrap) int {
	count := 0
	for _, member := range data.Members {
		if workspaceAdminRole(member.Role) && member.Status == "active" {
			count++
		}
	}
	return count
}

// A workspace can erase a person whose account is still live elsewhere.
// Check the current callback image before touching any of its copies.
func workspaceIdentityErased(data *domain.Bootstrap, id string) bool {
	if data.Viewer.ID == id && data.Viewer.Deleted {
		return true
	}
	for i := range data.Users {
		if data.Users[i].ID == id && data.Users[i].Deleted {
			return true
		}
	}
	for i := range data.Members {
		if data.Members[i].User.ID == id && data.Members[i].User.Deleted {
			return true
		}
	}
	return false
}

// cascadeUserIdentity copies a member's identity onto every record that
// embeds it and reports whether any record changed.
func cascadeUserIdentity(data *domain.Bootstrap, user domain.User) bool {
	if user.Deleted {
		user = domain.DeletedUserIdentity(user.ID)
	} else if workspaceIdentityErased(data, user.ID) {
		return false
	}
	changed := false
	// A historical copy can outlive the directory entry.
	replace := func(target *domain.User) bool {
		return target != nil && target.ID == user.ID && (user.Deleted || !target.Deleted) && !unchangedEdit(*target, user)
	}
	set := func(target *domain.User) {
		if replace(target) {
			*target, changed = user, true
		}
	}
	setPointer := func(target **domain.User) {
		if replace(*target) {
			copy := user
			*target, changed = &copy, true
		}
	}
	for index := range data.Users {
		set(&data.Users[index])
	}
	set(&data.Viewer)
	for index := range data.Members {
		set(&data.Members[index].User)
	}
	for index := range data.Issues {
		set(&data.Issues[index].Creator)
		setPointer(&data.Issues[index].Assignee)
		setPointer(&data.Issues[index].Delegate)
	}
	for index := range data.Projects {
		setPointer(&data.Projects[index].Lead)
	}
	for index := range data.Initiatives {
		set(&data.Initiatives[index].Creator)
		setPointer(&data.Initiatives[index].Owner)
	}
	for issueID := range data.Comments {
		for index := range data.Comments[issueID] {
			set(&data.Comments[issueID][index].User)
		}
	}
	for projectID := range data.ProjectUpdates {
		for index := range data.ProjectUpdates[projectID] {
			set(&data.ProjectUpdates[projectID][index].User)
		}
	}
	for initiativeID := range data.InitiativeUpdates {
		for index := range data.InitiativeUpdates[initiativeID] {
			set(&data.InitiativeUpdates[initiativeID][index].User)
		}
	}
	return changed
}

func (s *server) suspendMember(w http.ResponseWriter, r *http.Request) {
	data, ok := s.store.WorkspaceMetadata(r.PathValue("workspaceKey"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	actorID := authUser(r).ID
	if s.authDisabled {
		actorID = data.Viewer.ID
	}
	if r.PathValue("userId") == actorID {
		writeError(w, http.StatusBadRequest, "You cannot suspend yourself")
		return
	}
	if s.refuseSCIMManagedMember(w, r, data.Workspace.ID, r.PathValue("userId")) {
		return
	}
	workspace, userID := r.PathValue("workspaceKey"), r.PathValue("userId")
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "workspace_member.suspended")
	stageSuggestionPrune(postCommit, workspace, "assignee", []string{userID})
	if s.authDisabled {
		err := s.store.MutateWorkspace(ctx, workspace, "workspace_member.suspended", userID, map[string]string{"userId": userID, "status": "suspended"}, func(workspace *domain.Bootstrap) error {
			materializeDevelopmentMembers(workspace)
			index := slices.IndexFunc(workspace.Members, func(member domain.WorkspaceMember) bool { return member.User.ID == userID })
			if index < 0 {
				return errNotFound
			}
			if workspaceAdminRole(workspace.Members[index].Role) && activeAdminCount(workspace) <= 1 {
				return errInvalid
			}
			workspace.Members[index].Status = "suspended"
			appendAudit(workspace, "suspended", "workspace_member", userID, nil)
			return nil
		})
		if err != nil {
			respondMutation(w, err, http.StatusNoContent, nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	err := s.store.SuspendMember(ctx, data.Workspace.ID, userID)
	if err == nil {
		s.recordMemberStatusAudit(r, "suspended")
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) resumeMember(w http.ResponseWriter, r *http.Request) {
	data, ok := s.store.WorkspaceMetadata(r.PathValue("workspaceKey"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	userID := r.PathValue("userId")
	if s.refuseSCIMManagedMember(w, r, data.Workspace.ID, userID) {
		return
	}
	if s.authDisabled {
		err := s.store.MutateWorkspace(r.Context(), r.PathValue("workspaceKey"), "workspace_member.resumed", userID, map[string]string{"userId": userID, "status": "active"}, func(workspace *domain.Bootstrap) error {
			materializeDevelopmentMembers(workspace)
			index := slices.IndexFunc(workspace.Members, func(member domain.WorkspaceMember) bool { return member.User.ID == userID })
			if index < 0 || workspace.Members[index].Status != "suspended" {
				return errNotFound
			}
			workspace.Members[index].Status = "active"
			appendAudit(workspace, "resumed", "workspace_member", userID, nil)
			return nil
		})
		if err != nil {
			respondMutation(w, err, http.StatusNoContent, nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	err := s.store.ResumeMember(r.Context(), data.Workspace.ID, userID)
	if err == nil {
		s.recordMemberStatusAudit(r, "resumed")
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) removeMember(w http.ResponseWriter, r *http.Request) {
	data, ok := s.store.WorkspaceMetadata(r.PathValue("workspaceKey"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	actorID := authUser(r).ID
	if s.authDisabled {
		actorID = data.Viewer.ID
	}
	if r.PathValue("userId") == actorID {
		writeError(w, http.StatusBadRequest, "You cannot remove yourself")
		return
	}
	if s.refuseSCIMManagedMember(w, r, data.Workspace.ID, r.PathValue("userId")) {
		return
	}
	workspace, userID := r.PathValue("workspaceKey"), r.PathValue("userId")
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "workspace_member.removed")
	stageSuggestionPrune(postCommit, workspace, "assignee", []string{userID})
	if s.authDisabled {
		err := s.store.MutateWorkspace(ctx, workspace, "workspace_member.removed", userID, map[string]string{"userId": userID, "status": "removed"}, func(workspace *domain.Bootstrap) error {
			materializeDevelopmentMembers(workspace)
			index := slices.IndexFunc(workspace.Members, func(member domain.WorkspaceMember) bool { return member.User.ID == userID })
			if index < 0 {
				return errNotFound
			}
			if workspaceAdminRole(workspace.Members[index].Role) && workspace.Members[index].Status == "active" && activeAdminCount(workspace) <= 1 {
				return errInvalid
			}
			workspace.Members = slices.Delete(workspace.Members, index, index+1)
			appendAudit(workspace, "removed", "workspace_member", userID, nil)
			before := slices.Clone(workspace.TeamMembers)
			workspace.TeamMembers = slices.DeleteFunc(workspace.TeamMembers, func(member domain.TeamMember) bool { return member.UserID == userID })
			developmentTeamMemberAudit(workspace, r, teamMemberReasonWorkspaceMemberRemoved, teamMemberDiff(before, workspace.TeamMembers, userID, ""), nil)
			return nil
		})
		if err != nil {
			respondMutation(w, err, http.StatusNoContent, nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	removed, err := s.store.RemoveMemberWithChanges(ctx, data.Workspace.ID, userID)
	if err == nil {
		s.recordMemberStatusAudit(r, "removed")
		s.recordTeamMemberAudit(r.Context(), workspace, requestTeamMemberActor(r, ""), teamMemberReasonWorkspaceMemberRemoved, removed, nil)
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) recordMemberStatusAudit(r *http.Request, action string) {
	err := s.store.MutateWorkspaceScoped(store.WithMetadataFields(r.Context(), "auditLog"), r.PathValue("workspaceKey"), "audit.workspace_member", r.PathValue("userId"), nil, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "users", ID: r.PathValue("userId")}}}, func(data *domain.Bootstrap) error {
		appendAudit(data, action, "workspace_member", r.PathValue("userId"), nil)
		return nil
	})
	if err != nil {
		log.Printf("member status audit: %v", err)
	}
}

func (s *server) updateTeamMember(w http.ResponseWriter, r *http.Request) {
	data, ok := s.store.WorkspaceSettingsMetadata(r.PathValue("workspaceKey"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	var input teamMembershipUpdateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Member == nil {
		writeError(w, http.StatusBadRequest, "member is required")
		return
	}
	member := *input.Member
	if input.Role == "" {
		input.Role = "member"
	}
	if input.Role != "member" && input.Role != "owner" {
		writeError(w, http.StatusBadRequest, "Team role must be owner or member")
		return
	}
	origin, err := requestedTeamMemberOrigin(input.Origin)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.authDisabled {
		teamID, userID := r.PathValue("teamId"), r.PathValue("userId")
		err := s.store.MutateWorkspace(r.Context(), r.PathValue("workspaceKey"), "team_member.updated", userID, input, func(workspace *domain.Bootstrap) error {
			materializeDevelopmentMembers(workspace)
			before := slices.Clone(workspace.TeamMembers)
			if !slices.ContainsFunc(workspace.Teams, func(team domain.Team) bool { return team.ID == teamID }) || !slices.ContainsFunc(workspace.Members, func(member domain.WorkspaceMember) bool { return member.User.ID == userID && member.Status == "active" }) || input.Role != "member" && input.Role != "owner" {
				return errInvalid
			}
			index := slices.IndexFunc(workspace.TeamMembers, func(member domain.TeamMember) bool { return member.TeamID == teamID && member.UserID == userID })
			if index >= 0 && workspace.TeamMembers[index].Managed {
				return store.ErrManagedTeamMembership
			}
			selfLeave := !member && userID == workspace.Viewer.ID
			if index >= 0 && workspace.TeamMembers[index].Role == "owner" && !selfLeave && (!member || input.Role != "owner") {
				owners := 0
				for _, membership := range workspace.TeamMembers {
					if membership.TeamID == teamID && membership.Role == "owner" {
						owners++
					}
				}
				if owners <= 1 {
					return store.ErrLastTeamOwner
				}
			}
			if !member && !slices.ContainsFunc(workspace.Members, func(member domain.WorkspaceMember) bool {
				return member.User.ID == userID && strings.EqualFold(member.Role, "guest")
			}) {
				ids := domain.TeamSubtreeIDs(workspace, []string{teamID})
				if slices.ContainsFunc(workspace.TeamMembers, func(member domain.TeamMember) bool {
					return member.UserID == userID && member.TeamID != teamID && slices.Contains(ids, member.TeamID)
				}) {
					return fmt.Errorf("%w: leave sub-teams before leaving their parent team", errInvalid)
				}
			}
			if member {
				if index >= 0 {
					workspace.TeamMembers[index].Role = input.Role
					if origin != "" {
						workspace.TeamMembers[index].Origin = origin
					}
				} else {
					added := origin
					if added == "" {
						added = defaultTeamMemberOrigin(r)
					}
					workspace.TeamMembers = append(workspace.TeamMembers, domain.TeamMember{TeamID: teamID, UserID: userID, Role: input.Role, JoinedAt: time.Now().UTC(), Origin: added})
				}
			} else if index >= 0 {
				workspace.TeamMembers = slices.Delete(workspace.TeamMembers, index, index+1)
			}
			domain.SyncTeamAncestorMembers(workspace)
			if unchangedEdit(before, workspace.TeamMembers) {
				return store.ErrNoMutation
			}
			developmentTeamMemberAudit(workspace, r, "", teamMemberDiff(before, workspace.TeamMembers, userID, teamID), nil)
			return nil
		})
		if err != nil {
			respondMutation(w, err, http.StatusNoContent, nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	request := store.TeamMembershipChangeRequest{WorkspaceID: data.Workspace.ID, TeamID: r.PathValue("teamId"), UserID: r.PathValue("userId"), Member: member, Role: input.Role, Origin: origin, SetOrigin: origin != ""}
	if origin == "" {
		request.Origin = defaultTeamMemberOrigin(r)
	}
	if _, err := s.changeTeamMember(r, r.PathValue("workspaceKey"), data.Workspace.ID, request); err != nil {
		if errors.Is(err, errTeamOwnerRequired) {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		writeTeamMemberError(w, err, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: token, Path: "/", HttpOnly: true, Secure: secureCookie(r), SameSite: http.SameSiteLaxMode, Expires: expires, MaxAge: int(time.Until(expires).Seconds())})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", HttpOnly: true, Secure: secureCookie(r), SameSite: http.SameSiteLaxMode, Expires: time.Unix(1, 0), MaxAge: -1})
}

func devAuthTokens() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("FLOW_DEV_AUTH_TOKENS")), "true")
}

func canCommentIssue(data domain.Bootstrap, issue domain.Issue, roleRank int) bool {
	canComment := roleRank >= issuePermissionRank("commenter")
	if !canComment && roleRank >= issuePermissionRank("viewer") && data.ViewerRole != "guest" {
		// Public teams are readable by every workspace member, and those
		// members can participate in the discussion even when they are not
		// explicitly listed as team members. Explicitly shared private issues
		// remain read-only unless granted commenter access.
		settings := data.TeamSettings[issue.Team.ID]
		canComment = !issue.Team.Private && !strings.EqualFold(settings.Access, "private") && !strings.EqualFold(settings.Access, "restricted")
	}
	return canComment
}
