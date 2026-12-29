package main

import (
	"context"
	"net/http"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) requestAccountSettings(ctx context.Context, workspace, userID string) (domain.UserSettings, bool, error) {
	if !s.store.BoundedMetadataEnabled() {
		settings, found := s.store.AccountSettings(workspace, userID)
		return settings, found, nil
	}
	read, found, err := s.store.BeginAccountCollectionRead(ctx, workspace, userID, false)
	if err != nil || !found {
		return domain.UserSettings{}, found, err
	}
	if !registerRequestReadClose(ctx, read.Close) {
		read.Close()
		return domain.UserSettings{}, true, store.ErrBoundedMetadataCoverage
	}
	return read.Settings, true, nil
}

// accountCollections reads the user's settings and, when requested, their
// passkeys in source order. A bounded read that fails reports the workspace
// as missing.
func (s *server) accountCollections(ctx context.Context, workspace, userID string, passkeys bool) ([]domain.Passkey, domain.UserSettings, bool) {
	keys, settings, found, _ := s.readAccountCollections(ctx, workspace, userID, passkeys)
	return keys, settings, found
}

// readAccountCollections distinguishes a failed read from a missing workspace.
func (s *server) readAccountCollections(ctx context.Context, workspace, userID string, passkeys bool) ([]domain.Passkey, domain.UserSettings, bool, error) {
	if !s.store.BoundedMetadataEnabled() {
		if !passkeys {
			settings, found := s.store.AccountSettings(workspace, userID)
			return nil, settings, found, nil
		}
		keys, settings, found := s.store.AccountCollections(workspace, userID)
		return keys, settings, found, nil
	}
	read, found, err := s.store.BeginAccountCollectionRead(ctx, workspace, userID, passkeys)
	if err != nil || !found {
		return nil, domain.UserSettings{}, false, err
	}
	if !registerRequestReadClose(ctx, read.Close) {
		defer read.Close()
	}
	return read.Passkeys, read.Settings, true, nil
}

func (s *server) accountPanel(w http.ResponseWriter, r *http.Request, userID string, passkeys bool) ([]domain.Passkey, domain.UserSettings, bool) {
	if r.Context().Value(issueReadSnapshotKey{}) != nil {
		read, ok, err := s.store.BeginPinnedAccountRead(r.Context(), workspaceKey(r), userID, passkeys)
		if err != nil {
			issueRequestAccessError(w, r, err)
			return nil, domain.UserSettings{}, false
		}
		if !registerRequestReadClose(r.Context(), read.Close) {
			defer read.Close()
		}
		return read.Passkeys, read.Settings, ok
	}
	items, settings, ok, err := s.readAccountCollections(r.Context(), workspaceKey(r), userID, passkeys)
	if err != nil {
		issueRequestAccessError(w, r, err)
	} else if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
	}
	return items, settings, ok
}
