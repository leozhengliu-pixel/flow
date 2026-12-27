package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type issueReadSnapshotKey struct{}
type issueReadRetryKey struct{}
type installedAnchorKey struct{}

type issueReadRetry struct {
	workspaceID    string
	anchorRetry    bool
	projectRetried bool
	rate           *apiRateDecision
	rateSubject    apiRateSubject
}

type issueReadAttempt struct {
	*store.IssueReadSnapshot
	detached                      context.Context
	request                       http.Request
	collections                   store.WriteCollections
	detail                        issueDetailStart
	anchorRetry                   error
	browser, browserPolicyChecked bool
	// moved can answer when the policy moved again during the rerun and the
	// caller still has access. It receives the live request context.
	moved func(context.Context) bool
}

func pinnedProjectList(r *http.Request) bool {
	_, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	return pinned && r.URL.Path == "/api/projects"
}

func (s *server) pinIssueRead(w http.ResponseWriter, r *http.Request, workspace string) bool {
	fields := store.WriteCollections{ProjectDetail: projectDetailRequest(r), DocumentDetail: r.Method == http.MethodGet && documentPointRead(r)}
	if body := requestDocumentBody(r); body != nil && documentBodyRoute(r) {
		fields.Documents = true
		fields.Projects = r.Method == http.MethodPatch || body.input.ProjectIDs != nil
	} else if boundedIssuePointPatchRequest(r) {
		var input domain.IssueUpdateInput
		if peekStrictRequestJSON(r, &input) {
			fields.Projects = input.ProjectID != nil && *input.ProjectID != ""
			fields.Cycles = input.CycleID != nil && *input.CycleID != ""
		}
	}
	read, err := s.store.BeginIssueReadSnapshot(r.Context(), workspace, &fields)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "workspace not found")
		return false
	}
	if err != nil {
		// Registered writes now reserve their policy read here, before
		// reaching the handler's ordinary write admission reporting.
		if store.InteractiveWrite(r.Context()) && errors.Is(err, store.ErrMetadataWorkBudget) {
			noteWriteRefusal(w, err)
		}
		issueRecordsErrorFor(w, r, err)
		return false
	}
	if !registerRequestReadClose(r.Context(), read.Close) {
		read.Close()
		issueRecordsErrorFor(w, r, store.ErrBoundedMetadataCoverage)
		return false
	}
	retry, again := r.Context().Value(issueReadRetryKey{}).(issueReadRetry)
	original, folded := r.Context().Value(searchCheckpointAttemptKey{}).(string)
	if r.URL.Path == "/api/sync/changes" {
		original, folded = r.Context().Value(checkpointReadAttemptKey{}).(string)
	}
	if again || folded {
		if id, _ := read.Authority(); id == "" || again && (retry.anchorRetry || id != retry.workspaceID) || folded && id != original {
			writeError(w, http.StatusForbidden, "Workspace access required")
			return false
		}
	}
	if outer, _ := r.Context().Value(authorizationRetryKey{}).(*authorizationRetry); outer != nil && (fields.ProjectDetail || s.ownedIssueBootstrap(r) ||
		r.URL.Path == "/api/sync/manifest" || r.URL.Path == "/api/sync/changes" || r.URL.Path == "/api/resource-windows/members") {
		outer.read.workspaceID, _ = read.Authority()
	}
	attempt := &issueReadAttempt{IssueReadSnapshot: read, request: *r, collections: fields, detail: startIssueDetail()}
	// Only the authenticated browser session can lend its unfiltered
	// principal and session row to other reads of this snapshot.
	if !s.authDisabled {
		var browser writeAdmission
		if credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential); credential.apiKey == nil && browser.bindCredential(r) {
			read.BindBrowserSession(browser.actor, browser.session)
			attempt.browser = true
		}
	}
	ctx := read.Context()
	if r.URL.Path == "/api/search" || r.URL.Path == "/api/search/semantic" {
		ctx = read.SearchContext()
	}
	*r = *r.WithContext(context.WithValue(ctx, issueReadSnapshotKey{}, attempt))
	return true
}

func (s *server) writeIssueRead(w http.ResponseWriter, r *http.Request, data any) {
	if s.validateIssueRead(w, r, nil) {
		writeJSON(w, http.StatusOK, data)
	}
}

