package main

import (
	"context"
	"net/http"

	"flow/api/internal/store"
)

// editViews returns the accesses that together decide what the caller of an edit
// is shown: the one of the request and, when an application acts for a person,
// the one of the person, whom the application shows what both may read with the
// request's credential.
func (s *server) editViews(ctx context.Context, r *http.Request) ([]store.AccessContext, error) {
	principals := []string{authUser(r).ID}
	if auth, ok := r.Context().Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization); ok && auth.actor.AuthorizationUserID != "" {
		principals = append(principals, auth.actor.AuthorizationUserID)
	}
	views := make([]store.AccessContext, 0, len(principals))
	for _, principal := range principals {
		view, err := s.store.ResolveAccess(ctx, workspaceKey(r), principal, documentRecordCredential(r))
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}
