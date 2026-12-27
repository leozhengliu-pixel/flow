package main

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

var documentRecordReadFields = []string{"teams", "teamSettings", "teamParents", "workspaceSettings", "favorites"}

func documentRecordRequest(r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "api" || parts[1] != "documents" {
		return false
	}
	if len(parts) == 2 {
		return (r.Method == http.MethodGet || r.Method == http.MethodHead) && !connectionRequested(r)
	}
	if len(parts) == 3 {
		return true
	}
	switch parts[3] {
	case "permissions", "subscribers", "restore":
		return len(parts) <= 5
	case "revisions":
		return len(parts) == 5 && parts[4] == "import"
	case "comments":
		return len(parts) <= 5 || len(parts) == 6 && (parts[5] == "reactions" || parts[5] == "subscription")
	}
	return false
}

// Keep the established authorization checks and API-key redaction. Only their
// input changes; an unready canonical snapshot uses the old projection.
func (s *server) documentAuthorizationMetadata(r *http.Request, workspace, userID string, includeBody bool) (domain.Bootstrap, error, bool) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	documentPoint := len(parts) >= 3 && parts[0] == "api" && parts[1] == "documents"
	attachment := r.Method == http.MethodPost && documentPoint && len(parts) == 4 && parts[3] == "attachments"
	trash := r.Method == http.MethodDelete && documentPoint && len(parts) == 3
	if (attachment || trash) && s.pointRoute(r) && !includeBody && workspace == workspaceKey(r) && userID == authUser(r).ID {
		point, err := s.beginPointAuthorization(r, "documents")
		if err != nil && !errors.Is(err, store.ErrPointAuthorizationSource) {
			return domain.Bootstrap{}, err, true
		}
		if err == nil {
			data, err := point.DocumentAuthorization(r.Context(), parts[2])
			if err == nil {
				err = s.validateReadCredential(r)
			}
			if err != nil || !registerRequestReadClose(r.Context(), point.Close) {
				point.Close()
				if err == nil {
					err = store.ErrBoundedMetadataCoverage
				}
				return domain.Bootstrap{}, err, true
			}
			return data, nil, true
		}
		// The bounded document reader can select the current canonical header.
	}
	if s.store.BoundedMetadataEnabled() && (documentRecordRequest(r) || documentPoint) {
		request := store.DocumentReadRequest{Trash: len(parts) > 2, ReadOnly: r.Method == http.MethodGet || r.Method == http.MethodHead, ProjectionFallback: true}
		if !includeBody && len(parts) == 2 && request.ReadOnly {
			// The plain list: its directory read is the authorization
			// (document_read_authority.go).
			if data, err, handled := s.documentDirectoryAuthorization(r, workspace, userID); handled {
				return data, err, true
			}
		}
		if len(parts) > 2 {
			request.Ref = parts[2]
		}
		// Restore and response reads still need their own payloads. All other
		// point routes authorize from the document header and named targets.
		request.PointPolicy = documentPoint && !includeBody && !(len(parts) == 4 && parts[3] == "restore" && r.Method == http.MethodPost)
		if request.PointPolicy {
			request.AuthorizationOnly = true
			request.Trash = false
			request.Subscribers = request.ReadOnly && len(parts) == 4 && parts[3] == "subscribers"
		}
		if len(parts) == 3 && r.Method == http.MethodPatch || documentCheckpointRoute(r) {
			request.AuthorizationOnly = true
			request.Trash = false
		}
		if !includeBody && s.store.DocumentCheckpointRecoveryEnabled() && documentPointRead(r) {
			request.AuthorizationOnly = true
		}
		// Comments and history authorize from the document's header and hand
		// the read to their handler (document_read_authority.go). A comment
		// list reads no trash: the middleware and the handler only look up
		// live documents.
		authorityRoute := ""
		if !includeBody && userID != "" {
			authorityRoute = documentReadAuthorityRoute(r)
		}
		if authorityRoute != "" {
			request.AuthorizationOnly = true
			request.History = authorityRoute == "history"
			request.Trash = authorityRoute == "history"
		}
		request.StreamJSON = includeBody && s.streamDocumentDetail(r)
		if r.Method == http.MethodPatch {
			var input documentInput
			if !peekRequestJSON(r, &input) {
				return domain.Bootstrap{}, authorizationBodyError(r), true
			}
			if input.ProjectIDs != nil {
				request.ProjectIDs = normalizedStrings(*input.ProjectIDs)
			}
			if request.PointPolicy && input.TeamIDs != nil {
				request.TeamIDs = normalizedStrings(*input.TeamIDs)
			}
		}
		// The detail read and an edit that names no project use the document
		// and the viewer's policy only: the projects that list the document
		// (a scan of every project) are not read for them. An API key's
		// projection filters the document's project links by the projects
		// read, so keys keep the closure.
		request.SkipProjects = (len(parts) == 3 || documentCheckpointRoute(r) || authorityRoute != "") && documentRecordCredential(r) == nil && (request.ReadOnly || r.Method == http.MethodPatch && len(request.ProjectIDs) == 0)
		if request.PointPolicy {
			request.SkipProjects = len(request.ProjectIDs) == 0
		}
		mode := documentPolicyDefault
		if _, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned && request.ReadOnly && len(parts) == 4 && (parts[3] == "comments" || parts[3] == "permissions") {
			mode = documentPolicyPanel
		}
		read, err := s.beginDocumentPolicyRead(r.Context(), workspace, userID, documentRecordCredential(r), request, mode)
		if err != nil {
			return domain.Bootstrap{}, err, true
		}
		if !registerRequestReadClose(r.Context(), read.Close) {
			read.Close()
			return domain.Bootstrap{}, store.ErrMetadataRecordQuery, true
		}
		if read.Data.Comments == nil {
			read.Data.Comments = map[string][]domain.Comment{}
		}
		if authorityRoute != "" {
			handOffDocumentReadAuthority(r, workspace, userID, authorityRoute, read)
		}
		return read.Data, nil, true
	}
	return domain.Bootstrap{}, nil, false
}