// validateIssueRead ends the pinned transaction and rechecks the live
// credential and epoch. False means a denial or retry took over the response.
func (s *server) validateIssueRead(w http.ResponseWriter, r *http.Request, beforeRetry func()) bool {
	read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	anchor, installed := r.Context().Value(installedAnchorKey{}).(*store.IssueReadSnapshot)
	if pinned || installed {
		live, err := r.Context(), error(nil)
		switch {
		case !pinned:
			read = &issueReadAttempt{IssueReadSnapshot: anchor, request: *r}
		case read.detached != nil:
			live = read.detached
		default:
			live, err = read.End()
		}
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return false
		}
		if deadline, ok := r.Context().Deadline(); ok {
			var cancel context.CancelFunc
			live, cancel = context.WithDeadline(live, deadline)
			defer cancel()
		}
		if !s.authDisabled {
			if err := s.issueReadCredentialValid(live, r); err != nil {
				if r.Pattern != "GET /api/agent-tasks" && r.Pattern != "GET /api/agent-tasks/{id}" {
					issueRecordsErrorFor(w, r, err)
				} else if !writeAuthCheckFailure(w, err) {
					writeError(w, http.StatusUnauthorized, "Invalid authorization credentials")
				}
				return false
			}
			// A browser project list uses the policy admitted in this
			// snapshot. A moved epoch below repeats admission. Chat and
			// issue reads also check time-dependent evidence at delivery.
			if _, key := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); !key && r.Pattern != "GET /api/workspaces/{workspaceKey}/access-status" && !(pinnedProjectList(r) && read.browserPolicyChecked) {
				data, _, err := s.requestIssueQueryAccess(r)
				if err != nil {
					issueRecordsErrorFor(w, r, err)
					return false
				}
				if !s.authorizeAuthenticationPolicy(w, r.WithContext(live), data, data.ViewerRole) {
					return false
				}
			}
		}
		if err := cmp.Or(read.Validate(), read.anchorRetry); err != nil {
			if errors.Is(err, store.ErrResourceAccessChanged) {
				// Discard the rejected page before the retry reserves a new budget.
				if beforeRetry != nil {
					beforeRetry()
				}
				// Let the directory release its output leases before the next attempt.
				firstManifest := r.URL.Path == "/api/sync/manifest" && live.Value(issueReadRetryKey{}) == nil
				if (r.URL.Path == "/api/resource-windows/members" || scaleSyncRequest(r) || firstManifest) && deferAuthorizationRetry(r, err) {
					return false
				}
				if s.retryIssueRead(w, live, read) {
					return false
				}
				// It moved again during the rerun. Other people's access is
				// edited all the time; only a refusal now is a denial.
				read.Close()
				if live.Err() == nil && s.accessRefusedNow(read.request.WithContext(live)) {
					err = store.ErrAuthForbidden
				} else if read.moved != nil && live.Err() == nil && read.moved(live) {
					return false
				}
			}
			issueRecordsErrorFor(w, r, err)
			return false
		}
	}
	return true
}

func (s *server) retryBrowserRead(w http.ResponseWriter, r *http.Request, err error, release func()) bool {
	if attempt, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok && errors.Is(err, store.ErrPeerSnapshotRequired) {
		// The installed attempt has its own allowance after a policy retry.
		if release != nil {
			release()
		}
		attempt.anchorRetry = err
		if s.retryIssueRead(w, attempt.request.Context(), attempt) {
			return true
		}
		issueRecordsError(w, store.ErrResourceAccessChanged)
		return true
	}
	return false
}

// A policy change permits one new snapshot. Either snapshot may discover
// an anchor requiring a final installed read. All attempts share one charge.
func (s *server) retryIssueRead(w http.ResponseWriter, live context.Context, read *issueReadAttempt) bool {
	mux, ok := live.Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	retry, retried := live.Value(issueReadRetryKey{}).(issueReadRetry)
	if !ok || live.Err() != nil || retried && (retry.anchorRetry || read.anchorRetry == nil) {
		return false
	}
	read.Close()
	if !retried {
		retry.workspaceID, _ = read.Authority()
	}
	retry.anchorRetry = read.anchorRetry != nil
	if retry.anchorRetry {
		live = context.WithValue(live, installedAnchorKey{}, read.IssueReadSnapshot)
	}
	req := read.request.WithContext(context.WithValue(live, issueReadRetryKey{}, retry))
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
	return sameAdmittedKeyScope(current, *key) && apiKeyAllowsRequest(r, current)
}

