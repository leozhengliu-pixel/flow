package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	jsoniter "github.com/json-iterator/go"
)

var resourceWindowCoreFields = []string{"teams", "teamSettings", "teamParents", "workspaceSettings", "userSettings", "settings", "favorites", "favoriteFolders", "subscriptions", "threadSubscriptions", "documentTemplates", "states", "labels", "cycleSettings", "projectStatuses", "teamResourceSections", "teamPinnedResources", "users", "members", "teamMembers", "invitations", "departedMembers"}

func (s *SQLiteStore) ResourceWindowRevision(ctx context.Context, workspace string) (string, error) {
	stamp, err := readMetadataStamp(ctx, s.db, workspace)
	return strconv.FormatInt(stamp.revision, 10), err
}

// TrashWindow uses the directory's header decoder and listing policy without
// projecting other resource collections.
func (r *IssueReadSnapshot) TrashWindow(ctx context.Context, workspace string, access AccessContext) (domain.Bootstrap, string, error) {
	p := access.policy
	stamp, epoch, ok := r.store.pinnedSnapshotStamp(ctx, r.tx, workspace)
	if !ok || r.tx == nil || access.checkBinding(r.store) != nil || p.workspace != workspace || p.key != nil || epoch != p.epoch || stamp != p.stamp {
		return domain.Bootstrap{}, "", ErrPeerSnapshotRequired
	}
	window := ResourceWindowRead{owner: r.work}
	if err := r.work.recoverSnapshotSource(ctx, r.tx, p.workspace, stamp, []string{"workspace", "trash"}); err != nil {
		return domain.Bootstrap{}, "", err
	}
	if err := window.readWindowFields(ctx, p.principal, []string{"trash"}, []string{"trash"}, nil); err != nil {
		return domain.Bootstrap{}, "", err
	}
	data := domain.Bootstrap{Workspace: p.metadata.Workspace, Viewer: p.metadata.Viewer, ViewerRole: p.metadata.ViewerRole}
	data.Trash = slices.DeleteFunc(window.Data.Trash, p.teams.trashHidden(data, true, nil))
	return data, strconv.FormatInt(stamp.revision, 10), ctx.Err()
}

// ResourceWindowMetadata uses the resource windows immutable record snapshot and projection.
// Only directory headers are copied; unrelated bodies and restore payloads stay
// in the canonical records. Membership projection retains the legacy policy.
func (s *SQLiteStore) ResourceWindowMetadata(ctx context.Context, workspace, userID string, key *domain.APIKey, kind string) (domain.Bootstrap, string, error) {
	if held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead); held.database == s.db {
		return domain.Bootstrap{}, "", ErrMetadataRecordQuery
	}
	if s.BoundedMetadataEnabled() {
		// Other windows use projects to filter linked resources and compute
		// counts. Only the projects directory presents project headers.
		read, err := s.beginResourceWindowRead(ctx, workspace, userID, key, kind, kind != "projects")
		if err != nil {
			return domain.Bootstrap{}, "", err
		}
		if !registerMetadataOutputClose(ctx, read.Close) {
			read.Close()
			return domain.Bootstrap{}, "", recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
		}
		return read.Data, read.Revision, nil
	}
	stamp, epoch, err := s.accessStampAndEpoch(ctx, workspace)
	if err != nil {
		return domain.Bootstrap{}, "", err
	}
	s.mu.RLock()
	source, exists := s.workspaces[workspace]
	known, exact := s.copyRevisionLocked(workspace)
	if !exists || !exact || known.workspaceID != stamp.workspaceID || known.revision != stamp.revision {
		s.mu.RUnlock()
		data, snapshotStamp, epoch, err := s.resourceWindowCanonicalMetadata(ctx, workspace, kind)
		if err != nil {
			return domain.Bootstrap{}, "", err
		}
		if snapshotStamp.workspaceID != stamp.workspaceID {
			return domain.Bootstrap{}, "", ErrAuthForbidden
		}
		return s.resourceWindowProjectAt(ctx, workspace, userID, key, data, snapshotStamp, epoch)
	}
	fields := slices.Clone(resourceWindowCoreFields)
	value := reflect.ValueOf(&source).Elem()
	for _, field := range persistedMetadataFields() {
		if slices.Contains([]string{"core", "documents", "projects", "initiatives", "cycles", "trash"}, kind) && slices.Contains([]string{"documents", "projects", "initiatives", "cycles"}, field.name) {
			fields = append(fields, field.name)
			value.Field(field.index).Set(resourceWindowHeaders(field.name, value.Field(field.index)))
		}
	}
	switch kind {
	case "core", "users", "members", "teamMembers", "departedMembers", "invitations":
	case "documents", "projects", "initiatives", "cycles":
	case "trash":
		fields = append(fields, "trash")
		entries := make([]domain.TrashEntry, len(source.Trash))
		for index, entry := range source.Trash {
			entry.Links = nil
			// The directory needs the saved resource's identity and parent, never
			// its body. Decode only those fields, even for a very large payload.
			var header resourceWindowTrashHeader
			if json.Unmarshal(entry.Payload, &header) != nil {
				s.mu.RUnlock()
				return domain.Bootstrap{}, "", ErrResourceAccessChanged
			}
			entry.Payload, _ = json.Marshal(header)
			entries[index] = entry
		}
		source.Trash = entries
	default:
		s.mu.RUnlock()
		return domain.Bootstrap{}, "", ErrMetadataRecordQuery
	}
	scope := MetadataRecordScope{Fields: fields}
	data := metadataRecordSnapshot(source, scope, fields)
	s.mu.RUnlock()
	return s.resourceWindowProjectAt(ctx, workspace, userID, key, data, stamp, epoch)
}

