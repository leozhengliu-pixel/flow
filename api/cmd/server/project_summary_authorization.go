package main

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type summaryAdmissionKey struct{}
type summaryAdmission struct{ workspaceID, project string }

// Only a session editing the summary has a writer that rechecks all grants
// against SQL. Mixed edits and other credentials still require installed state.
func (s *server) summarySQLProject(r *http.Request, workspace string) string {
	if r.Method != http.MethodPatch || s.authDisabled || s.coordinator == nil || workspace == "" ||
		r.Header.Get("X-Workspace-Key") != workspace || r.URL.RawQuery != "" || connectionRequested(r) ||
		r.Header.Get("Authorization") != "" || r.Context().Value(summaryAdmissionKey{}) != nil ||
		!s.store.SmallRecordWritesEnabled() || !s.store.RecordJournalReady() || !s.store.HasWorkspace(workspace) {
		return ""
	}
	mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if mux == nil {
		return ""
	}
	_, pattern := mux.Handler(r)
	if pattern != "PATCH /api/projects/{id}" {
		return ""
	}
	parts, ok := scaleEscapedRouteParts(r, "/api/projects/{id}")
	if !ok || len(parts) != 3 || r.URL.Path != "/api/projects/"+parts[2] || strings.TrimSpace(parts[2]) != parts[2] {
		return ""
	}
	user := authUser(r)
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	cookie, err := r.Cookie(sessionCookieName)
	_, chat := chatIdentityFromRequest(r)
	if err != nil || chat || user.ID == "" || !user.Active || user.App || user.Via != nil || user.OAuthClientID != "" ||
		credential.apiKey != nil || credential.userID != user.ID || credential.sessionToken == "" || credential.sessionToken != cookie.Value {
		return ""
	}
	var input domain.ProjectMutationInput
	if !peekRequestJSON(r, &input) || input.Summary == nil || len(*input.Summary) > store.MetadataRecordPageMaxBytes || strings.ContainsRune(*input.Summary, 0) ||
		!reflect.DeepEqual(input, domain.ProjectMutationInput{Summary: input.Summary}) {
		return ""
	}
	if _, simple := boundedProjectEditScope(parts[2], input); !simple {
		return ""
	}
	return parts[2]
}

// The workspace policy and the project grant must come from one snapshot.
// Release it before checking live credentials or acquiring the write connection.
func (s *server) authorizeSummarySQL(w http.ResponseWriter, r *http.Request, workspace, workspaceID, project string) bool {
	retry, _ := r.Context().Value(summaryRetryKey{}).(*summaryRetry)
	if retry != nil && retry.requested && retry.target != (summaryAdmission{workspaceID, project}) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return false
	}
	read := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	point, allowed, err := s.store.BeginProjectRouteAuthorization(r.Context(), workspace, authUser(r).ID, nil, project, false)
	if point != nil {
		allowed = allowed && workspaceID != "" && point.Workspace.ID == workspaceID
		point.Close()
	}
	live, endErr := read.End()
	read.Close()
	*r = *r.WithContext(live)
	if err == nil {
		err = endErr
	}
	if err == nil && allowed {
		credential, _ := live.Value(authenticatedCredentialKey{}).(authenticatedCredential)
		switch {
		case credential.apiKey != nil || credential.userID != authUser(r).ID:
			err = store.ErrAuthForbidden
		case strings.HasPrefix(credential.userID, "app_"):
			// Application identities need the installation check in SessionValid.
			if err = read.Validate(); err == nil {
				err = s.validateReadCredential(r)
			}
		default:
			err = read.ValidateSummarySession(credential.sessionToken, credential.userID)
			if err == store.ErrResourceAccessChanged && retry != nil && !retry.requested {
				*retry = summaryRetry{actor: credential.userID, target: summaryAdmission{workspaceID, project}, requested: true}
				return false
			}
		}
	}
	if err != nil || point == nil || !allowed {
		if !writeAuthorizationReadFailure(w, r, err) {
			writeError(w, http.StatusForbidden, "This resource is outside your teams")
		}
		return false
	}
	*r = *r.WithContext(context.WithValue(live, summaryAdmissionKey{}, summaryAdmission{workspaceID, project}))
	return true
}

// Only the last live read in authorizeSummarySQL may arm a restart.
// Never make a writer or a generic project handler eligible for replay.
type summaryRetryKey struct{}
type summaryRetry struct {
	actor     string
	target    summaryAdmission
	requested bool
}

func retrySummaryAdmission(w http.ResponseWriter, r *http.Request, next http.Handler) {
	prepareAuthorizationBody(r)
	header := w.Header().Clone()
	var retry summaryRetry
	ctx := context.WithValue(r.Context(), summaryRetryKey{}, &retry)
	next.ServeHTTP(w, r.WithContext(ctx))
	if !retry.requested {
		return
	}
	clear(w.Header())
	maps.Copy(w.Header(), header)
	if err := r.Context().Err(); err != nil {
		writeAuthorizationReadFailure(w, r, err)
		return
	}
	// The first attempt's read resources have closed. Reauthenticate
	// from the original request and a new SQL snapshot, once.
	next.ServeHTTP(w, r.WithContext(ctx))
}