// sameAdmittedKeyScope also serves writes that no HTTP route admitted.
func sameAdmittedKeyScope(current, key domain.APIKey) bool {
	return (current.Scopes == nil) == (key.Scopes == nil) && slices.Equal(current.Scopes, key.Scopes) &&
		apiKeyTeamRestrictionSelected(current) == apiKeyTeamRestrictionSelected(key) && slices.Equal(current.TeamIDs, key.TeamIDs)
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

type checkpointReadAttemptKey struct{}

// A fold may write, so it cannot run inside the snapshot that authorized
// the request. Check for work in that snapshot, release it before folding,
// then authorize a fresh snapshot once, even if new checkpoints arrive.
func (s *server) authorizeAfterDocumentCheckpoints(w http.ResponseWriter, r *http.Request, workspace string, user domain.User) bool {
	if r.Context().Value(checkpointReadAttemptKey{}) != nil {
		return true
	}
	rescue := false
	if r.URL.Path == "/api/sync/changes" {
		// Let the handler report a malformed cursor without doing any recovery.
		if _, err := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64); err != nil {
			return true
		}
		var err error
		rescue, err = s.store.SyncChangesNeedRescue(r.Context(), workspace)
		if err != nil {
			writeSyncChangesUnavailable(w, r, err)
			return false
		}
	}
	fold := false
	if s.store.DocumentCheckpointRecoveryEnabled() {
		id, err := s.store.NextWorkspaceDocumentCheckpoint(r.Context(), workspace, "")
		if err != nil {
			writeSyncError(w, err)
			return false
		}
		fold = id != ""
	}
	if !fold && !rescue {
		return true
	}
	read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	if !ok {
		issueRecordsErrorFor(w, r, store.ErrPeerSnapshotRequired)
		return false
	}
	// An ordinary document list has already acquired its directory.
	// Release that budget before checkpoint recovery and reauthorization.
	if directory := takeDocumentDirectoryRead(r, workspace, user.ID); directory != nil {
		directory.Close()
	}
	live, err := read.End()
	read.Close()
	if err != nil {
		writeSyncError(w, err)
		return false
	}
	original, _ := read.Authority()
	req := read.request.WithContext(context.WithValue(live, checkpointReadAttemptKey{}, original))
	if !s.authDisabled {
		if err := s.issueReadCredentialValid(live, req); err != nil {
			issueRecordsErrorFor(w, req, err)
			return false
		}
	}
	if rescue {
		if err := s.store.PrepareSyncChangesRead(live, workspace); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusNotFound, "workspace not found")
			} else {
				writeSyncChangesUnavailable(w, req, err)
			}
			return false
		}
	}
	if fold {
		if err := s.documentCheckpointBarrier(req, workspace); err != nil {
			writeSyncError(w, err)
			return false
		}
	}
	if !s.authorizeWorkspaceRequest(w, req, user) {
		return false
	}
	*r = *req
	return true
}

type searchCheckpointAttemptKey struct{}

// Called after search parameters and workspace access have been validated.
// A fold changes the index, so release the reader and authorize the new view
// before searching. Never extend the search deadline across redispatch.
func (s *server) authorizeAfterSearchCheckpoints(w http.ResponseWriter, r *http.Request, workspace string) bool {
	read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	if !pinned {
		return s.reconcileSearchDocuments(w, r, workspace)
	}
	if !s.store.DocumentCheckpointRecoveryEnabled() || r.Context().Value(searchCheckpointAttemptKey{}) != nil {
		return true
	}
	id, err := s.store.NextWorkspaceDocumentCheckpoint(r.Context(), workspace, "")
	if err != nil {
		issueRequestAccessError(w, r, err)
		return false
	}
	if id == "" {
		return true
	}
	live, err := read.End()
	read.Close()
	if err != nil {
		issueRequestAccessError(w, r, err)
		return false
	}
	if deadline, ok := r.Context().Deadline(); ok {
		var cancel context.CancelFunc
		live, cancel = context.WithDeadline(live, deadline)
		defer cancel()
	}
	mux, ok := live.Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if !ok {
		issueRecordsErrorFor(w, r, store.ErrPeerSnapshotRequired)
		return false
	}
	original, _ := read.Authority()
	req := read.request.WithContext(context.WithValue(live, searchCheckpointAttemptKey{}, original))
	if !s.authDisabled {
		if err := s.issueReadCredentialValid(live, req); err != nil {
			issueRecordsErrorFor(w, req, err)
			return false
		}
	}
	if s.reconcileSearchDocuments(w, req, workspace) && s.authorizeWorkspaceRequest(w, req, authUser(req)) {
		mux.ServeHTTP(w, req)
	}
	return false
}
