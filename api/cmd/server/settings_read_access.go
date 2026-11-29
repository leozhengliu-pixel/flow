package main

import (
	"net/http"

	"flow/api/internal/store"
)

type settingsReadMembershipKey struct{}

type settingsReadMembership struct {
	workspace, workspaceID, userID, role string
}

// These routes require active membership at the resource authorization step.
// Their handlers apply the narrower row policy after the workspace checks.
func settingsReadRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux); mux != nil {
		_, pattern := mux.Handler(r)
		switch pattern {
		case "GET /api/account/settings", "GET /api/api-keys", "GET /api/teams/{id}/settings", "GET /api/oauth-applications/{id}/webhook", "GET /api/webhooks", "GET /api/webhooks/{id}",
			"GET /api/webhooks/{id}/failures", "GET /api/webhooks/{id}/deliveries", "GET /api/webhooks/{id}/deliveries/{deliveryId}":
			return true
		}
	}
	return false
}

func checkedSettingsReadMembership(r *http.Request, workspace, userID string) (settingsReadMembership, bool) {
	membership, ok := r.Context().Value(settingsReadMembershipKey{}).(settingsReadMembership)
	return membership, ok && membership.workspace == workspace && membership.userID == userID
}

func (s *server) settingsReadAccess(r *http.Request, userID string) (settingsReadMembership, func(), error) {
	workspace := workspaceKey(r)
	if !s.authDisabled {
		if membership, ok := checkedSettingsReadMembership(r, workspace, userID); ok {
			return membership, func() {}, nil
		}
	}
	identity, found, err := s.store.BeginInstalledWorkspaceIdentityRead(r.Context(), workspace)
	if err != nil {
		return settingsReadMembership{}, nil, err
	}
	if !found {
		return settingsReadMembership{}, nil, errNotFound
	}
	closeIdentity := func() { _ = identity.Close() }
	membership := settingsReadMembership{workspace: identity.Identity.RegistryKey, workspaceID: identity.Identity.ID, userID: userID, role: "admin"}
	if !s.authDisabled {
		role, status, err := s.store.WorkspaceRole(r.Context(), membership.workspaceID, userID)
		if err != nil {
			closeIdentity()
			return settingsReadMembership{}, nil, err
		}
		if status != "active" {
			closeIdentity()
			return settingsReadMembership{}, nil, store.ErrAuthForbidden
		}
		membership.role = role
	}
	return membership, closeIdentity, nil
}