type documentPolicyMode int

const (
	documentPolicyDefault documentPolicyMode = iota
	documentPolicyPanel
	documentPolicyCommentTool
)

func (s *server) beginDocumentPolicyRead(ctx context.Context, workspace, userID string, credential *domain.APIKey, request store.DocumentReadRequest, mode documentPolicyMode) (*store.DocumentRead, error) {
	begin := s.store.BeginDocumentRead
	if mode == documentPolicyPanel {
		// Select the visible header and grants in the policy transaction.
		begin = s.store.BeginDocumentDetailRead
		request.AuthorizationOnly, request.Trash = true, false
	}
	commentTool := mode == documentPolicyCommentTool
	for attempt := 1; ; attempt++ {
		read, err := begin(ctx, workspace, userID, credential, request)
		stale := errors.Is(err, store.ErrResourceAccessChanged) && errors.Is(err, store.ErrAuthForbidden)
		if commentTool {
			stale = errors.Is(err, store.ErrResourceAccessChanged) || errors.Is(err, store.ErrAccessPolicyMoved)
		}
		if !stale || attempt == 3 {
			return read, err
		}
		if request.PointPolicy && credential != nil && (!commentTool || credential.ID != "" || credential.SecretHash != "") {
			// Recheck a stored key in the retry's own SQL snapshot.
			if credential.SecretHash == "" {
				return nil, err
			}
			request.RecheckCredential = func(ctx context.Context) (*domain.APIKey, error) {
				live, err := s.store.AuthenticateAPIKeyRecord(ctx, workspace, credential.SecretHash, applicationApproved)
				if err != nil {
					return nil, err
				}
				if live.User.ID != userID || live.Workspace.URLKey != workspace {
					return nil, store.ErrAuthForbidden
				}
				return &live.Key, nil
			}
		}
	}
}

func documentPointRead(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	_, ok := scaleEscapedRouteParts(r, "/api/documents/{id}")
	return ok
}

func documentRecordCredential(r *http.Request) *domain.APIKey {
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		return &key
	}
	return nil
}

func (s *server) documentWorkspaceData(r *http.Request) domain.Bootstrap {
	data, _ := s.readDocumentWorkspaceData(r)
	return data
}

func (s *server) readDocumentWorkspaceData(r *http.Request) (domain.Bootstrap, error) {
	if !s.store.BoundedMetadataEnabled() {
		return s.workspaceData(r), nil
	}
	userID := authUser(r).ID
	if s.authDisabled {
		userID = ""
	}
	if data, ok := takePagedMetadata(r, workspaceKey(r), userID); ok {
		filterBootstrapForAPIKey(&data, r)
		return data, nil
	}
	if data, err, handled := s.documentAuthorizationMetadata(r, workspaceKey(r), userID, true); handled {
		if err != nil {
			return domain.Bootstrap{}, err
		}
		filterBootstrapForAPIKey(&data, r)
		return data, nil
	}
	return domain.Bootstrap{}, store.ErrBoundedMetadataCoverage
}
