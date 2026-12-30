package main

// Writes admitted from one SQL snapshot instead of the installed-workspace wait.
// To move a route, add its mux pattern to routeWriteModes:
//   - target names the record from the request shape alone; "" keeps the old wait.
//   - grant checks target in r.Context()'s snapshot, never in the installed copy.
//     Role gates and key scopes have passed; admitted.key's team limit has not.
//   - prepare, if set, does the handler's other reads in that snapshot. False:
//     it has written the response.
//   - The snapshot ends, then the live credential and epoch are checked; a moved
//     epoch restarts the request up to restarts times.
//   - The handler reads writeAdmissionFrom(r.Context()). Its writer must hold the
//     authority with store.lockWriteAuthority in the transaction, after its row
//     locks; s.authorizeInstalledWrite falls back, s.restartWrite asks for a new
//     admission after a rolled-back epoch conflict.

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type routeWriteRule struct {
	target   func(*server, *http.Request) string
	grant    func(*server, *http.Request, *writeAdmission) (bool, error)
	prepare  func(*server, http.ResponseWriter, *http.Request, *writeAdmission) bool
	keys     bool // Also personal API keys and OAuth user tokens. Applications always wait.
	restarts int
}

const desktopAckPattern = "POST /api/desktop-notifications/ack"

var personalPointWrite = &routeWriteRule{target: func(_ *server, r *http.Request) string { return authUser(r).ID }, grant: personalSettingsGrant, restarts: 1}

var routeWriteModes = map[string]*routeWriteRule{
	desktopAckPattern:               personalPointWrite,
	"PATCH /api/account/settings":   {target: personalSettingsTarget, grant: personalSettingsGrant, restarts: 1},
	"POST /api/documents":           {target: documentSaveTarget, grant: documentWriteGrant, restarts: 1},
	"PATCH /api/documents/{id}":     {target: documentSaveTarget, grant: documentWriteGrant, restarts: 1},
	"PATCH /api/issue-records/{id}": {target: issueUpdateTarget, grant: issueUpdateGrant, prepare: prepareAdmittedIssueUpdate, keys: true, restarts: 5},
	"PATCH /api/projects/{id}":      {target: projectSummaryTarget, grant: projectSummaryGrant, restarts: 1},

	"POST /api/issue-records/{id}/reactions":                           discussionWriteRule,
	"POST /api/issue-records/{id}/comments":                            discussionWriteRule,
	"PATCH /api/issue-records/{id}/comments/{commentId}":               discussionWriteRule,
	"DELETE /api/issue-records/{id}/comments/{commentId}":              discussionWriteRule,
	"POST /api/issue-records/{id}/comments/{commentId}/reactions":      discussionWriteRule,
	"PUT /api/issue-records/{id}/comments/{commentId}/subscription":    discussionWriteRule,
	"DELETE /api/issue-records/{id}/comments/{commentId}/subscription": discussionWriteRule,
	"POST /api/issues/{id}/reactions":                                  discussionWriteRule,
	"POST /api/issues/{id}/comments":                                   discussionWriteRule,
	"PATCH /api/issues/{id}/comments/{commentId}":                      discussionWriteRule,
	"DELETE /api/issues/{id}/comments/{commentId}":                     discussionWriteRule,
	"POST /api/issues/{id}/comments/{commentId}/reactions":             discussionWriteRule,
	"PUT /api/issues/{id}/comments/{commentId}/subscription":           discussionWriteRule,
	"DELETE /api/issues/{id}/comments/{commentId}/subscription":        discussionWriteRule,
}

type writeAdmissionKey struct{}

