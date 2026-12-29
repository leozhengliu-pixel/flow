package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"

	jsoniter "github.com/json-iterator/go"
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
// The selector reads reference headers from the declared collections. It may
// not retain its input. Only the resulting scope is hydrated with full rows.
func (s *SQLiteStore) SelectedDocumentMetadata(ctx context.Context, workspace, userID string, key *domain.APIKey, collections []string, selectScope func(domain.Bootstrap) (MetadataRecordScope, bool)) (domain.Bootstrap, error) {
	if s.BoundedMetadataEnabled() {
		// An arbitrary selector can inspect any collection. Bounded callers
		// must use an owned reader with an explicit selection contract.
		return domain.Bootstrap{}, ErrBoundedMetadataCoverage
	}
	if held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead); held.database == s.db {
		// This read owns its selection and must perform a live final check.
		return domain.Bootstrap{}, ErrMetadataRecordQuery
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	stamp, epoch, err := s.accessStampAndEpoch(ctx, workspace)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	s.mu.RLock()
	source, exists := s.workspaces[workspace]
	known, exact := s.copyRevisionLocked(workspace)
	var data domain.Bootstrap
	current := exists && exact && known.workspaceID == stamp.workspaceID && known.revision == stamp.revision
	if current {
		var scope MetadataRecordScope
		scope, err = legacySelectionScope(source, selectScope)
		if err == nil {
			data = metadataRecordSnapshot(source, scope, metadataRecordFields(scope))
		}
	}
	s.mu.RUnlock()
	if !current {
		var snapshotStamp copyStamp
		var snapshotEpoch string
		data, snapshotStamp, snapshotEpoch, err = s.legacyRecordSelectionSnapshot(ctx, workspace, collections, selectScope)
		if err == nil && snapshotStamp.workspaceID != stamp.workspaceID {
			return domain.Bootstrap{}, ErrAuthForbidden
		}
		if err == nil && snapshotEpoch != epoch {
			return domain.Bootstrap{}, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
		}
		stamp = snapshotStamp
	}
	if err != nil {
		return domain.Bootstrap{}, err
	}
	return s.projectSelectedMetadataAt(ctx, workspace, userID, key, data, stamp, epoch)
}

func legacySelectionScope(source domain.Bootstrap, selectScope func(domain.Bootstrap) (MetadataRecordScope, bool)) (MetadataRecordScope, error) {
	scope, ok := selectScope(source)
	if !ok {
		return MetadataRecordScope{}, ErrMetadataRecordQuery
	}
	return scope, validateMetadataRecordScope(scope)
}