func (s *SQLiteStore) resourceWindowProjectAt(ctx context.Context, workspace, userID string, key *domain.APIKey, data domain.Bootstrap, stamp copyStamp, epoch string) (domain.Bootstrap, string, error) {
	data, err := s.projectSelectedMetadataAt(ctx, workspace, userID, key, data, stamp, epoch)
	if err != nil {
		return domain.Bootstrap{}, "", err
	}
	return data, strconv.FormatInt(stamp.revision, 10), nil
}

func (s *SQLiteStore) resourceWindowCanonicalMetadata(ctx context.Context, workspace, kind string) (domain.Bootstrap, copyStamp, string, error) {
	collections, err := resourceWindowCollections(kind)
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, "", err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, "", err
	}
	defer tx.Rollback()
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, workspace)
	if err != nil {
		return domain.Bootstrap{}, copyStamp{}, "", err
	}
	data, err := s.readResourceWindowMetadata(ctx, tx, workspace, collections)
	return data, stamp, epoch, err
}

func (s *SQLiteStore) readResourceWindowMetadata(ctx context.Context, tx *sqlTx, workspace string, collections []string) (domain.Bootstrap, error) {
	data, split, err := s.resourceWindowCoreRecords(ctx, tx, workspace)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	for _, collection := range collections {
		keep := func(field string) bool { return resourceWindowHeaderField(collection, field) }
		if split[collection] == "array" {
			if err := s.readCanonicalRecordHeaders(ctx, tx, workspace, collection, &data, keep); err != nil {
				return domain.Bootstrap{}, err
			}
			continue
		}
		field := s.jsonText("data", collection)
		var size sql.NullInt64
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT LENGTH(`+field+`),CASE WHEN LENGTH(`+field+`)<=? THEN `+field+` ELSE NULL END FROM workspace_states WHERE workspace_key=?`, MetadataRecordPageMaxBytes, workspace).Scan(&size, &raw); err != nil {
			return domain.Bootstrap{}, err
		}
		if size.Int64 > MetadataRecordPageMaxBytes {
			return domain.Bootstrap{}, ErrMetadataPageBudget
		}
		if err := readInlineRecordHeaders(raw, collection, &data, keep); err != nil {
			return domain.Bootstrap{}, err
		}
	}
	normalizeStoredMetadata(&data)
	return data, nil
}

func (s *SQLiteStore) readCanonicalRecordHeaders(ctx context.Context, tx *sqlTx, workspace, collection string, data *domain.Bootstrap, keep func(string) bool) error {
	index, _, ok := metadataLogicalField(collection)
	if !ok || reflect.TypeFor[domain.Bootstrap]().Field(index).Type.Kind() != reflect.Slice {
		return ErrMetadataRecordQuery
	}
	target := reflect.ValueOf(data).Elem().Field(index)
	for offset := 0; ; offset += 128 {
		rows, err := tx.QueryContext(ctx, `SELECT record_key,LENGTH(data) FROM workspace_metadata_records WHERE workspace_key=? AND field=? ORDER BY collection_order,record_key LIMIT 128 OFFSET ?`, workspace, collection, offset)
		if err != nil {
			return err
		}
		type candidate struct {
			id   string
			size int64
		}
		var candidates []candidate
		for rows.Next() {
			var item candidate
			if err := rows.Scan(&item.id, &item.size); err != nil {
				rows.Close()
				return err
			}
			candidates = append(candidates, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, item := range candidates {
			reader := &canonicalMetadataReader{ctx: ctx, tx: tx, workspace: workspace, key: RecordKey{Kind: collection, ID: item.id}, size: item.size}
			iter := jsoniter.Parse(jsoniter.ConfigCompatibleWithStandardLibrary, reader, 4096)
			raw, err := projectLegacyRecordHeader(iter, reader, keep)
			if collection == "trash" && keep("permissions") && err == ErrMetadataPageBudget {
				continue
			}
			if err != nil {
				return err
			}
			value := reflect.New(target.Type().Elem())
			if err := json.Unmarshal(raw, value.Interface()); err != nil {
				return err
			}
			target.Set(reflect.Append(target, value.Elem()))
		}
		if len(candidates) < 128 {
			return nil
		}
	}
}

// Old roots can contain unrelated inline collections. Extract only the core
// fields in SQL, then read their split records in bounded batches. This avoids
// decoding an unsplit legacy workspace just to obtain its directory policy.
func (s *SQLiteStore) resourceWindowCoreRecords(ctx context.Context, tx *sqlTx, workspace string) (domain.Bootstrap, map[string]string, error) {
	root := map[string]json.RawMessage{}
	fields := append([]string{"workspace", "viewer", "viewerRole", metadataCollectionsKey}, resourceWindowCoreFields...)
	remaining := 2 << 20
	for _, field := range fields {
		expression := s.jsonText("data", field)
		var size sql.NullInt64
		var value sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT LENGTH(`+expression+`),CASE WHEN LENGTH(`+expression+`)<=? THEN `+expression+` ELSE NULL END FROM workspace_states WHERE workspace_key=?`, MetadataRecordPageMaxBytes, workspace).Scan(&size, &value); err != nil {
			return domain.Bootstrap{}, nil, err
		}
		if size.Valid && size.Int64 > MetadataRecordPageMaxBytes {
			return domain.Bootstrap{}, nil, ErrMetadataPageBudget
		}
		if !value.Valid {
			continue
		}
		raw := json.RawMessage(value.String)
		if field == "viewerRole" {
			raw, _ = json.Marshal(value.String)
		}
		remaining -= len(raw)
		if remaining < 0 {
			return domain.Bootstrap{}, nil, ErrMetadataPageBudget
		}
		root[field] = raw
	}
	var collections map[string]string
	if raw := root[metadataCollectionsKey]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &collections); err != nil {
			return domain.Bootstrap{}, nil, err
		}
	}
	delete(root, metadataCollectionsKey)
	for _, field := range resourceWindowCoreFields {
		kind := collections[field]
		if kind == "" {
			continue
		}
		array := []json.RawMessage{}
		object := map[string]json.RawMessage{}
		for offset := 0; ; offset += 128 {
			rows, err := tx.QueryContext(ctx, `SELECT record_key,LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field=? ORDER BY collection_order,record_key LIMIT 128 OFFSET ?`, MetadataRecordPageMaxBytes, workspace, field, offset)
			if err != nil {
				return domain.Bootstrap{}, nil, err
			}
			count := 0
			for rows.Next() {
				var id string
				var size int
				var raw []byte
				if err := rows.Scan(&id, &size, &raw); err != nil {
					rows.Close()
					return domain.Bootstrap{}, nil, err
				}
				remaining -= size
				if size > MetadataRecordPageMaxBytes || raw == nil || remaining < 0 {
					rows.Close()
					return domain.Bootstrap{}, nil, ErrMetadataPageBudget
				}
				if kind == "array" {
					array = append(array, raw)
				} else {
					object[id] = raw
				}
				count++
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return domain.Bootstrap{}, nil, err
			}
			if count < 128 {
				break
			}
		}
		if kind == "array" {
			root[field], _ = json.Marshal(array)
		} else {
			root[field], _ = json.Marshal(object)
		}
	}
	raw, err := json.Marshal(root)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	var data domain.Bootstrap
	err = json.Unmarshal(raw, &data)
	return data, collections, err
}

