package main

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"flow/api/internal/store"
)

// keptAccessKey names the access that the authorization of a request resolved
// for one person or application in one workspace. It lives in the context of
// this request only.
type keptAccessKey struct{ workspace, principal string }

// keepAccess keeps an access that admitted r, for the handler of r.
func keepAccess(r *http.Request, workspace string, access store.AccessContext) {
	*r = *r.WithContext(context.WithValue(r.Context(), keptAccessKey{workspace, access.PrincipalID}, access))
}

// passKeptAccess gives r the access that the authorization kept in from, a
// clone of r with the identity of principal.
func passKeptAccess(r, from *http.Request, principal string) {
	key := keptAccessKey{workspaceKey(r), principal}
	if access, ok := from.Context().Value(key).(store.AccessContext); ok {
		*r = *r.WithContext(context.WithValue(r.Context(), key, access))
	}
}

// editViews returns the accesses that together decide what the caller of an edit
// is shown: the one of the request and, when an application acts for a person,
// the one of the person, whom the application shows what both may read with the
// request's credential. An access in known, or one that the authorization of the
// request kept, is used again for the same principal and credential while a live
// read confirms that no access has changed since.
func (s *server) editViews(ctx context.Context, r *http.Request, known []store.AccessContext) ([]store.AccessContext, error) {
	principals := []string{authUser(r).ID}
	if auth, ok := r.Context().Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization); ok && auth.actor.AuthorizationUserID != "" {
		principals = append(principals, auth.actor.AuthorizationUserID)
	}
	workspace, credential := workspaceKey(r), documentRecordCredential(r)
	views := make([]store.AccessContext, 0, len(principals))
	for _, principal := range principals {
		view, _ := r.Context().Value(keptAccessKey{workspace, principal}).(store.AccessContext)
		if i := slices.IndexFunc(known, func(view store.AccessContext) bool { return view.PrincipalID == principal }); i >= 0 {
			view = known[i]
		}
		confirmed := false
		if view.PrincipalID == principal && view.MatchesCredential(credential) {
			var err error
			if view, confirmed, err = s.store.ConfirmAccess(ctx, view); err != nil {
				return nil, err
			}
		}
		if !confirmed {
			var err error
			if view, err = s.store.ResolveAccess(ctx, workspace, principal, credential); err != nil {
				return nil, err
			}
		}
		views = append(views, view)
	}
	return views, nil
}

// readAfterEdit reads what the caller is shown after its edit is stored, with
// the caller's access of that moment, and returns this access. The edit may have
// moved the policy epoch itself; read runs again when the epoch moves meanwhile.
func (s *server) readAfterEdit(r *http.Request, known []store.AccessContext, read func(ctx context.Context, views []store.AccessContext) error) ([]store.AccessContext, error) {
	once := func() ([]store.AccessContext, error) {
		ctx, release := beginIndependentMetadataOutputReads(r.Context())
		defer release()
		views, err := s.editViews(ctx, r, known)
		if err != nil {
			return nil, err
		}
		return views, read(ctx, views)
	}
	views, err := once()
	for attempt := 1; attempt < 3 && errors.Is(err, store.ErrResourceAccessChanged); attempt++ {
		views, err = once()
	}
	return views, err
}
