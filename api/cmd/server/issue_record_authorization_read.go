package main

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type boundedIssueRecordAuthorizationQueryContext struct{}

func boundedIssuePointPatchRequest(r *http.Request) bool {
	_, ref, rest, ok := issuePathReference(r.URL.Path)
	return ok && !completeIssueWriteReads.Load() && isIssueRecordsRequest(r) && r.Method == http.MethodPatch && rest == "" && ref != "batch" && r.URL.RawQuery == ""
}

type issuePointPatchRetryKey struct{}

// The workspace stamp and epoch also move on writes unrelated to this issue.
// A stale preflight must run again with fresh credentials and policy. Only
// checks before entering the mutation can ask to restart the request.
func (s *server) retryIssuePointPatch(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.store == nil || !s.store.BoundedMetadataEnabled() || s.authDisabled || !boundedIssuePointPatchRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		prepareAuthorizationBody(r)
		header := w.Header().Clone()
		for range 3 {
			retry := false
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), issuePointPatchRetryKey{}, &retry)))
			if !retry {
				return
			}
			clear(w.Header())
			maps.Copy(w.Header(), header)
			if err := r.Context().Err(); err != nil {
				writeAuthorizationReadFailure(w, r, err)
				return
			}
		}
		logResourceReadFailure(r, telemetry.Authorization.String(), "authorization_busy")
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeAPIError(w, http.StatusServiceUnavailable, "authorization_busy", "The workspace is busy loading for other people; retry in a moment")
	})
}

func deferIssuePointPatchRetry(r *http.Request, err error) bool {
	retry, _ := r.Context().Value(issuePointPatchRetryKey{}).(*bool)
	if retry == nil || !errors.Is(err, store.ErrResourceAccessChanged) {
		return false
	}
	if hold, _ := r.Context().Value(projectionHoldKey{}).(*projectionHold); hold != nil {
		hold.mu.Lock()
		hold.authorizationErr = nil
		hold.mu.Unlock()
	}
	*retry = true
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
	}
	read, err := s.store.BeginIssueWriteAuthorizationRead(r.Context(), userID, credential, request)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if read.HasPointPolicy() {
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
