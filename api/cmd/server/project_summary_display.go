package main

import (
	"net/http"
	"reflect"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A request may carry both a key and a browser cookie. Use only the
// interactive principal actually admitted by authentication.
func (s *server) applySummaryDisplay(r *http.Request, input domain.ProjectMutationInput, plan *store.PostCommitPlan, project *domain.Project) {
	if s.authDisabled || input.Summary == nil || r.Header.Get("Authorization") != "" || !reflect.DeepEqual(input, domain.ProjectMutationInput{Summary: input.Summary}) {
		return
	}
	user := authUser(r)
	cred, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	cookie, err := r.Cookie(sessionCookieName)
	_, chat := chatIdentityFromRequest(r)
	if err != nil || chat || cred.apiKey != nil || cred.sessionToken == "" || cred.sessionToken != cookie.Value || cred.userID != user.ID || !user.Active || user.Deleted || user.App || user.Via != nil || user.OAuthClientID != "" {
		return
	}
	plan.ApplyProjectDisplay(workspaceKey(r), user.ID, project)
}
