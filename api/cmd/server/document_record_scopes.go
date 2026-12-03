package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func documentRecordMode(ctx context.Context, name string) string {
	if !store.RecordHydrationEnabled(ctx) {
		return "off"
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "on", "1", "true":
		return "on"
	case "shadow":
		return "shadow"
	}
	return "off"
}

var documentRecordPolicyFields = []string{"users", "teams", "teamSettings", "teamParents", "members", "teamMembers", "states", "labels", "workspaceSettings", "userSettings", "favorites", "favoriteFolders", "subscriptions", "drafts", "threadSubscriptions", "notificationPreferences", "pushSubscriptions"}
var documentRecordReadFields = []string{"teams", "teamSettings", "teamParents", "workspaceSettings", "favorites"}

func documentRecordScope(ctx context.Context, id string) context.Context {
	mode := documentRecordMode(ctx, "FLOW_DOCUMENT_RECORDS")
	if mode == "off" {
		return ctx
	}
	return store.WithDocumentRecordSelection(ctx, mode, func(data domain.Bootstrap, event string, payload any) (store.MetadataRecordScope, bool) {
		// Deletion creates a trash record; the trash family is independently
		// gated so either family can return to its canonical implementation.
		if event == "document.deleted" && documentRecordMode(ctx, "FLOW_TRASH_RECORDS") == "off" {
			return store.MetadataRecordScope{}, false
		}
		if document, err := documentByID(&data, id); err == nil {
			scope := documentRecordRequirements(data, *document, payload)
			return scope, true
		}
		if event == "document.restored" && documentRecordMode(ctx, "FLOW_TRASH_RECORDS") != "off" {
			return documentTrashRequirements(data, id, false)
		}
		return store.MetadataRecordScope{}, false
	})
}

func documentRecordRequirements(data domain.Bootstrap, document domain.Document, payload any) store.MetadataRecordScope {
	scope := store.MetadataRecordScope{Fields: slices.Clone(documentRecordPolicyFields), Write: []store.RecordKey{{Kind: "documents", ID: document.ID}}}
	projectIDs := slices.Clone(document.ProjectIDs)
	if input, ok := payload.(documentInput); ok && input.ProjectIDs != nil {
		projectIDs = append(projectIDs, normalizedStrings(*input.ProjectIDs)...)
	}
	for _, project := range data.Projects {
		if slices.Contains(projectIDs, project.ID) || slices.ContainsFunc(project.Resources, func(item domain.ProjectResource) bool { return item.ID == document.ID }) {
			scope.Write = append(scope.Write, store.RecordKey{Kind: "projects", ID: project.ID})
		}
	}
	return scope
}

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

func documentReadRequirements(data domain.Bootstrap, r *http.Request) (store.MetadataRecordScope, bool) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	scope := store.MetadataRecordScope{Fields: slices.Clone(documentRecordReadFields)}
	if len(parts) == 2 {
		// List authorization only needs policy. The handler reads the directory
		// and emits complete legacy records one at a time.
		return scope, true
	}
	id := parts[2]
	if document, err := documentByID(&data, id); err == nil {
		scope = documentRecordRequirements(data, *document, nil)
		if r.Method == http.MethodPatch {
			var input documentInput
			if !peekRequestJSON(r, &input) {
				return store.MetadataRecordScope{}, false
			}
			scope = documentRecordRequirements(data, *document, input)
		}
		scope.Fields = slices.Clone(documentRecordReadFields)
		return scope, true
	}
	// Exact trash ids avoid decoding unrelated restore payloads. Legacy trash
	// slugs and old rows without a resource id keep the canonical resolver.
	for _, entry := range data.Trash {
		if entry.ResourceType == "document" && entry.ResourceID == id {
			scope.Read = append(scope.Read, store.RecordKey{Kind: "trash", ID: entry.ID})
			return scope, true
		}
	}
	return scope, false
}

