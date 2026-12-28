package main

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type resourceReadHandoffKey struct{}

type resourceReadHandoff struct {
	workspace, userID, kind, ref string
	access                       store.AccessContext
	data                         domain.Bootstrap
	allowed                      bool
	err                          error
	owner                        *store.ResourceRead
	closeOutputs                 func()
	scope                        *requestResourceReads
	bounded                      bool
	released                     bool
}

func handOffResourceRead(r *http.Request, result *resourceReadHandoff) {
	*r = *r.WithContext(context.WithValue(r.Context(), resourceReadHandoffKey{}, result))
}

// pointResourceAuthorityKey carries the authority that the bounded point
// authorization of a project or initiative route resolved and checked. A read
// subview that needs only the principal's workspace role (history) takes it
// instead of resolving and projecting the same principal's access again. It is
// keyed by workspace, user, credential and route resource, and the taker still
// validates it live before use.
type pointResourceAuthorityKey struct{}

type pointResourceAuthority struct {
	id                           string
	workspace, userID, kind, ref string
	access                       store.AccessContext
}

func handOffPointResourceAuthority(r *http.Request, authority *pointResourceAuthority) {
	*r = *r.WithContext(context.WithValue(r.Context(), pointResourceAuthorityKey{}, authority))
}

// requestPointResourceAuthority returns the handed-off authority when it was
// resolved for this request's workspace, user, credential and resource. It is
// not validated; callers call ValidateAccess before relying on it.
func requestPointResourceAuthority(r *http.Request, kind, ref string) (store.AccessContext, bool) {
	authority, ok := r.Context().Value(pointResourceAuthorityKey{}).(*pointResourceAuthority)
	if !ok || authority == nil || authority.workspace != workspaceKey(r) || authority.userID != authUser(r).ID || authority.kind != kind || authority.ref != ref {
		return store.AccessContext{}, false
	}
	var key *domain.APIKey
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key = &credential
	}
	if !authority.access.MatchesCredential(key) {
		return store.AccessContext{}, false
	}
	return authority.access, true
}

func authorizedInitiativeID(r *http.Request, access store.AccessContext, ref string) string {
	authority, _ := r.Context().Value(pointResourceAuthorityKey{}).(*pointResourceAuthority)
	if authority != nil && authority.kind == "initiatives" && authority.ref == ref && authority.access == access && authority.id != "" {
		return authority.id
	}
	return ref
}

// A viewer's workspace projection (PagedWorkspaceMetadata) is a deep copy of
// the workspace metadata filtered for one user: tens of MiB in a large
// workspace. resourceAllowed builds one to authorize a resource route, and the
// route's handler used to build the same projection again moments later. The
// authorization hands its copy to the handler instead, within the request:
//
//   - it is keyed by workspace and user, so it is never served to anyone else;
//   - it is taken at most once, so two consumers never share (and mutate) one
//     copy; a second consumer builds its own as before;
//   - it is only handed on when the authorization did not change it.
type pagedMetadataHandoffKey struct{}

type pagedMetadataHandoff struct {
	workspace, userID string
	data              domain.Bootstrap
	taken             atomic.Bool
}

// issueWriteMetadataKey carries the projection the authorization of an issue
// create or update built to its handler's read before the write (the GET-only
// rule above protects reads after a change; this read precedes it). Only those
// two handlers take it.
type issueWriteMetadataKey struct{}

// documentWriteMetadataKey carries the document the authorization of a PATCH
// /api/documents/{id} read (with the viewer's policy) to updateDocument, which
// refuses an edit the viewer's role cannot make before it queues for the
// workspace write lock. Only that handler takes it, and only with bounded
// metadata.
type documentWriteMetadataKey struct{}

func takeDocumentWriteMetadata(r *http.Request, workspace, userID string) (domain.Bootstrap, bool) {
	return takeMetadata(r, documentWriteMetadataKey{}, workspace, userID)
}

func handOffPagedMetadata(r *http.Request, workspace, userID string, data domain.Bootstrap) {
	handOffMetadata(r, pagedMetadataHandoffKey{}, workspace, userID, data)
}

func takePagedMetadata(r *http.Request, workspace, userID string) (domain.Bootstrap, bool) {
	return takeMetadata(r, pagedMetadataHandoffKey{}, workspace, userID)
}

func handOffIssueWriteMetadata(r *http.Request, workspace, userID string, data domain.Bootstrap) {
	handOffMetadata(r, issueWriteMetadataKey{}, workspace, userID, data)
}

func takeIssueWriteMetadata(r *http.Request, workspace, userID string) (domain.Bootstrap, bool) {
	return takeMetadata(r, issueWriteMetadataKey{}, workspace, userID)
}

func handOffMetadata(r *http.Request, key any, workspace, userID string, data domain.Bootstrap) {
	handoff := &pagedMetadataHandoff{workspace: workspace, userID: userID, data: data}
	registerRequestReadClose(r.Context(), func() {
		if handoff.taken.CompareAndSwap(false, true) {
			handoff.data = domain.Bootstrap{}
		}
	})
	*r = *r.WithContext(context.WithValue(r.Context(), key, handoff))
}

// takeMetadata returns the projection the authorization built for this
// request's viewer and workspace, once.
func takeMetadata(r *http.Request, key any, workspace, userID string) (domain.Bootstrap, bool) {
	handoff, ok := r.Context().Value(key).(*pagedMetadataHandoff)
	if !ok || handoff.workspace != workspace || handoff.userID != userID || !handoff.taken.CompareAndSwap(false, true) {
		return domain.Bootstrap{}, false
	}
	data := handoff.data
	handoff.data = domain.Bootstrap{}
	return data, true
}

// issueWriteReadsMetadata reports the issue create and update routes whose
// handlers read the viewer's projection before they write.
func issueWriteReadsMetadata(r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "api" || parts[1] != "issue-records" {
		return false
	}
	return r.Method == http.MethodPost && len(parts) == 2 || r.Method == http.MethodPatch && len(parts) == 3 && parts[2] != "batch"
}
