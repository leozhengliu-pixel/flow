package store

import (
	"context"
	"errors"
	"slices"

	"flow/api/internal/domain"
)

func mergeDocumentRecordMutation(ctx context.Context, data *domain.Bootstrap, stored domain.Bootstrap, scope MetadataRecordScope) {
	// Deletion creates its trash id inside the callback. Only new trash rows
	// may extend the declared write set; existing unrelated payloads stay shared.
	newTrash := []domain.TrashEntry{}
	for _, entry := range data.Trash {
		if !slices.ContainsFunc(stored.Trash, func(item domain.TrashEntry) bool { return item.ID == entry.ID }) {
			scope.Write = append(scope.Write, RecordKey{Kind: "trash", ID: entry.ID})
			newTrash = append(newTrash, entry)
		}
	}
	newDocuments := []domain.Document{}
	for _, document := range data.Documents {
		if metadataRecordSelected(scope, "documents", document.ID, true) && !slices.ContainsFunc(stored.Documents, func(item domain.Document) bool { return item.ID == document.ID }) {
			newDocuments = append(newDocuments, document)
		}
	}
	viewer, role, teams := data.Viewer, data.ViewerRole, data.ViewerTeamIDs
	restoreMetadataRecordFields(WithMetadataRecords(ctx, scope), data, stored, metadataRecordFields(scope))
	data.Viewer, data.ViewerRole, data.ViewerTeamIDs = viewer, role, teams
	// These callbacks prepend new/restored records. Preserve that order when
	// merging the selected records into the untouched collection.
	if len(newTrash) > 0 {
		data.Trash = append(newTrash, slices.DeleteFunc(data.Trash, func(entry domain.TrashEntry) bool {
			return slices.ContainsFunc(newTrash, func(item domain.TrashEntry) bool { return item.ID == entry.ID })
		})...)
	}
	if len(newDocuments) > 0 {
		data.Documents = append(newDocuments, slices.DeleteFunc(data.Documents, func(document domain.Document) bool {
			return slices.ContainsFunc(newDocuments, func(item domain.Document) bool { return item.ID == document.ID })
		})...)
	}
}

// SelectedDocumentMetadata is a trusted storage read. It projects the owned
// selection through the existing policy, including favorites and trash access.
// The selector must only inspect the immutable input; it may not retain it.
func (s *SQLiteStore) SelectedDocumentMetadata(ctx context.Context, workspace, userID string, key *domain.APIKey, selectScope func(domain.Bootstrap) (MetadataRecordScope, bool)) (domain.Bootstrap, error) {
	if s.BoundedMetadataEnabled() {
		// An arbitrary selector can inspect any collection. Bounded callers
		// must use an owned reader with an explicit selection contract.
		return domain.Bootstrap{}, ErrBoundedMetadataCoverage
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	stamp, err := readMetadataStamp(ctx, s.db, workspace)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	s.mu.RLock()
	source, exists := s.workspaces[workspace]
	known, exact := s.copyRevisionLocked(workspace)
	var data domain.Bootstrap
	selected := false
	var scope MetadataRecordScope
	if exists {
		var ok bool
		scope, ok = selectScope(source)
		if ok && validateMetadataRecordScope(scope) == nil {
			selected = true
		} else {
			scope = MetadataRecordScope{}
		}
		if selected && exact && known.workspaceID == stamp.workspaceID && known.revision == stamp.revision {
			data = metadataRecordSnapshot(source, scope, metadataRecordFields(scope))
		}
	}
	s.mu.RUnlock()
	if !selected {
		return domain.Bootstrap{}, ErrResourceAccessChanged
	}
	if data.Workspace.ID == "" {
		hydrated, hydrateErr := s.HydrateWorkspaceMetadata(ctx, workspace, scope)
		if hydrateErr != nil {
			return domain.Bootstrap{}, ErrResourceAccessChanged
		}
		data = hydrated.Data
	}
	if userID != "" {
		data, err = s.projectDocumentRecordMetadata(ctx, workspace, userID, key, data)
		if err != nil {
			return domain.Bootstrap{}, err
		}
	} else {
		stripTrashLinks(&data)
		data.ViewerRole = "admin"
	}
	current, err := readMetadataStamp(ctx, s.db, workspace)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if current != stamp {
		return domain.Bootstrap{}, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return data, nil
}

func (s *SQLiteStore) projectDocumentRecordMetadata(ctx context.Context, workspace, userID string, key *domain.APIKey, data domain.Bootstrap) (domain.Bootstrap, error) {
	before, err := s.ResolveAccess(ctx, workspace, userID, key)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	projected, ok, err := s.projectBootstrapForUser(ctx, data, userID)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if !ok {
		return domain.Bootstrap{}, ErrAuthForbidden
	}
	after, err := s.ResolveAccess(ctx, workspace, userID, key)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if before.AuthzEpoch != after.AuthzEpoch || before.CredentialScope != after.CredentialScope {
		return domain.Bootstrap{}, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return projected, nil
}
