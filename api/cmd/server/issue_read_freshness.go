package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type issueReadSnapshotKey struct{}
type issueReadRetryKey struct{}

type issueReadAttempt struct {
	*store.IssueReadSnapshot
	request http.Request
}

func (s *server) issueReadUsesSQL(r *http.Request, workspace string) bool {
	if r.Method != http.MethodGet || workspace == "" || s.coordinator == nil ||
		!s.store.BoundedMetadataEnabled() || !s.store.RecordJournalReady() || !boundedIssueAuthorizationRequest(r) {
		return false
	}
	mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if mux == nil {
		return false
	}
	_, pattern := mux.Handler(r)
	switch pattern {
	case "GET /api/issue-records/{id}", "GET /api/issue-records/{id}/history",
		"GET /api/issue-records", "GET /api/issue-records/groups":
		args := r.URL.Query()
		return args.Get("releaseId") == "" && args.Get("includeStatusHistory") != "true"
	}
	return false
}

func (s *server) pinIssueRead(w http.ResponseWriter, r *http.Request, workspace string) bool {
	read, err := s.store.BeginIssueReadSnapshot(r.Context(), workspace)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "workspace not found")
		return false
	}
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return false
	}
	if !registerRequestReadClose(r.Context(), read.Close) {
		read.Close()
		issueRecordsErrorFor(w, r, store.ErrBoundedMetadataCoverage)
		return false
	}
	attempt := &issueReadAttempt{IssueReadSnapshot: read, request: *r}
	*r = *r.WithContext(context.WithValue(read.Context(), issueReadSnapshotKey{}, attempt))
	return true
}

func (s *server) writeIssueRead(w http.ResponseWriter, r *http.Request, data any) {
	if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok {
		live, err := read.End()
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		if !s.authDisabled {
			if err := s.issueReadCredentialValid(live, r); err != nil {
				issueRecordsErrorFor(w, r, err)
				return
			}
			// Identity provider rules and session MFA can change independently
			// of the workspace epoch.
			if _, key := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); !key {
				data, _, err := s.requestIssueQueryAccess(r)
				if err != nil {
					issueRecordsErrorFor(w, r, err)
					return
				}
				if !s.authorizeAuthenticationPolicy(w, r.WithContext(live), data, data.ViewerRole) {
					return
				}
			}
		}
		if err := read.Validate(); err != nil {
			if errors.Is(err, store.ErrResourceAccessChanged) {
				if s.retryIssueRead(w, live, read) {
					return
				}
				// Only a fresh refusal establishes that the reader lost access.
				read.Close()
				if live.Err() == nil && s.accessRefusedNow(read.request.WithContext(live)) {
					err = store.ErrAuthForbidden
				}
			}
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, data)
}

// Reauthorize and rerun the GET once using a fresh snapshot when policy
// changes during the read. The request's rate limit was
// already charged, and the first attempt wrote no response.
func (s *server) retryIssueRead(w http.ResponseWriter, live context.Context, read *issueReadAttempt) bool {
	mux, ok := live.Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if !ok || live.Value(issueReadRetryKey{}) != nil || live.Err() != nil {
		return false
	}
	read.Close()
	req := read.request.WithContext(context.WithValue(live, issueReadRetryKey{}, true))
	if s.authorizeWorkspaceRequest(w, req, authUser(req)) {
		mux.ServeHTTP(w, req)
	}
	return true
}

// writePolicyMoved answers 503 when a read failed only because the workspace's
// access policy moved while it ran. It does not repeat the read. False leaves
// the caller's own answer in place. A live refusal replaces err with that denial.
func (s *server) writePolicyMoved(w http.ResponseWriter, r *http.Request, err *error) bool {
	if !errors.Is(*err, store.ErrResourceAccessChanged) && !errors.Is(*err, store.ErrAccessPolicyMoved) {
		return false
	}
	if !s.authDisabled {
		check := r
		if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok {
			read.Close()
			check = &read.request
		}
		if s.accessRefusedNow(check) {
			*err = store.ErrAuthForbidden
			return false
		}
	}
	if isPublicDirectoryRequest(r) {
		logDirectoryRefusal(r, "handler", "resource_access_changed")
	} else {
		logResourceReadFailure(r, "handler", "access_changed")
	}
	setRetryAfter(w, busyDeadlineRetryAfter)
	writeAPIError(w, http.StatusServiceUnavailable, apiErrorUnavailable, "Workspace snapshot is busy; retry later")
	return true
}

