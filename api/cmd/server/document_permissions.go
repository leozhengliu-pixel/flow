package main

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) listDocumentPermissions(w http.ResponseWriter, r *http.Request) {
	data := s.documentWorkspaceData(r)
	document, err := documentByID(&data, r.PathValue("id"))
	if err != nil || !s.projectedDocumentVisible(data, *document) {
		writeError(w, http.StatusNotFound, "document not found")
		return
	}
	permissions := slices.Clone(document.Permissions)
	authority := takeDocumentReadAuthority(r, "permissions")
	if s.validateIssueRead(w, r, authority.Close) {
		writeJSON(w, http.StatusOK, permissions)
	}
}

func validDocumentPermission(data domain.Bootstrap, permission domain.DocumentPermission) bool {
	permission.SubjectType = strings.ToLower(strings.TrimSpace(permission.SubjectType))
	permission.Role = strings.ToLower(strings.TrimSpace(permission.Role))
	if permission.SubjectID == "" && permission.SubjectType != "workspace" {
		return false
	}
	if !slices.Contains([]string{"owner", "editor", "commenter", "viewer"}, permission.Role) {
		return false
	}
	switch permission.SubjectType {
	case "user":
		return slices.ContainsFunc(data.Users, func(user domain.User) bool { return user.ID == permission.SubjectID })
	case "team":
		return slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == permission.SubjectID })
	case "workspace":
		return permission.SubjectID == "" || permission.SubjectID == data.Workspace.ID || permission.SubjectID == data.Workspace.URLKey
	default:
		return false
	}
}

