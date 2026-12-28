package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type boundedIssueRecordAuthorizationQueryContext struct{}

func boundedIssuePointPatchRequest(r *http.Request) bool {
	_, ref, rest, ok := issuePathReference(r.URL.Path)
	return ok && !completeIssueWriteReads.Load() && isIssueRecordsRequest(r) && r.Method == http.MethodPatch && rest == "" && ref != "batch" && r.URL.RawQuery == ""
}

type authorizationRetryKey struct{}
type installedReadKey struct{}

type authorizationRetry struct {
	read              issueReadRetry
	finalWindow       func(*http.Request, *error) bool
	pageDeadline      time.Time
	requested         bool
	workspace         string
	createWorkspaceID string
}

// A stale read must rerun with fresh credentials and policy. Only checks
// preceding a response or mutation may ask to restart the request.
func (s *server) retryAuthorizationRead(next http.Handler) http.Handler {
	installed := s.retryInstalledAuthorization(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rule := s.writeRetryRule(r); rule != nil && rule.restarts > 0 && (rule.keys || r.Header.Get("Authorization") == "") {
			retryWriteAdmission(w, r, installed)
			return
		}
		installed.ServeHTTP(w, r)
	})
}

var patchRetryUntil = time.Until

func (s *server) retryInstalledAuthorization(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && !s.authDisabled && s.store != nil && s.store.BoundedMetadataEnabled() && canRetryComment(r) {
			retryCommentAuthorization(w, r, next)
			return
		}
		patch := boundedIssuePointPatchRequest(r)
		create := r.Method == http.MethodPost && r.URL.Path == "/api/issue-records" && r.Header.Get("Authorization") == ""
		get := r.Method == http.MethodGet || r.Method == http.MethodHead
		detail := r.Method == http.MethodGet && s.coordinator != nil && projectDetailRequest(r)
		directory := isPublicDirectoryRequest(r) || get && slices.Contains([]string{"/api/projects", "/api/project-milestones", "/api/initiatives", "/api/documents"}, r.URL.Path)
		pageManifest := r.Method == http.MethodGet && r.URL.Path == "/api/sync/manifest" &&
			(r.URL.RawQuery == "surface=projects-page" || r.URL.RawQuery == "surface=initiatives-page")
		window := pageManifest || get &&
			(r.URL.Path == "/api/resource-windows/members" || r.URL.Path == "/api/resource-windows/trash" || scaleSyncRequest(r))
		issueBootstrap := get && r.URL.Path == "/api/issue-records/bootstrap"
		bootstrapRoute := issueBootstrap || get && r.URL.Path == "/api/bootstrap"
		if s.store == nil || !s.store.BoundedMetadataEnabled() || s.authDisabled || !(create || patch || window || directory || detail || bootstrapRoute) {
			next.ServeHTTP(w, r)
			return
		}
		if patch || create {
			prepareAuthorizationBody(r)
		}
		header := w.Header().Clone()
		attempts := 3
		if patch {
			attempts = 6
		} else if detail || pageManifest {
			attempts = 2
		}
		// Share the limiter decision for this subject across create attempts.
		if create && writeRestartFrom(r) == nil {
			r = r.WithContext(context.WithValue(r.Context(), writeRestartKey{}, &writeRestart{}))
		}
		// Keep the same rate decision across read attempts, including a
		// switch between installed metadata and a SQL snapshot.
		var installed issueReadRetry
		if get {
			r = r.WithContext(context.WithValue(r.Context(), installedReadKey{}, &installed))
		}
		var createWorkspaceID string
		var patchDeadline time.Time
	attemptsLoop:
		for attempt := range attempts {
			retry := authorizationRetry{createWorkspaceID: createWorkspaceID}
			if window && attempt+1 == attempts {
				retry.finalWindow = func(req *http.Request, err *error) bool { return s.writePolicyMoved(w, req, err) }
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authorizationRetryKey{}, &retry)))
			if !retry.requested {
				return
			}
			createWorkspaceID = retry.createWorkspaceID
			clear(w.Header())
			maps.Copy(w.Header(), header)
			if rate := cmp.Or(retry.read.rate, installed.rate); rate != nil {
				rate.write(w)
			}
			if err := r.Context().Err(); err != nil {
				writeAuthorizationReadFailure(w, r, err)
				return
			}
			if attempt+1 == attempts {
				break
			}
			if !retry.pageDeadline.IsZero() {
				ctx, cancel := context.WithDeadline(r.Context(), retry.pageDeadline)
				defer cancel()
				r = r.WithContext(ctx)
			}
			// Only retry waits share this deadline, including after a new
			// admission. A successful attempt writes on the request context.
			if patch && patchDeadline.IsZero() {
				patchDeadline = time.Now().Add(2 * time.Second)
				if restart := writeRestartFrom(r); restart != nil {
					restart.patchDeadline = cmp.Or(restart.patchDeadline, patchDeadline)
					patchDeadline = restart.patchDeadline
				}
			}
			refreshed := false
			switch {
			case retry.read.workspaceID != "":
				r = r.WithContext(context.WithValue(r.Context(), issueReadRetryKey{}, retry.read))
			case patch && retry.workspace != "":
				// Credential activity can advance SQL metadata without a Redis
				// version bump. Refresh after the failed attempt releases its reads.
				ctx, cancel := context.WithDeadline(r.Context(), patchDeadline)
				err := s.store.RefreshInstalledMetadataSource(ctx, retry.workspace)
				cancel()
				if r.Context().Err() != nil {
					writeAuthorizationReadFailure(w, r, r.Context().Err())
					return
				}
				if !time.Now().Before(patchDeadline) {
					break attemptsLoop
				}
				refreshed = err == nil
				if err != nil && !store.IsStaleMetadataRefresh(err) {
					if errors.Is(err, sql.ErrNoRows) {
						writeError(w, http.StatusNotFound, "workspace not found")
					} else if !writeAuthorizationReadFailure(w, r, err) {
						writeError(w, http.StatusForbidden, "You don't have access to this workspace")
					}
					return
				}
			case retry.workspace != "" && !issueBootstrap && (directory || bootstrapRoute):
				if err := s.store.ReloadPeerWorkspace(r.Context(), retry.workspace); err != nil {
					publicDirectoryError(w, r, err)
					return
				}
			}
			if patch || create {
				// Consecutive metadata commits can invalidate back-to-back
				// preflights. Give the next attempt a fresh read window.
				delay := 25 * time.Millisecond << attempt
				if patch {
					remaining := patchRetryUntil(patchDeadline)
					if refreshed && remaining > 0 && remaining <= delay && r.Context().Err() == nil {
						continue
					}
					delay = min(delay, remaining)
				}
				select {
				case <-time.After(delay):
					if patch && patchRetryUntil(patchDeadline) <= 0 {
						break attemptsLoop
					}
				case <-r.Context().Done():
					writeAuthorizationReadFailure(w, r, r.Context().Err())
					return
				}
			}
		}
		// The policy moved in every attempt, and none of them refused the caller.
		if !create && !patch && !issueBootstrap && !directory && !detail {
			writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "Workspace access changed during the read")
			return
		}
		logResourceReadFailure(r, telemetry.Authorization.String(), "authorization_busy")
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeAPIError(w, http.StatusServiceUnavailable, "authorization_busy", "The workspace is busy loading for other people; retry in a moment")
	})
}

