package main

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"time"

	"flow/api/internal/store"
)

type commentRetryKey struct{}

// The two passes are sequential. Carry the original request budget and
// identity across them, never an authorization read or an installed source.
type commentRetry struct {
	retry       *store.NativeCommentRetry
	reads       int
	workspace   string
	workspaceID string
	session     string
	actor       string
	issue       string
	rate        *apiRateDecision
}

func commentRetryFrom(r *http.Request) *commentRetry {
	state, _ := r.Context().Value(commentRetryKey{}).(*commentRetry)
	return state
}

func canRetryComment(r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/comments") || r.URL.RawQuery != "" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("Authorization") != "" ||
		commentRetryFrom(r) != nil || r.Context().Value(requestResourceReadsKey{}) != nil || !store.InteractiveWrite(r.Context()) {
		return false
	}
	parts, ok := scaleEscapedRouteParts(r, "/api/issue-records/{id}/comments")
	// boundedLegacyIssueWrites rewrites the path but preserves the request URI.
	return ok && len(parts) == 4 && !issueIdentifierPattern.MatchString(parts[2]) &&
		(r.RequestURI == r.URL.Path || r.RequestURI == "/api/issues/"+parts[2]+"/comments")
}

func retryCommentAuthorization(w http.ResponseWriter, r *http.Request, next http.Handler) {
	prepareAuthorizationBody(r)
	header := w.Header().Clone()
	state := &commentRetry{}
	ctx := context.WithValue(r.Context(), commentRetryKey{}, state)
	next.ServeHTTP(w, r.WithContext(ctx))
	if state.retry == nil {
		return
	}
	clear(w.Header())
	maps.Copy(w.Header(), header)
	if err := ctx.Err(); err != nil {
		writeAuthorizationReadFailure(w, r, err)
		return
	}
	if !time.Now().Before(store.WriteAdmissionFrom(ctx).Deadline()) {
		writeAuthorizationReadFailure(w, r, context.DeadlineExceeded)
		return
	}
	next.ServeHTTP(w, r.WithContext(ctx))
}

func (state *commentRetry) sameSession(r *http.Request) bool {
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	return credential.apiKey == nil && state.session != "" && state.session == credential.sessionToken &&
		state.actor == credential.userID && state.actor == authUser(r).ID && state.workspace == workspaceKey(r)
}

func (state *commentRetry) restart(r *http.Request, err error, workspaceID, issue string) bool {
	retry, ok := err.(*store.NativeCommentRetry)
	if !ok || state == nil || state.retry != nil || state.reads >= 3 {
		return false
	}
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	state.workspace, state.workspaceID, state.issue = workspaceKey(r), workspaceID, issue
	state.session, state.actor = credential.sessionToken, credential.userID
	state.retry = retry
	return true
}
