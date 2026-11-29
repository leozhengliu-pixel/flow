package main

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func teamSettingsPatchRef(r *http.Request) (string, bool) {
	if r.Method != http.MethodPatch {
		return "", false
	}
	if _, matched := scaleEscapedRouteParts(r, "/api/teams/{id}/settings"); !matched {
		return "", false
	}
	// Unescape only the matched segment, as ServeMux does for PathValue.
	ref, err := url.PathUnescape(strings.Split(r.URL.EscapedPath(), "/")[3])
	return ref, err == nil
}

func (s *server) authorizeTeamSettingsPatch(w http.ResponseWriter, r *http.Request, ref string) bool {
	read, err := s.readTeamSettings(r, ref, true)
	if err != nil {
		if !writeStoreReadUnavailable(w, err) {
			writeError(w, http.StatusForbidden, "This resource is outside your teams")
		}
		return false
	}
	defer read.Close()
	membership, _ := checkedSettingsReadMembership(r, workspaceKey(r), authUser(r).ID)
	if !workspaceAdminRole(membership.role) {
		permission := teamSettingsPatchPermission(r, read.SettingsPermission)
		if writeAuthorizationBodyError(w, r) {
			return false
		}
		if !teamOperationAllowed(domain.TeamSettings{}, permission, read.TeamRole, membership.role) {
			writeError(w, http.StatusForbidden, teamOperationDeniedMessage(permission, membership.role))
			return false
		}
	}
	if !read.Allowed {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return false
	}
	return true
}

func (s *server) readTeamSettings(r *http.Request, ref string, authorizationOnly bool) (*store.TeamSettingsRead, error) {
	viewer := authUser(r)
	membership, close, err := s.settingsReadAccess(r, viewer.ID)
	if err != nil {
		return nil, err
	}
	defer close()
	if s.authDisabled {
		viewer.ID = ""
	}
	return s.store.BeginTeamSettingsRead(r.Context(), membership.workspace, store.TeamSettingsReadRequest{
		WorkspaceID: membership.workspaceID, Viewer: viewer, Role: membership.role,
		Key: documentRecordCredential(r), Ref: ref, AuthorizationOnly: authorizationOnly,
	})
}

func (s *server) getTeamSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	read, err := s.readTeamSettings(r, id, false)
	if err != nil {
		if errors.Is(err, store.ErrAuthForbidden) {
			writeError(w, http.StatusForbidden, "This resource is outside your teams")
		} else {
			publicResourceDirectoryError(w, err)
		}
		return
	}
	defer read.Close()
	if !read.Allowed {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return
	}
	writeJSON(w, http.StatusOK, teamSettings(&read.Data, id))
}