func deferAuthorizationRetry(r *http.Request, err error) bool {
	if admitted := writeAdmissionFrom(r.Context()); admitted != nil && admitted.rule.prepare != nil && !admitted.installed {
		return false // restartWrite repeats these, and never reloads the workspace.
	}
	retry, _ := r.Context().Value(authorizationRetryKey{}).(*authorizationRetry)
	if retry == nil || store.MayHaveCommitted(err) || errors.Is(err, store.ErrDatabaseWriteBusy) || !errors.Is(err, store.ErrResourceAccessChanged) && !errors.Is(err, store.ErrAccessChanged) {
		return false
	}
	if hold, _ := r.Context().Value(projectionHoldKey{}).(*projectionHold); hold != nil {
		hold.mu.Lock()
		hold.authorizationErr = nil
		hold.mu.Unlock()
	}
	// Recheck access before the authenticated request releases its read scope.
	if retry.finalWindow != nil && retry.finalWindow(r, &err) {
		return true
	}
	retry.requested, retry.workspace = true, workspaceKey(r)
	if r.URL.Path == "/api/sync/manifest" && r.URL.RawQuery == "surface=projects-page" {
		// The second attempt shares the original page timeout.
		retry.pageDeadline, _ = r.Context().Deadline()
	}
	return true
}

