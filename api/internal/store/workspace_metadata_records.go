package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"flow/api/internal/domain"
)

const metadataCollectionsKey = "_flowCollections"

// metadataGroupEvaluations counts record group lookups; tests use it to check
// that a record sync stays linear in the number of records.
var metadataGroupEvaluations atomic.Int64

type metadataRecordKey struct{ field, key string }
type draftRevisionsKey struct{}
type loopDraftDiscardKey struct{}
type metadataRecord struct {
	data  json.RawMessage
	order int
}

type metadataUpdate struct {
	Parent string          `json:"parent"`
	Item   json.RawMessage `json:"item,omitempty"`
	Null   bool            `json:"null,omitempty"`
}

func addMetadataArrayID(seen map[string]bool, id string) bool {
	if id == "" || len(id) > 191 {
		return false
	}
	if !utf8.ValidString(id) {
		// encoding/json replaces each invalid byte with U+FFFD, which
		// can expand the key or make it collide with another ID.
		id = string([]rune(id))
	}
	if len(id) > 191 || seen[id] {
		return false
	}
	seen[id] = true
	return true
}

func splitUpdateMetadata(field string, items map[string]json.RawMessage) (map[metadataRecordKey]metadataRecord, bool) {
	records, ok, _ := splitUpdateMetadataOwned(context.Background(), nil, field, items)
	return records, ok
}

func splitUpdateMetadataOwned(ctx context.Context, owner *ResourceRead, field string, items map[string]json.RawMessage) (map[metadataRecordKey]metadataRecord, bool, error) {
	result := map[metadataRecordKey]metadataRecord{}
	for parent, raw := range items {
		var updates []json.RawMessage
		if json.Unmarshal(raw, &updates) != nil {
			return nil, false, nil
		}
		if owner != nil {
			// A parent name is stored once in the source map but appears
			// again in each wrapper and each hashed key.
			work, err := metadataStandardStringEncodingWork(ctx, parent)
			if err != nil {
				return nil, false, err
			}
			count := uint64(len(updates)) + 1
			if work > uint64(metadataWorkBytes())/count/2 {
				return nil, false, ErrMetadataWorkBudget
			}
			if err := owner.reserve(ctx, work*count*2); err != nil {
				return nil, false, err
			}
		}
		marker, err := marshalMetadataUpdate(metadataUpdate{Parent: parent, Null: bytes.Equal(raw, []byte("null"))})
		if err != nil {
			return nil, false, err
		}
		result[metadataRecordKey{field, fmt.Sprintf("%x", sha256.Sum256([]byte("parent:"+parent)))}] = metadataRecord{marker, 0}
		seen := map[string]bool{}
		for index, update := range updates {
			var identity struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(update, &identity) != nil || identity.ID == "" || seen[identity.ID] {
				return nil, false, nil
			}
			seen[identity.ID] = true
			value, err := marshalMetadataUpdate(metadataUpdate{Parent: parent, Item: update})
			if err != nil {
				return nil, false, err
			}
			result[metadataRecordKey{field, updateRecordKey(parent, identity.ID)}] = metadataRecord{value, index}
		}
	}
	return result, true, nil
}

func (s *SQLiteStore) migrateWorkspaceMetadataRecords(ctx context.Context) error {
	for key, data := range s.workspaces {
		var raw []byte
		if err := s.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", key).Scan(&raw); err != nil {
			return err
		}
		var root map[string]json.RawMessage
		if err := json.Unmarshal(raw, &root); err != nil {
			return err
		}
		if _, ok := root[metadataCollectionsKey]; !ok {
			if err := s.persistWorkspace(ctx, key, data, nil); err != nil {
				return err
			}
		}
		s.setWorkspaceLocked(key, collectionMetadata(data))
	}
	return nil
}