func projectLegacyRecordHeader(iter *jsoniter.Iterator, reader *canonicalMetadataReader, keep func(string) bool) (json.RawMessage, error) {
	used := 0
	var project func(string) map[string]json.RawMessage
	project = func(parent string) map[string]json.RawMessage {
		result := map[string]json.RawMessage{}
		for iter.Error == nil {
			if reader != nil {
				reader.boundedCapture, reader.captureLeft = true, metadataSummaryMaxBytes-used
			}
			field := iter.ReadObject()
			if reader != nil {
				reader.boundedCapture = false
			}
			if field == "" {
				break
			}
			if parent == "" && field == "payload" || parent == "payload" && field == "issue" && keep("permissions") {
				raw, _ := json.Marshal(project(field))
				result[field] = raw
			} else if keep(field) && (parent != "issue" || field == "permissions") {
				if reader != nil {
					reader.boundedCapture, reader.captureLeft = true, metadataSummaryMaxBytes-used
				}
				raw := iter.SkipAndReturnBytes()
				if reader != nil {
					reader.boundedCapture = false
				}
				used += len(raw) + len(field) + 4
				if used > metadataSummaryMaxBytes {
					break
				}
				result[field] = raw
			} else {
				iter.Skip()
			}
		}
		return result
	}
	result := project("")
	if iter.Error != nil || used > metadataSummaryMaxBytes || reader != nil && reader.captureExceeded {
		return nil, ErrMetadataPageBudget
	}
	return json.Marshal(result)
}

func resourceWindowHeaders(collection string, value reflect.Value) reflect.Value {
	result := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
	for i := range value.Len() {
		item, target := value.Index(i), result.Index(i)
		for field := range item.NumField() {
			name := strings.Split(item.Type().Field(field).Tag.Get("json"), ",")[0]
			if resourceWindowHeaderField(collection, name) {
				target.Field(field).Set(item.Field(field))
			}
		}
	}
	return result
}

// ResourceWindowCursor binds a continuation to its principal, credentials,
// permission epoch, query and snapshot. A mixed replica cannot continue a page
// after either metadata or access changed.
func ResourceWindowCursor(access AccessContext, q PageRequest, revision string) (int, error) {
	q.Filter = revision + ":" + q.Filter
	raw, err := openRecordCursor(access, q)
	if err != nil || raw == "" {
		return 0, err
	}
	index, err := strconv.Atoi(raw)
	if err != nil || index < 0 {
		return 0, ErrMetadataCursor
	}
	return index, nil
}

func SealResourceWindowCursor(access AccessContext, q PageRequest, revision string, index int) (string, error) {
	q.Filter = revision + ":" + q.Filter
	return sealRecordCursor(access, q, strconv.Itoa(index))
}