// The general alias authorization reads the same issue headers as child writes.
// Destination collections are used only for existence checks; they are never
// advertised as the complete workspace passed to a legacy handler.
func (s *server) boundedIssueRecordAuthorizationMetadata(r *http.Request) (domain.Bootstrap, error) {
	point := !s.authDisabled && boundedIssuePointPatchRequest(r)
	query := store.IssueRecordQuery{Workspace: workspaceKey(r)}
	if !point {
		previous, _ := r.Context().Value(boundedIssueRecordAuthorizationQueryContext{}).(bool)
		*r = *r.WithContext(context.WithValue(r.Context(), boundedIssueRecordAuthorizationQueryContext{}, true))
		var err error
		_, query, err = s.issueRecordsQuery(r)
		*r = *r.WithContext(context.WithValue(r.Context(), boundedIssueRecordAuthorizationQueryContext{}, previous))
		if err != nil {
			return domain.Bootstrap{}, err
		}
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	ids := []string{}
	if len(parts) > 2 && parts[2] != "batch" {
		ids = append(ids, parts[2])
		if !point && issueIdentifierPattern.MatchString(parts[2]) {
			if id, err := s.store.AuthorizedIssueRecordID(r.Context(), query, parts[2]); err == nil {
				ids = append(ids, id)
			}
		}
	}
	targets, err := issueAuthorizationReferences(r, parts)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	request := store.IssueWriteAuthorizationRequest{Query: query, IDs: append(ids, targets...), PointPolicy: point}
	if point && issueIdentifierPattern.MatchString(parts[2]) {
		request.PathReference = parts[2]
	}
	_, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	request.Snapshot = point && pinned
	if len(parts) > 4 && parts[3] == "comments" {
		request.CommentIssueID, request.CommentID = parts[2], parts[4]
	}
	userID := ""
	var credential *domain.APIKey
	if !s.authDisabled {
		userID = authUser(r).ID
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			credential = &key
		}
	}
	var update domain.IssueUpdateInput
	if request.PointPolicy {
		if !peekStrictRequestJSON(r, &update) {
			return domain.Bootstrap{}, authorizationBodyError(r)
		}
		if update.TeamID != nil {
			request.TeamIDs = []string{*update.TeamID}
		}
		if update.ProjectID != nil {
			request.ProjectID = *update.ProjectID
		}
		if update.CycleID != nil {
			request.CycleID = *update.CycleID
		}
		if update.AssigneeID != nil {
			request.AssigneeID = *update.AssigneeID
		}
		request.PolicyNeutral = store.IssueUpdatePolicyNeutral(update)
	}
	read, err := s.store.BeginIssueWriteAuthorizationRead(r.Context(), userID, credential, request)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if read.HasPointPolicy() && !request.Snapshot {
		// A pinned read is checked when its snapshot ends.
		if err := s.validateReadCredential(r); err != nil {
			read.Close()
			return domain.Bootstrap{}, err
		}
		if err := read.ValidatePointPolicy(r.Context()); err != nil {
			read.Close()
			return domain.Bootstrap{}, err
		}
	}
	ctx, err := read.Context(r.Context())
	if err != nil {
		read.Close()
		return domain.Bootstrap{}, err
	}
	if err := read.TransferOutput(ctx); err != nil {
		return domain.Bootstrap{}, err
	}
	if len(parts) == 4 && parts[3] == "coding-session" {
		ctx = r.Context() // The start handler acquires its own current team policy.
	}
	ctx = context.WithValue(ctx, boundedIssueWriteAuthorizationContext{}, read)
	*r = *r.WithContext(ctx)
	data := read.Data
	if read.HasPointPolicy() {
		if read.ResolvedPathID != "" && read.ResolvedPathID != request.PathReference {
			rewriteIssuePathReference(r, "/api/issue-records/", read.ResolvedPathID, "")
		}
		return data, nil
	}
	scope, err := read.AuthorizationProjectionScope(ctx)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	destinationChecks := false
	if r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "batch" {
		var input domain.BatchIssueUpdateInput
		if !peekStrictRequestJSON(r, &input) {
			return domain.Bootstrap{}, authorizationBodyError(r)
		}
		update, destinationChecks = input.Update, true
	} else if r.Method == http.MethodPatch && len(parts) == 3 {
		if !peekStrictRequestJSON(r, &update) {
			return domain.Bootstrap{}, authorizationBodyError(r)
		}
		destinationChecks = true
	} else if r.Method == http.MethodPost && len(parts) == 2 {
		var input domain.IssueCreateInput
		if !peekRequestJSON(r, &input) {
			return domain.Bootstrap{}, authorizationBodyError(r)
		}
		update = domain.IssueUpdateInput{ProjectID: input.ProjectID, CycleID: input.CycleID, AssigneeID: input.AssigneeID}
		destinationChecks = true
	}
	if destinationChecks {
		data, err = s.boundedIssueRecordAuthorizationTargets(r, data, scope, userID, credential, update)
		if err != nil {
			return domain.Bootstrap{}, err
		}
	}
	if len(parts) >= 4 && parts[3] == "releases" && r.Method == http.MethodPut {
		var input issueReleasesInput
		if !peekRequestJSON(r, &input) {
			return domain.Bootstrap{}, authorizationBodyError(r)
		}
		installed, found, err := s.store.BeginInstalledMetadataRead(r.Context(), data.Workspace.URLKey)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		if !found {
			return domain.Bootstrap{}, store.ErrAuthForbidden
		}
		defer installed.Close()
		var visible *store.ViewerProjectionScope
		if !s.authDisabled {
			visible = &scope
		}
		var allows func(string) bool
		if credential != nil && apiKeyTeamRestrictionSelected(*credential) {
			allows = func(id string) bool { return slices.Contains(credential.TeamIDs, id) }
		}
		for _, id := range input.ReleaseIDs {
			ok, err := installed.IssueAuthorizationReleaseVisible(r.Context(), visible, id, allows)
			if err != nil {
				return domain.Bootstrap{}, err
			}
			if ok && allows != nil {
				// Apply the key's release projection, including project links
				// on releases that do not have a pipeline.
				predicate := s.boundedReferencePredicate(r, query.Workspace, userID, "release", id)
				ok = s.boundedRecordDecision(r, query.Workspace, userID, "", "", predicate)
			}
			if ok {
				data.Releases = append(data.Releases, domain.Release{ID: id})
			}
		}
	}
	return data, nil
}