func (s *SQLiteStore) ensureWorkspaceMetadataRecords(ctx context.Context) error {
	blob := "BLOB"
	keyType := "VARCHAR(191)"
	if s.dialect == "mysql" {
		blob = "LONGBLOB"
		keyType = "VARBINARY(191)"
	}
	if s.dialect == "postgres" {
		blob = "BYTEA"
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS workspace_metadata_records(workspace_key VARCHAR(191) NOT NULL,field VARCHAR(191) NOT NULL,record_key `+keyType+` NOT NULL,collection_order BIGINT NOT NULL,data `+blob+` NOT NULL,PRIMARY KEY(workspace_key,field,record_key))`); err != nil {
		return err
	}
	// Incremental writers append after the highest ordinal per collection.
	// Without this index that lookup scans every row of the collection.
	index := `CREATE INDEX IF NOT EXISTS workspace_metadata_order_idx ON workspace_metadata_records(workspace_key,field,collection_order)`
	if s.dialect == "mysql" {
		index = `CREATE INDEX workspace_metadata_order_idx ON workspace_metadata_records(workspace_key,field,collection_order)`
	}
	if _, err := s.db.ExecContext(ctx, index); err != nil && !(s.dialect == "mysql" && isDuplicateIndex(err)) {
		return err
	}
	return nil
}

// Arrays of entities and dictionaries are stored per entry. The small root
// carries scalars and collection shapes so nil, empty, order and map keys survive.
func splitWorkspaceMetadata(raw []byte) (map[string]json.RawMessage, map[string]string, map[metadataRecordKey]metadataRecord, error) {
	return splitWorkspaceMetadataOwned(context.Background(), nil, raw)
}

func splitWorkspaceMetadataOwned(ctx context.Context, owner *ResourceRead, raw []byte) (map[string]json.RawMessage, map[string]string, map[metadataRecordKey]metadataRecord, error) {
	root := map[string]json.RawMessage{}
	shapes := map[string]string{}
	records := map[metadataRecordKey]metadataRecord{}
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, nil, nil, err
	}
	if value := bytes.TrimSpace(root["apiKeys"]); len(value) == 0 || bytes.Equal(value, []byte("null")) {
		root["apiKeys"] = json.RawMessage(`[]`)
	}
	for field, value := range root {
		if len(value) == 0 {
			continue
		}
		if value[0] == '[' {
			var items []json.RawMessage
			if err := json.Unmarshal(value, &items); err != nil {
				return nil, nil, nil, err
			}
			ids := make([]string, len(items))
			seen := map[string]bool{}
			valid := true
			for i, item := range items {
				var entity struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(item, &entity) != nil || entity.ID == "" || len(entity.ID) > 191 || seen[entity.ID] {
					valid = false
					break
				}
				ids[i] = entity.ID
				seen[entity.ID] = true
			}
			if !valid {
				continue
			}
			shapes[field] = "array"
			root[field] = json.RawMessage(`[]`)
			for i, item := range items {
				records[metadataRecordKey{field, ids[i]}] = metadataRecord{item, i}
			}
		} else if value[0] == '{' {
			// Workspace and viewer are scalar records, not dynamic dictionaries.
			if field == "workspace" || field == "viewer" {
				continue
			}
			var items map[string]json.RawMessage
			if err := json.Unmarshal(value, &items); err != nil {
				return nil, nil, nil, err
			}
			if field == "projectUpdates" || field == "initiativeUpdates" {
				updates, ok, err := splitUpdateMetadataOwned(ctx, owner, field, items)
				if err != nil {
					return nil, nil, nil, err
				}
				if ok {
					shapes[field] = "updates"
					root[field] = json.RawMessage(`{}`)
					for key, value := range updates {
						records[key] = value
					}
					continue
				}
			}
			valid := true
			for key := range items {
				if len(key) > 191 {
					valid = false
					break
				}
			}
			if !valid {
				continue
			}
			shapes[field] = "map"
			root[field] = json.RawMessage(`{}`)
			for key, item := range items {
				records[metadataRecordKey{field, key}] = metadataRecord{item, 0}
			}
		}
	}
	return root, shapes, records, nil
}

func writeWorkspaceMetadataRecords(ctx context.Context, tx *sqlTx, workspace string, raw, previous []byte) ([]byte, error) {
	var identities struct {
		Users []domain.User `json:"users"`
	}
	if err := json.Unmarshal(raw, &identities); err != nil {
		return nil, err
	}
	refs := newIssueReferences(domain.Bootstrap{Users: identities.Users})
	root, shapes, wanted, err := splitWorkspaceMetadata(raw)
	if err != nil {
		return nil, err
	}
	if len(previous) != 0 {
		var stored struct {
			Shapes map[string]string `json:"_flowCollections"`
		}
		if err := json.Unmarshal(previous, &stored); err != nil {
			return nil, err
		}
		for name, shape := range stored.Shapes {
			keepEmptyMetadataArray(name, shape, root, shapes)
		}
	}
	if rawProjects := bytes.TrimSpace(root["projects"]); shapes["projects"] != "array" && len(rawProjects) != 0 && !bytes.Equal(rawProjects, []byte("null")) {
		if err := tx.checkProjectWriter(ctx, workspace); err != nil {
			return nil, err
		}
	}
	if err := syncMetadataRecordSet(ctx, tx, workspace, refs, shapes, wanted, nil); err != nil {
		return nil, err
	}
	root[metadataCollectionsKey], err = json.Marshal(shapes)
	if err != nil {
		return nil, err
	}
	return json.Marshal(root)
}

// syncMetadataRecordSet makes the stored records of fields (every field when
// fields is nil) equal wanted, rewriting only rows whose order or data changed.
func syncMetadataRecordSet(ctx context.Context, tx *sqlTx, workspace string, refs issueReferences, shapes map[string]string, wanted map[metadataRecordKey]metadataRecord, fields []string) error {
	return syncMetadataRecords(ctx, tx, workspace, refs, shapes, wanted, fields, nil)
}

// syncMetadataRecords is syncMetadataRecordSet with an optional in-memory copy
// of the stored records (known). With it only keys and orders are read from
// the database: stored payloads are taken from known, and fetched only for
// rows known does not have.
func syncMetadataRecords(ctx context.Context, tx *sqlTx, workspace string, refs issueReferences, shapes map[string]string, wanted map[metadataRecordKey]metadataRecord, fields []string, known map[metadataRecordKey]metadataRecord) error {
	// Stored rows come back under their stored keys: compare ours under those.
	wanted, known = storedMetadataRecordMap(tx.dialect, wanted), storedMetadataRecordMap(tx.dialect, known)
	if budget := legacyMetadataDeltaBudget(ctx); budget != nil {
		return budget.syncRecords(ctx, tx, workspace, refs, shapes, wanted, fields, known)
	}
	previous := map[metadataRecordKey]metadataRecord{}
	columns := `field,record_key,collection_order,data`
	if known != nil {
		columns = `field,record_key,collection_order`
	}
	query, args := `SELECT `+columns+` FROM workspace_metadata_records WHERE workspace_key=?`, []any{workspace}
	if fields != nil {
		if len(fields) == 0 {
			return nil
		}
		clause, fieldArgs := bindList("field", fields)
		query += ` AND ` + clause
		args = append(args, fieldArgs...)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	missing := []metadataRecordKey{}
	for rows.Next() {
		var key metadataRecordKey
		var value metadataRecord
		if known != nil {
			err = rows.Scan(&key.field, &key.key, &value.order)
			if stored, ok := known[key]; ok {
				value.data = stored.data
			} else {
				missing = append(missing, key)
			}
		} else {
			err = rows.Scan(&key.field, &key.key, &value.order, &value.data)
		}
		if err != nil {
			rows.Close()
			return err
		}
		previous[key] = value
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, key := range missing {
		value := previous[key]
		if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, workspace, key.field, key.key).Scan(&value.data); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConcurrentWrite
			}
			return err
		}
		previous[key] = value
	}
	return applyMetadataRecords(ctx, tx, workspace, refs, shapes, wanted, previous, known)
}

// metadataRecordGroup names the ordered collection a record belongs to: the
// field of an entity list, or field:parent for one project's or initiative's
// updates. Map entries and update parent markers have no order group.
func metadataRecordGroup(shapes map[string]string, key metadataRecordKey, data []byte) string {
	metadataGroupEvaluations.Add(1)
	switch shapes[key.field] {
	case "array":
		return key.field
	case "updates":
		if parent, item := metadataUpdateParent(data); item {
			return key.field + ":" + parent
		}
	}
	return ""
}

// metadataUpdateParent reads the parent of an update record and whether it
// holds an item (rather than being the parent's marker). Records are written
// by json.Marshal(metadataUpdate), so the parent is the first member and the
// item, when present, the second: both are read from the prefix without
// decoding the update itself. Anything else falls back to a full decode.
func metadataUpdateParent(data []byte) (string, bool) {
	const prefix = `{"parent":"`
	if rest, ok := bytes.CutPrefix(data, []byte(prefix)); ok {
		// Parents with escaped characters take the decode below.
		if end := bytes.IndexAny(rest, "\"\\"); end >= 0 && rest[end] == '"' {
			parent, tail := string(rest[:end]), rest[end+1:]
			if bytes.HasPrefix(tail, []byte(`,"item":`)) {
				return parent, true
			}
			if bytes.HasPrefix(tail, []byte(`}`)) || bytes.HasPrefix(tail, []byte(`,"null":`)) {
				return parent, false
			}
		}
	}
	var update metadataUpdate
	if json.Unmarshal(data, &update) != nil {
		return "", false
	}
	return update.Parent, len(update.Item) > 0
}

// applyMetadataRecords writes wanted over previous (the stored rows of the
// same records): it assigns collection orders that keep stored positions,
// upserts rows whose order or data changed and deletes rows wanted lacks.
// Each record's group is computed once, so the cost is linear in the number
// of records.
//
// With known (the writer's copy of the records, rebased by rebaseMetadata),
// wanted is a change from known rather than the whole truth: a stored row the
// copy does not know was added by another write and is kept, a known record
// no longer stored was deleted by one and is not written again, and a record
// whose data the writer did not change gets only its new position.
func applyMetadataRecords(ctx context.Context, tx *sqlTx, workspace string, refs issueReferences, shapes map[string]string, wanted, previous, known map[metadataRecordKey]metadataRecord) error {
	budget := legacyMetadataDeltaBudget(ctx)
	// JSON persistence strips NUL from IDs, so a reload or rebase can use
	// a stripped preimage for a row with a native SQL key. Mark the row for
	// deletion only when the stripped ID was dropped, the physical candidate
	// is unique, and its stored bytes still match the preimage.
	var physicalKeys map[metadataRecordKey][]metadataRecordKey
	for key := range previous {
		if known == nil || strings.IndexByte(key.key, 0) < 0 {
			continue
		}
		clean := metadataRecordKey{key.field, StripNUL(key.key)}
		if _, retained := wanted[clean]; retained {
			continue
		}
		if physicalKeys == nil {
			physicalKeys = make(map[metadataRecordKey][]metadataRecordKey)
		}
		physicalKeys[clean] = append(physicalKeys[clean], key)
	}
	for clean, keys := range physicalKeys {
		if len(keys) != 1 {
			continue
		}
		key := keys[0]
		preimage, found := known[clean]
		_, physicalKnown := known[key]
		_, cleanStored := previous[clean]
		if found && !physicalKnown && !cleanStored && bytes.Equal(previous[key].data, preimage.data) {
			known[key] = preimage
		}
	}
	groups := map[string][]metadataRecordKey{}
	for key, value := range wanted {
		if name := metadataRecordGroup(shapes, key, value.data); name != "" {
			groups[name] = append(groups[name], key)
		}
	}
	// When clearing a list, check deletions already absent from the row scan.
	// Rows still present are checked by deleteMetadataParentRow.
	rootOnly, _ := ctx.Value(largeRowRootOnlyFieldsKey{}).(map[string]bool)
	revisions, _ := ctx.Value(draftRevisionsKey{}).(map[string]string)
	discard := ctx.Value(loopDraftDiscardKey{})
	for key := range known {
		if !(metadataDeleteRequiresRow(key.field) || key.field == "drafts" && revisions != nil || discard == key) || rootOnly[key.field] || shapes[key.field] != "array" || len(groups[key.field]) != 0 {
			continue
		}
		if _, present := previous[key]; !present && len(physicalKeys[key]) == 0 {
			return &metadataConflictError{keys: []metadataRecordKey{key}}
		}
	}
	positions := make(map[string]map[string]int, len(groups))
	for name := range groups {
		positions[name] = map[string]int{}
	}
	if len(groups) > 0 {
		for key, value := range previous {
			kind := shapes[key.field]
			if kind != "array" && kind != "updates" {
				continue
			}
			if kind == "array" {
				if group, ok := positions[key.field]; ok {
					group[key.key] = value.order
				}
				continue
			}
			if group, ok := positions[metadataRecordGroup(shapes, key, value.data)]; ok {
				group[key.key] = value.order
			}
		}
	}
	for name, keys := range groups {
		items := make([]domain.Issue, 0, len(keys))
		for _, key := range keys {
			items = append(items, domain.Issue{ID: key.key, Number: wanted[key].order})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Number < items[j].Number })
		order := issueCollectionOrder(items, positions[name])
		for _, key := range keys {
			value := wanted[key]
			value.order = order[key.key]
			wanted[key] = value
		}
	}
	for key, value := range wanted {
		old, exists := previous[key]
		if exists && tx.deltaInserts[key] {
			return ErrConcurrentWrite
		}
		delete(previous, key)
		if known != nil && !exists {
			if _, wasKnown := known[key]; wasKnown {
				continue
			}
		}
		equal := false
		if exists {
			if budget == nil {
				equal = storedRecordEqual(tx, refs, key.field, old.data, value.data)
			} else {
				scratch := &ResourceRead{store: budget.owner.store}
				var err error
				equal, err = compareLegacyDeltaRecord(ctx, scratch, tx, refs, key.field, old.data, value.data)
				scratch.Close()
				if err != nil {
					return err
				}
			}
		}
		if equal {
			if old.order == value.order {
				continue
			}
			if known != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET collection_order=? WHERE workspace_key=? AND field=? AND record_key=?`, value.order, workspace, key.field, key.key); err != nil {
					return err
				}
				tx.metadataWritten = true
				continue
			}
		}
		var err error
		if budget != nil {
			err = writeOwnedMetadataRecordRow(ctx, budget.owner.store, tx, workspace, key, value, old.data)
		} else {
			err = writeMetadataRecordRow(ctx, tx, workspace, key, value, old.data)
		}
		if err != nil {
			return err
		}
	}
	for key := range previous {
		if known != nil {
			if _, wasKnown := known[key]; !wasKnown {
				continue
			}
		}
		if err := deleteMetadataRecordRow(ctx, tx, workspace, key); err != nil {
			return err
		}
	}
	return nil
}

func compareLegacyDeltaRecord(ctx context.Context, owner *ResourceRead, tx *sqlTx, refs issueReferences, field string, old, raw []byte) (bool, error) {
	if owner == nil {
		return storedRecordEqual(tx, refs, field, old, raw), nil
	}
	if err := reserveLegacyDisplayComparison(ctx, owner, field, old, raw); err != nil {
		return false, err
	}
	return storedRecordEqualOwned(ctx, owner, tx, refs, field, old, raw)
}

func reserveLegacyDisplayComparison(ctx context.Context, owner *ResourceRead, field string, old, raw []byte) error {
	if len(old) == 0 || bytes.Equal(old, raw) {
		return nil
	}
	copies := uint64(3)
	if updateMetadataField(field) {
		copies = 6
	}
	for _, value := range [][]byte{old, raw} {
		work, err := metadataOffloadAssemblyWork(ctx, value, copies)
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, work); err != nil {
			return err
		}
	}
	return nil
}

// writeMetadataRecordRow upserts one metadata record and its derived rows
// (API key lookup, application mentions, customer filters, search index).
// previous is the stored payload, when the record existed.
func writeMetadataRecordRow(ctx context.Context, tx *sqlTx, workspace string, key metadataRecordKey, value metadataRecord, previous []byte) error {
	if key.field == "documents" {
		if err := checkDocumentBodyReplacement(ctx, tx, workspace, key.key); err != nil {
			return err
		}
	}
	// Metadata JSON is parsed in SQL (search, API keys, access), where
	// PostgreSQL refuses \u0000: names, titles and bodies lose NUL.
	value.data = StripJSONNUL(value.data)
	tx.metadataWritten = true
	stored, err := offloadRecord(ctx, tx, workspace, key.field, value.data)
	if err != nil {
		return err
	}
	if key.field == "projects" {
		if err := tx.checkProjectWriter(ctx, workspace); err != nil {
			return err
		}
	}
	const insert = `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`
	query := insert + ` ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET collection_order=excluded.collection_order,data=excluded.data`
	if tx.deltaInserts[key] {
		query = insert
	}
	if _, err := tx.ExecContext(ctx, query, workspace, key.field, key.key, value.order, stored); err != nil {
		if tx.deltaInserts[key] {
			return tx.metadataInsertError(err)
		}
		return err
	}
	if key.field == "labels" {
		// Check under the directory row lock. An older replica cannot
		// reinsert a label after its deletion transaction commits.
		if err := rejectDeletedIssueLabelIDs(ctx, tx, workspace, []string{key.key}); err != nil {
			return err
		}
	}
	if key.field == "apiKeys" {
		if err := upsertAPIKeyLookup(ctx, tx, workspace, key.key, apiKeyLookupHashFromRecord(value.data)); err != nil {
			return err
		}
	}
	if key.field == "projects" {
		if err := syncNewCommentMentions(ctx, tx, workspace, key.key, value.data, previous); err != nil {
			return err
		}
	}
	// A comment on a project update starts the mentioned agents' sessions on
	// the project, like a project comment (the reference app answers in the update's
	// thread).
	if key.field == "projectUpdates" {
		if err := syncProjectUpdateMentions(ctx, tx, workspace, key.key, value.data, previous); err != nil {
			return err
		}
	}
	if err := writeCustomerFilterRecord(ctx, tx, workspace, key.field, key.key, value.data); err != nil {
		return err
	}
	if err := writeReleaseIssueRecords(ctx, tx, workspace, key.field, key.key, value.data); err != nil {
		return err
	}
	return syncMetadataSearchDocument(ctx, tx, workspace, key.field, key.key, value.data)
}

func (tx *sqlTx) metadataInsertError(err error) error {
	switch DatabaseErrorCode(err) {
	case "mysql_1062", "postgres_23505", "sqlite_1555", "sqlite_2067":
		err = errors.Join(ErrConcurrentWrite, err)
	}
	if tx.writeErr == nil {
		tx.writeErr = err
	}
	return err
}

func writeOwnedMetadataRecordRow(ctx context.Context, s *SQLiteStore, tx *sqlTx, workspace string, key metadataRecordKey, value metadataRecord, previous []byte) error {
	if s.metadataResidency == nil || tx.database == nil || tx.database.content == nil || !offloadFields[key.field] {
		return writeMetadataRecordRow(ctx, tx, workspace, key, value, previous)
	}
	return largeRowPhase(ctx, s, func(scratch *ResourceRead) error {
		if err := reserveOffloadRecordWork(ctx, scratch, key.field, value.data); err != nil {
			return err
		}
		return writeMetadataRecordRow(ctx, tx, workspace, key, value, previous)
	})
}

// syncProjectUpdateMentions starts the mention sessions of the comments a
// project update row gained. A row normally holds one update
// (metadataUpdate). When a project's updates repeat an ID the field is stored
// per project instead: the row, keyed by the project, holds its update list,
// and each update is compared with the same occurrence of its ID before.
func syncProjectUpdateMentions(ctx context.Context, tx *sqlTx, workspace, key string, data, previous []byte) error {
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		var items, before []json.RawMessage
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		if trimmed := bytes.TrimSpace(previous); len(trimmed) > 0 && trimmed[0] == '[' {
			if err := json.Unmarshal(previous, &before); err != nil {
				return err
			}
		}
		identity := func(raw json.RawMessage) string {
			var item struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &item)
			return item.ID
		}
		seen := map[string]int{}
		for _, item := range items {
			id := identity(item)
			occurrence := seen[id]
			seen[id]++
			var prior json.RawMessage
			for _, candidate := range before {
				if identity(candidate) != id {
					continue
				}
				if occurrence == 0 {
					prior = candidate
					break
				}
				occurrence--
			}
			if err := syncNewCommentMentions(ctx, tx, workspace, key, item, prior); err != nil {
				return err
			}
		}
		return nil
	}
	var next, prior metadataUpdate
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	if len(previous) > 0 {
		if err := json.Unmarshal(previous, &prior); err != nil {
			return err
		}
	}
	if next.Parent != "" && len(next.Item) > 0 {
		return syncNewCommentMentions(ctx, tx, workspace, next.Parent, next.Item, prior.Item)
	}
	return nil
}

// syncNewCommentMentions starts application mention sessions for the
// comments a record (a project, a project update) gained since previous.
func syncNewCommentMentions(ctx context.Context, tx *sqlTx, workspace, resource string, data, previous []byte) error {
	var next, prior struct {
		Comments []domain.Comment `json:"comments"`
	}
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	if len(previous) > 0 {
		if err := json.Unmarshal(previous, &prior); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, comment := range prior.Comments {
		seen[comment.ID] = true
	}
	for _, comment := range next.Comments {
		if seen[comment.ID] {
			continue
		}
		raw, err := json.Marshal(comment)
		if err != nil {
			return err
		}
		if err := syncApplicationMentions(ctx, tx, workspace, resource, raw); err != nil {
			return err
		}
	}
	return nil
}

func metadataDeleteRequiresRow(field string) bool {
	switch field {
	case "projects", "initiatives", "releases", "releasePipelines":
		return true
	}
	return false
}

func WithDraftRevisions(ctx context.Context, revisions map[string]string) context.Context {
	return context.WithValue(ctx, draftRevisionsKey{}, revisions)
}

func WithLoopDraftDiscard(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, loopDraftDiscardKey{}, metadataRecordKey{"loops", id})
}

func (tx *sqlTx) deleteMetadataParentRow(ctx context.Context, workspace string, key metadataRecordKey) error {
	if key.field == "projects" {
		if err := tx.checkProjectWriter(ctx, workspace); err != nil {
			return err
		}
	}
	tx.metadataWritten = true
	query, args := `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, []any{workspace, key.field, key.key}
	revisions, _ := ctx.Value(draftRevisionsKey{}).(map[string]string)
	guarded := key.field == "drafts" && revisions != nil
	if guarded {
		query += " AND " + (&SQLiteStore{dialect: tx.dialect}).jsonText("data", "updatedAt") + "=?"
		args = append(args, revisions[key.key])
	} else if ctx.Value(loopDraftDiscardKey{}) == key {
		query += " AND " + (&SQLiteStore{dialect: tx.dialect}).jsonText("data", "status") + "='draft'"
		guarded = true
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if guarded || metadataDeleteRequiresRow(key.field) {
		// Only the transaction that removed the resource may publish
		// its deletion and the corresponding trash entry.
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return &metadataConflictError{keys: []metadataRecordKey{key}}
		}
	}
	return nil
}

func deleteMetadataRecordRow(ctx context.Context, tx *sqlTx, workspace string, key metadataRecordKey) error {
	if err := tx.deleteMetadataParentRow(ctx, workspace, key); err != nil {
		return err
	}
	if key.field == "apiKeys" {
		if err := deleteAPIKeyLookup(ctx, tx, workspace, key.key); err != nil {
			return err
		}
	}
	if err := writeCustomerFilterRecord(ctx, tx, workspace, key.field, key.key, nil); err != nil {
		return err
	}
	if err := writeReleaseIssueRecords(ctx, tx, workspace, key.field, key.key, nil); err != nil {
		return err
	}
	return syncMetadataSearchDocument(ctx, tx, workspace, key.field, key.key, nil)
}

type metadataReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func metadataReadOptions(dialect string) *sql.TxOptions {
	isolation := sql.LevelRepeatableRead
	if dialect == "sqlite" {
		isolation = sql.LevelSerializable
	}
	return &sql.TxOptions{ReadOnly: true, Isolation: isolation}
}

func (s *SQLiteStore) expandWorkspaceMetadata(ctx context.Context, workspace string, raw []byte, readers ...metadataReader) ([]byte, error) {
	var reader metadataReader = s.db
	if len(readers) > 0 {
		reader = readers[0]
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	manifest, ok := root[metadataCollectionsKey]
	if !ok {
		return raw, nil
	}
	var shapes map[string]string
	if err := json.Unmarshal(manifest, &shapes); err != nil {
		return nil, err
	}
	arrays := map[string][]json.RawMessage{}
	objects := map[string]map[string]json.RawMessage{}
	updates := map[string]map[string][]json.RawMessage{}
	for field, shape := range shapes {
		switch shape {
		case "array":
			arrays[field] = []json.RawMessage{}
		case "map":
			objects[field] = map[string]json.RawMessage{}
		case "updates":
			updates[field] = map[string][]json.RawMessage{}
		default:
			return nil, fmt.Errorf("unknown workspace collection shape %q", shape)
		}
	}
	rows, err := reader.QueryContext(ctx, `SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? ORDER BY field,collection_order,record_key`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var field, key string
		var value json.RawMessage
		if err := rows.Scan(&field, &key, &value); err != nil {
			return nil, err
		}
		if shapes[field] == "array" {
			arrays[field] = append(arrays[field], value)
		} else if shapes[field] == "map" {
			objects[field][key] = value
		} else if shapes[field] == "updates" {
			var update metadataUpdate
			if err := json.Unmarshal(value, &update); err != nil {
				return nil, err
			}
			if len(update.Item) > 0 {
				updates[field][update.Parent] = append(updates[field][update.Parent], update.Item)
			} else if _, ok := updates[field][update.Parent]; !ok {
				if update.Null {
					updates[field][update.Parent] = nil
				} else {
					updates[field][update.Parent] = []json.RawMessage{}
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for field, items := range arrays {
		root[field], err = json.Marshal(items)
		if err != nil {
			return nil, err
		}
	}
	for field, items := range objects {
		root[field], err = json.Marshal(items)
		if err != nil {
			return nil, err
		}
	}
	for field, items := range updates {
		root[field], err = json.Marshal(items)
		if err != nil {
			return nil, err
		}
	}
	delete(root, metadataCollectionsKey)
	return json.Marshal(root)
}

// storedMetadataRecordMap keys records as PostgreSQL stores them: without
// NUL (see storedMetadataRecordKeys), so a record known or wanted under an ID
// with NUL is matched with, replaced over or deleted as its stored row rather
// than mistaken for another write's row. A key that only differs by NUL from
// another one shares its stored row; the later record wins, as its write
// would. The map is returned as it is when no key changes.
func storedMetadataRecordMap(dialect string, records map[metadataRecordKey]metadataRecord) map[metadataRecordKey]metadataRecord {
	if dialect != "postgres" || records == nil {
		return records
	}
	changed := false
	for key := range records {
		if strings.IndexByte(key.key, 0) >= 0 {
			changed = true
			break
		}
	}
	if !changed {
		return records
	}
	stored := make(map[metadataRecordKey]metadataRecord, len(records))
	for key, value := range records {
		stored[metadataRecordKey{key.field, StripNUL(key.key)}] = value
	}
	return stored
}

// Full writers know the stable ID even between deleting and inserting a renamed root.
type projectWriteRoot struct{ key, id string }
type projectWriteRootKey struct{}

func validProjectWorkspace(id string) bool {
	return id != "" && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

func (tx *sqlTx) checkProjectWriter(ctx context.Context, workspace string) (err error) {
	if tx.writeErr != nil {
		return tx.writeErr
	}
	defer func() {
		if err != nil && tx.writeErr == nil {
			tx.writeErr = err
		}
	}()
	root, named := ctx.Value(projectWriteRootKey{}).(projectWriteRoot)
	named = named && root.key == workspace
	if prior := tx.projectRoot; prior != nil && prior.key == workspace && (!named || prior.id == root.id) {
		return nil
	}
	if !validProjectWorkspace(workspace) {
		return ErrMetadataRecordQuery
	}
	if !named {
		err = tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?", workspace).Scan(&root.key, &root.id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConcurrentWrite
		}
		if err != nil {
			return err
		}
		if root.key != workspace {
			return ErrConcurrentWrite
		}
	}
	if !validProjectWorkspace(root.id) {
		return ErrMetadataRecordQuery
	}
	tx.projectRoot = &root
	return nil
}
