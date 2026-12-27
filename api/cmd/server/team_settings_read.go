package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"flow/api/internal/store"
)

type teamSettingsPatchAuthorizationKey struct{}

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
		if errors.Is(err, errNotFound) || !writeAuthorizationReadFailure(w, r, err) {
			writeError(w, http.StatusForbidden, "This resource is outside your teams")
		}
		return false
	}
	defer read.Close()
	ownersOnly := teamSettingsPatchPermission(r, "") == "owners"
	if writeAuthorizationBodyError(w, r) {
		return false
	}
	if !read.Access.AllowsPatch(ownersOnly) {
		permission := read.Access.SettingsPermission
		if ownersOnly {
			permission = "owners"
		}
		writeError(w, http.StatusForbidden, teamOperationDeniedMessage(permission, read.Access.WorkspaceRole))
		return false
	}
	if !read.Allowed {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return false
	}
	access := store.TeamSettingsPatchAuthorization{WorkspaceID: read.Access.WorkspaceID, OwnersOnly: ownersOnly, Key: documentRecordCredential(r)}
	access.AllowMember = teamMembershipGainRule(access.Key)
	if key := access.Key; key != nil && key.SecretHash != "" {
		access.CheckCredential = func(ctx context.Context) error {
			return s.requestAPIKeyCredentialValid(ctx, r)
		}
	}
	*r = *r.WithContext(context.WithValue(r.Context(), teamSettingsPatchAuthorizationKey{}, &access))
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
	key := documentRecordCredential(r)
	read, err := s.store.BeginTeamSettingsRead(r.Context(), membership.workspace, store.TeamSettingsReadRequest{
		WorkspaceID: membership.workspaceID, Viewer: viewer,
		Key: key, Ref: ref, AuthorizationOnly: authorizationOnly,
	})
	// PATCH rechecks the credential in the writer. Internal callers may carry
	// a synthetic key whose scope still applies.
	if err == nil && !authorizationOnly && key != nil && key.SecretHash != "" {
		err = s.requestAPIKeyCredentialValid(r.Context(), r)
		if err != nil {
			read.Close()
			return nil, err
		}
	}
	return read, err
}

func (s *server) getTeamSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	read, err := s.readTeamSettings(r, id, false)
	if err != nil {
		if authorizationDenied(err) {
			writeError(w, http.StatusForbidden, "This resource is outside your teams")
		} else if authorizationRetryAfter(err) == 0 {
			publicResourceDirectoryError(w, err)
		} else {
			writeAuthorizationReadFailure(w, r, err)
		}
		return
	}
	defer read.Close()
	if !read.Allowed {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return
	}
	if s.validateIssueRead(w, r, read.Close) {
		writeJSON(w, http.StatusOK, teamSettings(&read.Data, id))
	}
}