func (s *server) replaceDocumentPermissions(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Permissions []domain.DocumentPermission `json:"permissions"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	viewerData := s.documentWorkspaceData(r)
	if s.authDisabled && s.store.BoundedMetadataEnabled() {
		// The bounded document projection omits the users directory in development mode.
		var scope store.MetadataRecordScope
		for _, permission := range input.Permissions {
			if strings.EqualFold(strings.TrimSpace(permission.SubjectType), "user") && strings.TrimSpace(permission.SubjectID) != "" {
				scope.Read = append(scope.Read, store.RecordKey{Kind: "users", ID: strings.TrimSpace(permission.SubjectID)})
			}
		}
		if len(scope.Read) > 0 {
			read, found, err := s.store.BeginInstalledMetadataRead(r.Context(), workspaceKey(r))
			if err == nil && !found {
				err = errNotFound
			}
			if err != nil {
				respondMutation(w, err, http.StatusOK, nil)
				return
			}
			defer read.Close()
			release, err := s.store.RetainDocumentSnapshot(r.Context(), len(scope.Read)*2048)
			if writeAuthorizationReadFailure(w, r, err) {
				return
			}
			defer release()
			viewerData.Users = nil
			err = store.VisitMetadataBatches(scope.Read, 1, func(batch []store.RecordKey) error {
				part, err := read.Select(r.Context(), store.MetadataRecordScope{Read: batch})
				if err != nil {
					return err
				}
				for _, user := range part.Data.Users {
					viewerData.Users = append(viewerData.Users, domain.User{ID: strings.Clone(user.ID)})
				}
				part.Close()
				return nil
			})
			if err != nil {
				respondMutation(w, err, http.StatusOK, nil)
				return
			}
		}
	}
	var updated []domain.DocumentPermission
	changed := false
	directory := s.documentMemberDirectory(r)
	accessWorkspace, accessDocumentID := workspaceKey(r), id
	err := s.store.MutateWorkspace(documentMutationScope(r.Context(), id), workspaceKey(r), "document.permissions_updated", id, input, func(data *domain.Bootstrap) error {
		document, err := documentByID(data, id)
		if err != nil {
			return err
		}
		if s.requestDocumentRole(r.Context(), *data, *document) != "owner" {
			return store.ErrAuthForbidden
		}
		before := *document
		before.Permissions = slices.Clone(document.Permissions)
		accessWorkspace, accessDocumentID = data.Workspace.URLKey, document.ID
		defer func() { notifyDocumentOwnerChanges(s, data, directory, before, *document, time.Now().UTC()) }()
		now := time.Now().UTC()
		permissions := make([]domain.DocumentPermission, 0, len(input.Permissions)+1)
		seen := map[string]struct{}{}
		for _, permission := range input.Permissions {
			permission.DocumentID = document.ID
			permission.SubjectType = strings.ToLower(strings.TrimSpace(permission.SubjectType))
			permission.SubjectID = strings.TrimSpace(permission.SubjectID)
			permission.Role = strings.ToLower(strings.TrimSpace(permission.Role))
			key := permission.SubjectType + ":" + permission.SubjectID
			if _, exists := seen[key]; !validDocumentPermission(viewerData, permission) || permission.Role == "owner" && permission.SubjectType != "user" || key == ":" || exists {
				return errInvalid
			}
			seen[key] = struct{}{}
			permission.ID = "document_permission_" + strings.ReplaceAll(key, ":", "_")
			permission.CreatedAt, permission.UpdatedAt = now, now
			permissions = append(permissions, permission)
		}
		if !slices.ContainsFunc(permissions, func(permission domain.DocumentPermission) bool {
			return permission.SubjectType == "user" && permission.SubjectID == document.Creator.ID
		}) {
			permissions = append(permissions, domain.DocumentPermission{ID: "document_permission_" + document.Creator.ID, DocumentID: document.ID, SubjectType: "user", SubjectID: document.Creator.ID, Role: "owner", CreatedAt: now, UpdatedAt: now})
		}
		// A grant that stays keeps its dates; one whose role changes keeps
		// its creation date.
		for index := range permissions {
			if existing := slices.IndexFunc(before.Permissions, func(item domain.DocumentPermission) bool { return item.ID == permissions[index].ID }); existing >= 0 {
				current := before.Permissions[existing]
				permissions[index].CreatedAt = current.CreatedAt
				if unchangedEdit(current, permissions[index]) {
					permissions[index].UpdatedAt = current.UpdatedAt
				}
			}
		}
		updated = slices.Clone(permissions)
		if unchangedEdit(before.Permissions, permissions) {
			return store.ErrNoMutation
		}
		document.Permissions = permissions
		document.MarkUpdated(data.Viewer, now)
		changed = true
		return nil
	})
	if err == nil && changed {
		s.realtime.invalidateDocumentAccess(accessWorkspace, accessDocumentID)
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) updateDocumentPermission(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Role *string `json:"role"`
	}
	if !decodeJSON(w, r, &input) || input.Role == nil {
		writeError(w, http.StatusBadRequest, "role is required")
		return
	}
	role := strings.ToLower(strings.TrimSpace(*input.Role))
	id, permissionID := r.PathValue("id"), r.PathValue("permissionId")
	var updated domain.DocumentPermission
	changed := false
	directory := s.documentMemberDirectory(r)
	accessWorkspace, accessDocumentID := workspaceKey(r), id
	err := s.store.MutateWorkspace(documentMutationScope(r.Context(), id), workspaceKey(r), "document.permission_updated", id, input, func(data *domain.Bootstrap) error {
		document, err := documentByID(data, id)
		if err != nil {
			return err
		}
		if s.requestDocumentRole(r.Context(), *data, *document) != "owner" {
			return store.ErrAuthForbidden
		}
		before := *document
		before.Permissions = slices.Clone(document.Permissions)
		accessWorkspace, accessDocumentID = data.Workspace.URLKey, document.ID
		defer func() { notifyDocumentOwnerChanges(s, data, directory, before, *document, time.Now().UTC()) }()
		index := slices.IndexFunc(document.Permissions, func(permission domain.DocumentPermission) bool { return permission.ID == permissionID })
		if index < 0 || !slices.Contains([]string{"owner", "editor", "commenter", "viewer"}, role) {
			return errInvalid
		}
		if role == "owner" && document.Permissions[index].SubjectType != "user" {
			return errInvalid
		}
		if document.Permissions[index].Role == role {
			updated = document.Permissions[index]
			return store.ErrNoMutation
		}
		document.Permissions[index].Role = role
		document.Permissions[index].UpdatedAt = time.Now().UTC()
		document.MarkUpdated(data.Viewer, document.Permissions[index].UpdatedAt)
		updated = document.Permissions[index]
		changed = true
		return nil
	})
	if err == nil && changed {
		s.realtime.invalidateDocumentAccess(accessWorkspace, accessDocumentID)
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteDocumentPermission(w http.ResponseWriter, r *http.Request) {
	id, permissionID := r.PathValue("id"), r.PathValue("permissionId")
	directory := s.documentMemberDirectory(r)
	accessWorkspace, accessDocumentID := workspaceKey(r), id
	err := s.store.MutateWorkspace(documentMutationScope(r.Context(), id), workspaceKey(r), "document.permission_deleted", id, map[string]string{"permissionId": permissionID}, func(data *domain.Bootstrap) error {
		document, err := documentByID(data, id)
		if err != nil {
			return err
		}
		if s.requestDocumentRole(r.Context(), *data, *document) != "owner" {
			return store.ErrAuthForbidden
		}
		before := *document
		before.Permissions = slices.Clone(document.Permissions)
		accessWorkspace, accessDocumentID = data.Workspace.URLKey, document.ID
		defer func() { notifyDocumentOwnerChanges(s, data, directory, before, *document, time.Now().UTC()) }()
		index := slices.IndexFunc(document.Permissions, func(permission domain.DocumentPermission) bool { return permission.ID == permissionID })
		if index < 0 {
			return errNotFound
		}
		if document.Permissions[index].SubjectType == "user" && document.Permissions[index].SubjectID == document.Creator.ID {
			return errInvalid
		}
		document.Permissions = slices.Delete(document.Permissions, index, index+1)
		document.MarkUpdated(data.Viewer, time.Now().UTC())
		return nil
	})
	if err == nil {
		s.realtime.invalidateDocumentAccess(accessWorkspace, accessDocumentID)
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) listDocumentComments(w http.ResponseWriter, r *http.Request) {
	for attempt := 0; ; attempt++ {
		// The authorization's header read (document_read_authority.go).
		authority := takeDocumentReadAuthority(r, "comments")
		data := s.documentWorkspaceData(r)
		document, err := documentByID(&data, r.PathValue("id"))
		if err != nil || !s.projectedDocumentVisible(data, *document) {
			writeError(w, http.StatusNotFound, "document not found")
			return
		}
		var comments []domain.Comment
		if authority != nil {
			comments, err = s.store.ResourceComments(r.Context(), data.Workspace.URLKey, document.ID)
		} else {
			comments, _, err = s.store.IssueContent(r.Context(), data.Workspace.URLKey, document.ID)
		}
		if err != nil {
			issueRecordsError(w, err)
			return
		}
		if documentReadPreparedHook != nil {
			documentReadPreparedHook()
		}
		if _, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned {
			if !s.validateIssueRead(w, r, authority.Close) {
				return
			}
		} else if authority != nil {
			// Keep the header's authority through comment retrieval.
			if err := authority.ValidateAuthority(r.Context()); errors.Is(err, store.ErrResourceAccessChanged) {
				if !s.retryDocumentReadAuthorization(w, r, attempt) {
					return
				}
				continue
			} else if err != nil {
				issueRecordsError(w, err)
				return
			}
		}
		if comments == nil {
			comments = []domain.Comment{}
		}
		writeJSON(w, http.StatusOK, comments)
		return
	}
}