func (s *server) boundedIssueRecordAuthorizationTargets(r *http.Request, data domain.Bootstrap, scope store.ViewerProjectionScope, userID string, key *domain.APIKey, update domain.IssueUpdateInput) (domain.Bootstrap, error) {
	if update.ProjectID == nil && update.CycleID == nil && update.AssigneeID == nil {
		return data, nil
	}
	installed, found, err := s.store.BeginInstalledMetadataRead(r.Context(), data.Workspace.URLKey)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if !found {
		return domain.Bootstrap{}, store.ErrAuthForbidden
	}
	defer installed.Close()
	if s.authDisabled {
		for _, target := range []struct {
			kind string
			id   *string
		}{{"projects", update.ProjectID}, {"cycles", update.CycleID}, {"users", update.AssigneeID}} {
			if target.id == nil || *target.id == "" {
				continue
			}
			ok, err := installed.RecordIDPresent(r.Context(), target.kind, *target.id)
			if err != nil {
				return domain.Bootstrap{}, err
			}
			if ok {
				switch target.kind {
				case "projects":
					data.Projects = []domain.Project{{ID: *target.id}}
				case "cycles":
					data.Cycles = []domain.Cycle{{ID: *target.id}}
				case "users":
					data.Users = []domain.User{{ID: *target.id}}
				}
			}
		}
		return data, nil
	}
	var credential func(string) bool
	if key != nil && apiKeyTeamRestrictionSelected(*key) {
		credential = func(id string) bool { return slices.Contains(key.TeamIDs, id) }
	}
	if update.ProjectID != nil && *update.ProjectID != "" {
		ok, err := installed.ProjectVisibleInProjection(r.Context(), scope, *update.ProjectID, credential)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		if ok {
			data.Projects = []domain.Project{{ID: *update.ProjectID}}
		}
	}
	if update.CycleID != nil && *update.CycleID != "" {
		ok, err := installed.CycleVisibleInProjection(r.Context(), scope, *update.CycleID, credential)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		if ok {
			data.Cycles = []domain.Cycle{{ID: *update.CycleID}}
		}
	}
	if update.AssigneeID != nil && *update.AssigneeID != "" {
		projected, err := installed.ProjectedWorkspace(r.Context(), userID)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		if !registerRequestReadClose(r.Context(), projected.Close) {
			projected.Close()
			return domain.Bootstrap{}, store.ErrBoundedMetadataCoverage
		}
		data.Users = projected.Data.Users
	}
	return data, nil
}