func (s *SQLiteStore) legacyRecordSelectionSnapshot(ctx context.Context, workspace string, collections []string, selectScope func(domain.Bootstrap) (MetadataRecordScope, bool)) (domain.Bootstrap, copyStamp, string, error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, "", err
	}
	defer tx.Rollback()
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, workspace)
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, "", err
	}
	limit := min(s.maxStateBytes, MetadataRecordPageMaxBytes)
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_states WHERE workspace_key=?`, limit, workspace).Scan(&raw); err != nil {
		return domain.Bootstrap{}, copyStamp{}, "", err
	}
	if raw == nil {
		return domain.Bootstrap{}, copyStamp{}, "", ErrMetadataPageBudget
	}
	// A new slug or reciprocal project link can change which IDs the selector
	// needs. Choose them in the same SQL snapshot that supplies their bodies.
	source, err := s.legacyRecordSelectionHeaders(ctx, tx, workspace, raw, collections)
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, "", err
	}
	scope, err := legacySelectionScope(source, selectScope)
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, "", err
	}
	data, err := s.decodeWorkspaceMetadata(WithMetadataRecords(ctx, scope), workspace, raw, tx)
	return data, stamp, epoch, err
}

var legacyRecordSelectionFields = map[string][]string{
	"documents":           {"id", "slugId", "previousSlugIds", "projectIds"},
	"projects":            {"id", "slugId", "previousSlugIds", "resources"},
	"initiatives":         {"id", "slugId", "previousSlugIds", "projectIds"},
	"trash":               {"id", "resourceId", "resourceType", "slugId", "previousSlugIds"},
	"projectRelations":    {"id", "relatedProjectId"},
	"initiativeRelations": {"id", "relatedInitiativeId"},
}

func (s *SQLiteStore) legacyRecordSelectionHeaders(ctx context.Context, tx *sqlTx, workspace string, raw []byte, collections []string) (domain.Bootstrap, error) {
	var data domain.Bootstrap
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return data, err
	}
	var split map[string]string
	if manifest := root[metadataCollectionsKey]; len(manifest) > 0 {
		if err := json.Unmarshal(manifest, &split); err != nil {
			return data, err
		}
	}
	for _, collection := range collections {
		fields, ok := legacyRecordSelectionFields[collection]
		if !ok {
			return domain.Bootstrap{}, ErrMetadataRecordQuery
		}
		keep := func(field string) bool { return slices.Contains(fields, field) }
		if split[collection] == "array" {
			if err := s.readCanonicalRecordHeaders(ctx, tx, workspace, collection, &data, keep); err != nil {
				return domain.Bootstrap{}, err
			}
			continue
		}
		if err := readInlineRecordHeaders(root[collection], collection, &data, keep); err != nil {
			return domain.Bootstrap{}, err
		}
	}
	return data, nil
}

func readInlineRecordHeaders(raw json.RawMessage, collection string, data *domain.Bootstrap, keep func(string) bool) error {
	if len(raw) == 0 {
		return nil
	}
	index, _, ok := metadataLogicalField(collection)
	if !ok || reflect.TypeFor[domain.Bootstrap]().Field(index).Type.Kind() != reflect.Slice {
		return ErrMetadataRecordQuery
	}
	target := reflect.ValueOf(data).Elem().Field(index)
	iter := jsoniter.ParseBytes(jsoniter.ConfigCompatibleWithStandardLibrary, raw)
	for iter.ReadArray() {
		header, err := projectLegacyRecordHeader(iter, nil, keep)
		if err != nil {
			return err
		}
		value := reflect.New(target.Type().Elem())
		if err := json.Unmarshal(header, value.Interface()); err != nil {
			return err
		}
		target.Set(reflect.Append(target, value.Elem()))
	}
	return iter.Error
}

func (s *SQLiteStore) projectSelectedMetadataAt(ctx context.Context, workspace, userID string, key *domain.APIKey, data domain.Bootstrap, stamp copyStamp, epoch string) (domain.Bootstrap, error) {
	var err error
	if data.Workspace.ID != stamp.workspaceID {
		return domain.Bootstrap{}, ErrAuthForbidden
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
	current, currentEpoch, err := s.accessStampAndEpoch(ctx, workspace)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if current.workspaceID != stamp.workspaceID || currentEpoch != epoch || epoch == "" && current != stamp {
		return domain.Bootstrap{}, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return data, ctx.Err()
}

func (s *SQLiteStore) projectDocumentRecordMetadata(ctx context.Context, workspace, userID string, key *domain.APIKey, data domain.Bootstrap) (domain.Bootstrap, error) {
	projected, _, err := s.projectDocumentRecordMetadataWithAccess(ctx, workspace, userID, key, data, nil, nil, nil)
	return projected, err
}

func (s *SQLiteStore) projectDocumentRecordMetadataWithAccess(ctx context.Context, workspace, userID string, key *domain.APIKey, data domain.Bootstrap, projection *ResourceDirectoryRead, reader *sqlTx, viewer *DocumentRead) (domain.Bootstrap, AccessContext, error) {
	before, err := s.resolveAccess(ctx, workspace, userID, key, false, nil, projection, reader)
	if err != nil {
		return domain.Bootstrap{}, AccessContext{}, err
	}
	var narrow, ok bool
	var projected domain.Bootstrap
	if viewer != nil {
		memo := resourcePolicyMemoFor(ctx, s, workspace)
		if projection != nil && memo != nil && memo.owner == projection.owner && memo.tx == reader && projection.projectMember(before, userID) {
			narrow, err = viewer.projectViewerWork(ctx, reader, userID)
		}
		if err == nil && !narrow {
			err = viewer.documentRosterWork(ctx, userID)
		}
		if err != nil {
			return domain.Bootstrap{}, AccessContext{}, err
		}
	}
	if narrow {
		data.Viewer, data.ViewerRole = before.policy.metadata.Viewer, before.policy.metadata.ViewerRole
		// Principal rows carry the requested ID. Projection uses stored IDs,
		// including on databases where lookup equality is less restrictive.
		data.TeamMembers, err = s.listTeamMembers(ctx, data.Workspace.ID, userID)
		if err == nil {
			projection.ProjectViewerOnly = true
			data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(m domain.TeamMember) bool { return m.UserID != userID })
			projected, ok, err = s.finishMembershipProjection(ctx, data, userID, nil)
		}
	} else {
		projected, ok, err = s.projectBootstrapForUser(ctx, data, userID)
	}
	if err != nil {
		return domain.Bootstrap{}, AccessContext{}, err
	}
	if !ok {
		return domain.Bootstrap{}, AccessContext{}, ErrAuthForbidden
	}
	after, err := s.resolveAccess(ctx, workspace, userID, key, false, nil, projection, reader)
	if err != nil {
		return domain.Bootstrap{}, AccessContext{}, err
	}
	if before.AuthzEpoch != after.AuthzEpoch || before.CredentialScope != after.CredentialScope {
		return domain.Bootstrap{}, AccessContext{}, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return projected, after, nil
}