// writeAdmission is the authority one request was admitted with.
type writeAdmission struct {
	rule                   *routeWriteRule
	workspace, workspaceID string
	target, actor          string
	documentReadOnly       bool
	commentDeleteErr       error  // Checked again against the live session and epoch before responding.
	documentID             string // Canonical identity behind a document alias.
	epoch                  string // Policy epoch of the snapshot.
	sessionCheck           store.DocumentSaveCheck
	session                string         // Session token, empty for a key.
	key                    *domain.APIKey // Nil for a browser session.
	installed              bool           // The handler fell back to the installed workspace.
	issueUpdate            *issueUpdatePlan
	recent                 struct{ Type, ID string }
	projectAccess          store.AccessContext

	// The viewer's policy and records a grant read, for its handler.
	granted domain.Bootstrap
}

func writeAdmissionFrom(ctx context.Context) *writeAdmission {
	admitted, _ := ctx.Value(writeAdmissionKey{}).(*writeAdmission)
	return admitted
}

// Decide whether the request can restart before a refresh can change admission.
func (s *server) writeRetryRule(r *http.Request) *routeWriteRule {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions ||
		s.authDisabled || s.store == nil || !s.store.BoundedMetadataEnabled() {
		return nil
	}
	mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if mux == nil {
		return nil
	}
	_, pattern := mux.Handler(r)
	// Existing comments use the transaction-local discussion writer even
	// on a single server. Creation and issue reactions keep their own paths.
	if s.coordinator == nil && pattern != desktopAckPattern &&
		!(routeWriteModes[pattern] == discussionWriteRule && strings.Contains(pattern, "/comments/{commentId}")) {
		return nil
	}
	if (pattern == "POST /api/recent" || pattern == "POST /api/realtime/presence") && s.pointRoute(r) {
		return personalPointWrite
	}
	return routeWriteModes[pattern]
}

func (s *server) routeWriteRule(r *http.Request) *routeWriteRule {
	rule := s.writeRetryRule(r)
	if rule == personalPointWrite && r.Method+" "+r.URL.Path != desktopAckPattern &&
		(!s.peerSnapshot(r, workspaceKey(r)) || !(recentPointRequest(r) || presencePointRequest(r))) {
		return nil
	}
	return rule
}

// writeAdmissionFor returns nil when the request must wait for the installed
// workspace. The result is not an authorization until grantWrite.
func (s *server) writeAdmissionFor(r *http.Request, workspace string) *writeAdmission {
	rule := s.routeWriteRule(r)
	if rule == nil || workspace == "" || workspace != workspaceKey(r) || writeAdmissionFrom(r.Context()) != nil ||
		!s.store.RecordJournalReady() || !s.store.HasWorkspace(workspace) {
		return nil
	}
	admitted := &writeAdmission{rule: rule, workspace: workspace}
	if !admitted.bindCredential(r) {
		return nil
	}
	if recentPointRequest(r) {
		peekRequestJSON(r, &admitted.recent)
	} else if presencePointRequest(r) {
		peekRequestJSON(r, &struct{}{})
	}
	if admitted.target = rule.target(s, r); admitted.target == "" {
		return nil
	}
	return admitted
}

