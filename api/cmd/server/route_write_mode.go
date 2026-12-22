package main

// Writes admitted from one SQL snapshot instead of the installed-workspace wait.
// To move a route, add its mux pattern to routeWriteModes:
//   - target names the record from the request shape alone; "" keeps the old wait.
//   - grant checks target in r.Context()'s snapshot, never in the installed copy.
//     Role gates and key scopes have passed; admitted.key's team limit has not.
//   - prepare, if set, does the handler's other reads in that snapshot. False:
//     it has written the response.
//   - The snapshot ends, then the live credential and epoch are checked; a moved
//     epoch restarts the request up to restarts times. After that, only access
//     that is refused now is a denial; anything else is 503.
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

var routeWriteModes = map[string]*routeWriteRule{
	"POST /api/documents":           {target: documentSaveTarget, grant: documentSaveGrant, restarts: 1},
	"PATCH /api/documents/{id}":     {target: documentSaveTarget, grant: documentSaveGrant, restarts: 1},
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
	documentID             string         // Canonical identity behind a document alias.
	epoch                  string         // Policy epoch of the snapshot.
	session                string         // Session token, empty for a key.
	key                    *domain.APIKey // Nil for a browser session.
	installed              bool           // The handler fell back to the installed workspace.
	issueUpdate            *issueUpdatePlan

	// The viewer's policy and records a grant read, for its handler.
	granted domain.Bootstrap
}

func writeAdmissionFrom(ctx context.Context) *writeAdmission {
	admitted, _ := ctx.Value(writeAdmissionKey{}).(*writeAdmission)
	return admitted
}

func (s *server) routeWriteRule(r *http.Request) *routeWriteRule {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions ||
		s.authDisabled || s.coordinator == nil || s.store == nil || !s.store.BoundedMetadataEnabled() {
		return nil
	}
	mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if mux == nil {
		return nil
	}
	_, pattern := mux.Handler(r)
	return routeWriteModes[pattern]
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
	restart, _ := r.Context().Value(writeRestartKey{}).(*writeRestart)
	if restart != nil && restart.admitted != nil && !restart.admitted.sameWrite(admitted) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return false
	}
	read := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	pinned, epoch := read.Authority()
	admitted.epoch = epoch
	allowed, err := false, error(nil)
	if workspaceID != "" && pinned == workspaceID {
		allowed, err = admitted.rule.grant(s, r, admitted)
	}
	var authority *store.WriteAuthority
	if allowed && err == nil {
		authority, err = read.WriteAuthority(admitted.actor, admitted.session, workspaceSessionDuration(data.WorkspaceSettings), admitted.key)
	}
	answered := allowed && err == nil && admitted.rule.prepare != nil && !admitted.rule.prepare(s, w, r, admitted)
	live, endErr := read.End()
	read.Close()
	if authority != nil {
		live = store.WithWriteAuthority(live, authority)
	}
	*r = *r.WithContext(context.WithValue(live, writeAdmissionKey{}, admitted))
	if answered {
		return false
	}
	if err == nil {
		err = endErr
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
		if err == nil {
			return true
		}
		if s.restartWrite(r, err) {
			return false
		}
		if errors.Is(err, store.ErrResourceAccessChanged) && restart != nil && restart.count > 0 && s.writeRefusedNow(r) {
			err = store.ErrAuthForbidden
		}
	}
	writeAdmissionDenied(w, r, err)
	return false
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
		return false
	}
	releaseColdWriteProjection(r)
	return true
}

type writeRestartKey struct{}

// writeRestart outlives the attempts of one request. It keeps the identity of
// the first admission and none of its reads.
type writeRestart struct {
	admitted  *writeAdmission
	count     int
	requested bool
}

func (a *writeAdmission) sameWrite(b *writeAdmission) bool {
	return a.rule == b.rule && a.actor == b.actor && a.workspaceID == b.workspaceID && a.target == b.target &&
		a.session == b.session && (a.key == nil) == (b.key == nil) && (a.key == nil || a.key.ID == b.key.ID)
}

// restartWrite asks for a new admission after the policy moved. A handler may
// call it only when its writer has rolled back; it then returns at once.
func (s *server) restartWrite(r *http.Request, err error) bool {
	restart, _ := r.Context().Value(writeRestartKey{}).(*writeRestart)
	admitted := writeAdmissionFrom(r.Context())
	if restart == nil || admitted == nil || !errors.Is(err, store.ErrResourceAccessChanged) || restart.count >= admitted.rule.restarts {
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
		restart.requested = false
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

type writeRequestKey struct{}

// keepWriteRequest keeps a write as it was before its authorization, without
// the reads and grants that one attaches, for writeRefusedNow.
func keepWriteRequest(r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return
	}
	kept := *r
	*r = *r.WithContext(context.WithValue(r.Context(), writeRequestKey{}, &kept))
}

// writeRefusedNow checks a rolled-back write's access once more, on a new
// snapshot, after the policy moved and no restart is left. The write does not
// run again, and a check that could not decide is no refusal.
func (s *server) writeRefusedNow(r *http.Request) bool {
	kept, _ := r.Context().Value(writeRequestKey{}).(*http.Request)
	if kept == nil || r.Context().Err() != nil {
		return false
	}
	// What earlier attempts of the request left behind must not answer for
	// this check. A policy that moves during it asks this restart for another
	// attempt, which nobody runs, instead of being a denial.
	ctx := context.WithValue(kept.Context(), writeAdmissionKey{}, nil)
	ctx = context.WithValue(ctx, writeRestartKey{}, &writeRestart{})
	ctx = context.WithValue(ctx, commentRetryKey{}, nil)
	ctx = context.WithValue(ctx, issueRecordAuthorizationKey{}, nil)
	ctx = context.WithValue(ctx, issueRequestAccessKey{}, nil)
	return s.accessRefusedNow(kept.WithContext(ctx))
}