// accessRefusedNow repeats the request's access check against the live policy
// and discards its response. A check that could not decide (a busy or
// unavailable store) is no refusal.
func (s *server) accessRefusedNow(r *http.Request) bool {
	// Workspace authorization expects an already authenticated API key.
	if _, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && errors.Is(s.validateReadCredential(r), store.ErrAuthForbidden) {
		return true
	}
	// The check must not ask the middleware to run the whole request again.
	check := r.WithContext(context.WithValue(r.Context(), authorizationRetryKey{}, nil))
	answer := &scimBulkRecorder{header: http.Header{}}
	allowed := s.authorizeWorkspaceRequest(answer, check, authUser(check))
	if read, ok := check.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok {
		read.Close()
	}
	return !allowed && slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}, answer.status)
}

// Authentication preceded the SQL snapshot. Recheck the credential as well
// as the epoch so a revocation in that interval cannot authorize delivery.
func (s *server) issueReadCredentialValid(ctx context.Context, r *http.Request) error {
	credential, ok := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	if !ok {
		return store.ErrAuthForbidden
	}
	if credential.apiKey != nil {
		return s.requestAPIKeyCredentialValid(ctx, r)
	}
	valid, err := s.store.SessionValid(ctx, credential.sessionToken, credential.userID)
	if err != nil {
		return err // A failed session read is not a denial (database outages answer 503).
	}
	if !valid {
		return store.ErrAuthForbidden
	}
	return nil
}

// Direct consumers can supply an already authorized principal without an
// HTTP credential. Recheck credentials admitted by the HTTP middleware.
func (s *server) validateReadCredential(r *http.Request) error {
	if _, authenticated := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential); authenticated {
		err := s.issueReadCredentialValid(r.Context(), r)
		if errors.Is(err, store.ErrAuthInvalid) || errors.Is(err, store.ErrAuthExpired) || errors.Is(err, sql.ErrNoRows) {
			return store.ErrAuthForbidden
		}
		return err
	}
	return nil
}

func (s *server) requestAPIKeyCredentialValid(ctx context.Context, r *http.Request) error {
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	current, err := s.recheckAdmittedAPIKey(ctx, workspaceKey(r), credential)
	if err != nil {
		return err
	}
	// REST may have already used the admitted policy to select records or
	// authorize a write. Require that policy to still hold.
	if !admittedKeyPolicyHolds(r, credential.apiKey, current.Key) {
		return store.ErrAuthForbidden
	}
	return nil
}

func admittedKeyPolicyHolds(r *http.Request, key *domain.APIKey, current domain.APIKey) bool {
	return (current.Scopes == nil) == (key.Scopes == nil) && slices.Equal(current.Scopes, key.Scopes) &&
		apiKeyTeamRestrictionSelected(current) == apiKeyTeamRestrictionSelected(*key) && slices.Equal(current.TeamIDs, key.TeamIDs) &&
		apiKeyAllowsRequest(r, current)
}

func (s *server) recheckAdmittedAPIKey(ctx context.Context, workspace string, credential authenticatedCredential) (store.APIKeyAuthentication, error) {
	key := credential.apiKey
	if key == nil {
		return store.APIKeyAuthentication{}, store.ErrAuthForbidden
	}
	current, err := s.store.AuthenticateAPIKeyRecord(ctx, workspace, key.SecretHash, applicationApproved)
	if err != nil {
		return store.APIKeyAuthentication{}, err
	}
	if current.Key.ID != key.ID || current.Key.Actor != key.Actor || current.User.ID != credential.userID {
		return store.APIKeyAuthentication{}, store.ErrAuthForbidden
	}
	return current, nil
}