// bindCredential accepts the credential that authenticated this request. An
// application's grants still come from the installed team directory.
func (a *writeAdmission) bindCredential(r *http.Request) bool {
	user := authUser(r)
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	if _, chat := chatIdentityFromRequest(r); chat || user.ID == "" || !user.Active || user.Deleted || user.App ||
		strings.HasPrefix(user.ID, "app_") || credential.userID != user.ID {
		return false
	}
	a.actor = user.ID
	if credential.apiKey != nil {
		key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
		if !a.rule.keys || !ok || key.ID != credential.apiKey.ID || key.Actor == "app" || credential.sessionToken != "" {
			return false
		}
		a.key = credential.apiKey
		return true
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || r.Header.Get("Authorization") != "" || user.Via != nil || user.OAuthClientID != "" ||
		r.Context().Value(apiKeyContextKey{}) != nil || credential.sessionToken == "" || credential.sessionToken != cookie.Value {
		return false
	}
	a.session = credential.sessionToken
	return true
}

// grantWrite checks the resource in the snapshot that supplied the workspace
// policy, releases it, then checks the live credential and epoch, so the writer
// never waits for a connection this request holds. False: the response is
// written, or the request restarts.
func (s *server) grantWrite(w http.ResponseWriter, r *http.Request, admitted *writeAdmission, data domain.Bootstrap) bool {
	workspaceID := data.Workspace.ID
	admitted.workspaceID = workspaceID
	restart := writeRestartFrom(r)
	if restart != nil && restart.admitted != nil && !restart.admitted.sameWrite(admitted) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return false
	}
	read := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	pinned, epoch := read.Authority()
	admitted.epoch = epoch
	installed := read.collections.NeedsInstalledWrite()
	if state := commentRetryFrom(r); state != nil && state.retry != nil {
		// The remaining attempts belong to the ordinary comment writer.
		// Rebuild its authorization and notification inputs together.
		installed = true
	}
	allowed, err := false, error(nil)
	if !installed && workspaceID != "" && pinned == workspaceID {
		allowed, err = admitted.rule.grant(s, r, admitted)
		installed = admitted.installed
	}
	if allowed && recentPointRequest(r) {
		var point *store.PointAuthorization
		point, allowed, err = s.store.BeginRecentAuthorization(r.Context(), admitted.workspace, admitted.actor, nil, strings.TrimSpace(admitted.recent.Type), strings.TrimSpace(admitted.recent.ID))
		point.Close()
	}
	var authority *store.WriteAuthority
	if allowed && err == nil {
		authority, err = read.WriteAuthority(admitted.actor, admitted.session, workspaceSessionDuration(data.WorkspaceSettings), admitted.key)
	}
	// Preparation needs this snapshot. Release any answer only after
	// rechecking the credential and epoch outside it.
	var answer *scimBulkRecorder
	if allowed && err == nil && admitted.rule.prepare != nil {
		held := &scimBulkRecorder{header: http.Header{}}
		// Preparation can answer the request. Share the decision with the
		// handler and any admission retries through writeRestart.
		prepared := false
		prepare := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			prepared = admitted.rule.prepare(s, w, r, admitted)
		}))
		// A tool's own request has spent the caller's budget already.
		if _, tool := w.(*toolRecorder); !tool {
			prepare = s.limitAuthenticatedAPI(prepare)
		}
		prepare.ServeHTTP(held, r)
		if !prepared {
			answer = held
		}
	}
	live, endErr := read.End()
	read.Close()
	if authority != nil {
		live = store.WithWriteAuthority(live, authority)
	}
	*r = *r.WithContext(context.WithValue(live, writeAdmissionKey{}, admitted))
	if err == nil {
		err = endErr
	}
	if err == nil && installed && workspaceID != "" && pinned == workspaceID {
		if body := requestDocumentBody(r); body != nil && admitted.rule == routeWriteModes["PATCH /api/documents/{id}"] {
			body.installedSave = true
		}
		if !s.authorizeInstalledWrite(w, r) {
			return false
		}
		// The handler now uses the ordinary writer, including on a document create.
		*r = *r.WithContext(context.WithValue(r.Context(), writeAdmissionKey{}, nil))
		return true
	}
	if err == nil && allowed {
		if admitted.key == nil {
			err = read.ValidateSummarySession(admitted.session, admitted.actor)
		} else if err = read.Validate(); err == nil {
			err = s.validateReadCredential(r)
		}
		if err == nil {
			// The epoch still matches, so the duration setting does too.
			err = authority.CheckDeadline()
		}
		if admitted.key == nil && !errors.Is(err, store.ErrDatabaseWriteBusy) && errors.Is(err, store.ErrAuthForbidden) && authority.CheckDeadline() != nil {
			writeExpiredAdmission(w, r)
			return false
		}
		if err == nil && answer != nil {
			if answer.status != 0 {
				// authenticate does this for a request that reaches its handler.
				s.stampLocalStoreResponse(w, r, workspaceKey(r))
				scope := ""
				if admitted.key != nil {
					scope = workspaceKey(r)
				}
				recordFileSigningPrincipal(r.Context(), authUser(r), admitted.key, scope)
				maps.Copy(w.Header(), answer.header)
				w.WriteHeader(answer.status)
				_, _ = answer.body.WriteTo(w)
			}
			return false
		}
		if err == nil {
			return true
		}
		if s.restartWrite(r, err) {
			return false
		}
	}
	writeAdmissionDenied(w, r, err)
	return false
}

