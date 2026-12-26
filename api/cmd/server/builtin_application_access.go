package main

import (
	"context"
	"net/http"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type builtinInvokerContextKey struct{}

func (s *server) builtinApplicationContext(r *http.Request, app domain.ApplicationInstallation, task domain.AgentTask) (*http.Request, domain.Bootstrap, error) {
	user, err := s.store.UserByID(r.Context(), task.CreatorID)
	if err != nil || !user.Active || user.App {
		return r, domain.Bootstrap{}, refusedAccess(store.ErrAuthForbidden, err)
	}
	metadata, ok := s.store.WorkspaceSettingsMetadata(task.WorkspaceKey)
	if !ok {
		// A replica can be missing a workspace that still exists.
		if _, err := s.store.WorkspaceIDForKey(r.Context(), task.WorkspaceKey); err != nil {
			return r, metadata, refusedAccess(store.ErrAuthForbidden, err)
		}
		return r, metadata, refusedAccess(store.ErrAuthForbidden, store.ErrBoundedMetadataCoverage)
	}
	role, status, err := s.store.WorkspaceRole(r.Context(), metadata.Workspace.ID, user.ID)
	if err != nil || status != "active" || agentWorkspacePolicy(metadata.WorkspaceSettings, role) != nil {
		return r, metadata, refusedAccess(store.ErrAuthForbidden, err)
	}
	ctx := context.WithValue(r.Context(), authUserContextKey{}, user)
	data, err := s.applicationTaskContext(r.WithContext(ctx), task, taskContextOptions{})
	if err != nil {
		return r, data, err
	}
	data.Viewer, data.ViewerRole = app.User(), "app"
	ctx = context.WithValue(r.Context(), builtinInvokerContextKey{}, user)
	return r.WithContext(ctx), data, nil
}