// Keep the established authorization checks and API-key redaction. Only their
// input changes; an unready canonical snapshot uses the old projection.
func (s *server) documentAuthorizationMetadata(r *http.Request, workspace, userID string, includeBody bool) (domain.Bootstrap, error, bool) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	documentPoint := len(parts) >= 3 && parts[0] == "api" && parts[1] == "documents"
	attachment := r.Method == http.MethodPost && documentPoint && len(parts) == 4 && parts[3] == "attachments"
	trash := r.Method == http.MethodDelete && documentPoint && len(parts) == 3
	if (attachment || trash) && s.pointRoute(r) && !includeBody && !completeDocumentAuthorizationReads.Load() && !documentReadAuthorityOff.Load() && workspace == workspaceKey(r) && userID == authUser(r).ID {
		point, err := s.beginPointAuthorization(r)
		if err != nil && !errors.Is(err, store.ErrPointAuthorizationSource) {
			return domain.Bootstrap{}, err, true
		}
		if err == nil {
			data, err := point.DocumentAuthorization(r.Context(), parts[2])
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
			if data, ok := s.documentDirectoryAuthorization(r, workspace, userID); ok {
				return data, nil, true
			}
		}
		if len(parts) > 2 {
			request.Ref = parts[2]
		}
		// Restore and response reads still need their own payloads. All other
		// point routes authorize from the document header and named targets.
		request.PointPolicy = documentPoint && !includeBody && !completeDocumentAuthorizationReads.Load() && !documentReadAuthorityOff.Load() && !(len(parts) == 4 && parts[3] == "restore" && r.Method == http.MethodPost)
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
		credential := documentRecordCredential(r)
		for attempt := 0; attempt < 3; attempt++ {
			read, err := s.store.BeginDocumentRead(r.Context(), workspace, userID, credential, request)
			// A point read must not retry across an epoch change with the old key.
			if errors.Is(err, store.ErrResourceAccessChanged) && errors.Is(err, store.ErrAuthForbidden) && attempt < 2 && (!request.PointPolicy || credential == nil) {
				continue
			}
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
	}
	mode := documentRecordMode(r.Context(), "FLOW_DOCUMENT_RECORDS")
	// A bounded document record request returned above; the arbitrary
	// selector below serves only the flag-off record mode.
	if mode == "off" || !documentRecordRequest(r) || s.store.BoundedMetadataEnabled() {
		return domain.Bootstrap{}, nil, false
	}
	var data domain.Bootstrap
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		data, err = s.store.SelectedDocumentMetadata(r.Context(), workspace, userID, documentRecordCredential(r), func(data domain.Bootstrap) (store.MetadataRecordScope, bool) {
			return documentReadRequirements(data, r)
		})
		if bodyErr := authorizationBodyError(r); bodyErr != nil {
			return domain.Bootstrap{}, bodyErr, true
		}
		if !errors.Is(err, store.ErrResourceAccessChanged) || !errors.Is(err, store.ErrAuthForbidden) {
			break
		}
	}
	if data.Comments == nil {
		data.Comments = map[string][]domain.Comment{}
	}
	if errors.Is(err, store.ErrResourceAccessChanged) && !errors.Is(err, store.ErrAuthForbidden) {
		return domain.Bootstrap{}, nil, false
	}
	if mode == "shadow" {
		legacy, legacyErr := s.store.PagedWorkspaceMetadata(r.Context(), workspace, userID)
		if err != nil && legacyErr == nil {
			slog.Warn("document record read shadow difference", "stage", "read")
		} else if err == nil && legacyErr == nil && len(strings.Split(strings.Trim(r.URL.Path, "/"), "/")) > 2 {
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			want := []domain.Document{}
			if document, lookupErr := documentByID(&legacy, parts[2]); lookupErr == nil {
				want = append(want, *document)
			}
			a, _ := json.Marshal(want)
			b, _ := json.Marshal(data.Documents)
			if string(a) != string(b) {
				slog.Warn("document record read shadow difference", "stage", "document")
			}
		}
		return legacy, legacyErr, true
	}
	return data, err, true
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
	if !s.store.BoundedMetadataEnabled() && documentRecordMode(r.Context(), "FLOW_DOCUMENT_RECORDS") != "on" {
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
	if s.store.BoundedMetadataEnabled() {
		return domain.Bootstrap{}, store.ErrBoundedMetadataCoverage
	}
	return s.workspaceData(r), nil
}