// An inferred workspace governs this request only. Leave the browser's
// current account session alone even when the admitted session has ended.
func writeExpiredAdmission(w http.ResponseWriter, r *http.Request) {
	if !inferredAccountWorkspace(r) {
		clearSessionCookie(w, r)
	}
	writeError(w, http.StatusUnauthorized, "Your workspace session has expired")
}

func writeAdmissionDenied(w http.ResponseWriter, r *http.Request, err error) {
	if !writeAuthorizationReadFailure(w, r, err) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
	}
}

// authorizeInstalledWrite repeats authorization with the installed wait. The
// admission stays on the request, so no second snapshot can be admitted.
func (s *server) authorizeInstalledWrite(w http.ResponseWriter, r *http.Request) bool {
	if admitted := writeAdmissionFrom(r.Context()); admitted != nil {
		admitted.installed = true
	}
	if !s.authorizeWorkspaceRequest(w, r, authUser(r)) {
		// An inline create switches writers before its callback runs. A
		// failed read here leaves no create for the claimed key to cover.
		if body := requestDocumentBody(r); r.Method == http.MethodPost && body != nil && body.installedSave {
			markCreateReceiptRefused(w)
		}
		return false
	}
	releaseColdWriteProjection(r)
	return true
}

type writeRestartKey struct{}

// writeRestart outlives the attempts of one request. It keeps the identity of
// the first admission and none of its reads.
type writeRestart struct {
	patchDeadline time.Time
	desktopAck    *store.DesktopAckInput
	admitted      *writeAdmission
	count         int
	requested     bool
	rolledBack    bool // The last attempt's writer rolled back: it stored nothing.
	rate          *apiRateDecision
	rateSubject   apiRateSubject
}

func writeRestartFrom(r *http.Request) *writeRestart {
	restart, _ := r.Context().Value(writeRestartKey{}).(*writeRestart)
	return restart
}

func (a *writeAdmission) sameWrite(b *writeAdmission) bool {
	return a.rule == b.rule && a.actor == b.actor && a.workspaceID == b.workspaceID && a.target == b.target &&
		a.session == b.session && (a.key == nil) == (b.key == nil) && (a.key == nil || a.key.ID == b.key.ID)
}

// restartWrite asks for a new admission after the policy moved. A handler may
// call it only when its writer has rolled back; it then returns at once.
func (s *server) restartWrite(r *http.Request, err error) bool {
	restart, admitted := writeRestartFrom(r), writeAdmissionFrom(r.Context())
	if restart == nil || admitted == nil || store.MayHaveCommitted(err) || !errors.Is(err, store.ErrResourceAccessChanged) {
		return false
	}
	restart.rolledBack = true
	if errors.Is(err, store.ErrDatabaseWriteBusy) || restart.count >= admitted.rule.restarts {
		return false
	}
	restart.count++
	restart.admitted, restart.requested = admitted, true
	return true
}

func retryWriteAdmission(w http.ResponseWriter, r *http.Request, next http.Handler) {
	prepareAuthorizationBody(r)
	header := w.Header().Clone()
	restart := &writeRestart{}
	ctx := context.WithValue(r.Context(), writeRestartKey{}, restart)
	for {
		restart.requested, restart.rolledBack = false, false
		next.ServeHTTP(w, r.WithContext(ctx))
		if !restart.requested {
			return
		}
		clear(w.Header())
		maps.Copy(w.Header(), header)
		if err := r.Context().Err(); err != nil {
			writeAuthorizationReadFailure(w, r, err)
			return
		}
		// The attempt's reads have closed. Authenticate again from the
		// original request and a new snapshot.
	}
}
