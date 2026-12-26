package main

import (
	"context"
	"net/http"
)

func collectionAuthorizationRequest(r *http.Request) bool {
	if isPublicDirectoryRequest(r) {
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/api/projects", "/api/initiatives", "/api/project-milestones",
		"/api/comments", "/api/issue-suggestions":
		return true
	case "/api/documents":
		return connectionRequested(r)
	}
	return false
}

// These exact collection roots have no per-resource authorization predicate.
// Projects use this check in both modes. Initiatives keep the guest refusal.
func (s *server) boundedHotCollectionAuthorization(r *http.Request, workspace, userID string) (allowed, handled bool) {
	// The authorization snapshot already established active membership.
	// Retain the initiative guest check and let each directory apply its
	// per-record policy in that transaction, including workspace labels.
	if _, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned &&
		(isPublicDirectoryRequest(r) || r.URL.Path == "/api/labels" || r.URL.Path == "/api/initiatives") {
		if workspaceKey(r) != workspace || authUser(r).ID != userID {
			return false, true
		}
		data, _, err := s.requestIssueQueryAccess(r)
		noteAuthorizationError(r, err)
		return err == nil && (r.URL.Path != "/api/initiatives" || data.ViewerRole != "guest"), true
	}
	if !collectionAuthorizationRequest(r) || (!s.store.BoundedMetadataEnabled() && r.URL.Path != "/api/projects") {
		return false, false
	}
	if s.pointRoute(r) && workspace != "" && isPublicDirectoryRequest(r) {
		// The directory projects the viewer's grants in its own read. The
		// collection root only needs active membership.
		settings, found := s.store.WorkspaceSettingsMetadata(workspace)
		if !found {
			return false, true
		}
		_, status, err := s.store.WorkspaceRole(r.Context(), settings.Workspace.ID, userID)
		noteAuthorizationError(r, err)
		return err == nil && status == "active", true
	}
	request := r
	if workspaceKey(r) != workspace || authUser(r).ID != userID {
		// The legacy wrapper binds its explicit arguments, even when its
		// containing request names a different workspace or viewer.
		viewer := authUser(r)
		viewer.ID = userID
		ctx := context.WithValue(r.Context(), workspaceKeyContextKey{}, workspace)
		ctx = context.WithValue(ctx, authUserContextKey{}, viewer)
		request = r.Clone(ctx)
		request.Header.Set("X-Workspace-Key", workspace)
		query := request.URL.Query()
		query.Del("workspace")
		request.URL.RawQuery = query.Encode()
	}
	if r.URL.Path == "/api/projects" {
		_, err := s.projectDirectoryAccess(request, workspace)
		noteAuthorizationError(r, err)
		return err == nil, true
	}
	data, _, err := s.requestIssueQueryAccess(request)
	noteAuthorizationError(r, err)
	return err == nil && (r.URL.Path != "/api/initiatives" || data.ViewerRole != "guest"), true
}
