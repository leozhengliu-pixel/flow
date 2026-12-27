package main

import (
	"errors"
	"net/http"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// workspaceDataScoped uses the legacy projection when residency is off.
// Callers check ok before using data, so read errors never become empty state.
func (s *server) workspaceDataScoped(w http.ResponseWriter, r *http.Request, scope store.MetadataRecordScope) (domain.Bootstrap, bool) {
	if !s.store.BoundedMetadataEnabled() {
		data, err := s.workspaceDataWithError(r)
		if err != nil {
			respondMutation(w, store.PreWriteDatabaseError(err), http.StatusOK, nil)
			return domain.Bootstrap{}, false
		}
		return data, true
	}
	var data domain.Bootstrap
	var err error
	if s.authDisabled {
		var ok bool
		data, ok, err = s.store.WorkspaceMetadataScoped(r.Context(), workspaceKey(r), scope)
		if err == nil && !ok {
			writeError(w, http.StatusNotFound, "workspace not found")
			return data, false
		}
		data.ViewerRole = "admin"
	} else {
		var key *domain.APIKey
		if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			key = &credential
		}
		data, err = s.store.ProjectScopedMetadata(r.Context(), workspaceKey(r), authUser(r).ID, key, scope)
	}
	if err != nil {
		if errors.Is(err, store.ErrMetadataPageBudget) {
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return domain.Bootstrap{}, false
		}
		issueRecordsError(w, err)
		return domain.Bootstrap{}, false
	}
	filterBootstrapForAPIKey(&data, r)
	return data, true
}

// settingsFields reads complete settings lists in stored order, including lists larger than a point-read page.
func (s *server) settingsFields(w http.ResponseWriter, r *http.Request, fields ...string) (domain.Bootstrap, bool) {
	data, found, err := s.store.WorkspaceMetadataFieldsContext(r.Context(), workspaceKey(r), fields...)
	if err == nil && !found {
		err = store.ErrResourceAccessChanged
	}
	data.ViewerRole = "admin"
	if err == nil && !s.authDisabled {
		var status string
		data.Viewer = authUser(r)
		data.ViewerRole, status, err = s.store.WorkspaceRole(r.Context(), data.Workspace.ID, data.Viewer.ID)
		if err == nil && status != "active" {
			err = store.ErrAuthForbidden
		}
		filterBootstrapForAPIKey(&data, r)
	}
	if err != nil {
		issueRecordsError(w, store.PreWriteDatabaseError(err))
		return domain.Bootstrap{}, false
	}
	return data, true
}
