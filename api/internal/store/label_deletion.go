package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/sync/semaphore"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) acquireLabelDeletion(ctx context.Context, group bool) (func(), error) {
	// Keep the queue outside the connection pool. Group deletes and the
	// legacy workspace writer retain exclusive admission.
	s.db.labelDeleteOnce.Do(func() {
		limit := 1
		if s.dialect == "mysql" {
			limit = max(1, min(4, s.db.Stats().MaxOpenConnections/4))
		}
		s.db.labelDeleteLimit = int64(limit)
		s.db.labelDeleteSlots = semaphore.NewWeighted(int64(limit))
		s.db.labelDeleteMetadata = semaphore.NewWeighted(1)
	})
	weight := s.db.labelDeleteLimit
	if s.metadataResidency != nil && !group {
		weight = 1
	}
	if err := s.db.labelDeleteSlots.Acquire(ctx, weight); err != nil {
		return nil, PreWriteDatabaseError(err)
	}
	release := func() { s.db.labelDeleteSlots.Release(weight) }
	if err := ctx.Err(); err != nil {
		release()
		return nil, PreWriteDatabaseError(err)
	}
	return release, nil
}

// MutateLabelDeletion removes a label or group from the directory and queues
// issue cleanup. Other metadata references are removed in the request.
func (s *SQLiteStore) MutateLabelDeletion(ctx context.Context, workspace, eventType, id string, group bool, mutate func(*domain.Bootstrap) error) error {
	if s.metadataResidency != nil {
		return s.mutateBoundedLabelDeletion(ctx, workspace, eventType, id, group, mutate)
	}
	var event domain.DomainEvent
	apply := func(ctx context.Context) error {
		// The transaction starts before the store lock (lockWorkspaceWritesTx):
		// a read snapshot holding SQLite's connection may wait for the lock.
		tx, err := s.lockWorkspaceWritesTx(ctx)
		if err != nil {
			return err
		}
		defer s.unlockWorkspaceWrites()
		defer tx.Rollback()
		if workspace == "" {
			workspace = s.lastWorkspaceKey
		}
		current, ok := s.workspaces[workspace]
		if !ok {
			return sql.ErrNoRows
		}
		var changes map[string]map[string]json.RawMessage
		var job *PostCommitJob
		event, changes, job, err = s.labelDeletionWrite(ctx, tx, workspace, eventType, id, group, mutate, nil, nil)
		if err != nil {
			return err
		}
		if err := insertLabelDeletionEvent(ctx, tx, event, workspace, current.Workspace.ID, job); err != nil {
			return err
		}
		// Construct replacement slices before commit without copying unrelated bodies.
		next, err := applyLabelMetadataChanges(current, changes)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.setWorkspaceLocked(workspace, next)
		return nil
	}
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		release, err := s.acquireLabelDeletion(ctx, group)
		if err != nil {
			return err
		}
		defer release()
		return s.workspaceMutationAttempt(ctx, workspace, apply)
	}, nil)
	if err != nil {
		return err
	}
	s.dropMetadataCache(ctx, workspace)
	s.publishLabelDeletion(ctx, workspace, event)
	return nil
}

// labelDeletionWrite returns the deletion event, metadata changes and optional
// issue cascade. It never reads the issue indexes.
func (s *SQLiteStore) labelDeletionWrite(ctx context.Context, tx *sqlTx, workspace, eventType, id string, group bool, mutate func(*domain.Bootstrap) error, work *ResourceRead, beforeMetadata func() error) (_ domain.DomainEvent, _ map[string]map[string]json.RawMessage, _ *PostCommitJob, err error) {
	var event domain.DomainEvent
	reserve := func(cost uint64) error {
		if work == nil {
			return nil
		}
		return work.reserve(ctx, cost)
	}
	lock := fenceLock(tx, true)
	field := "labels"
	if group {
		field = "labelGroups"
	}
	row, err := readLabelCascadeRow(ctx, tx, workspace, metadataRecordKey{field, id}, lock, work)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if validationErr := mutate(&domain.Bootstrap{}); validationErr != nil {
				return event, nil, nil, validationErr
			}
		}
		return event, nil, nil, err
	}
	base := domain.Bootstrap{}
	if err := appendLabelProjection(&base, field, row.data); err != nil {
		return event, nil, nil, err
	}
	if group {
		if err := visitLabelReferenceRecords(ctx, tx, workspace, []string{"labels"}, []string{id}, func(_ metadataRecordKey, row metadataRecord, _ func([]byte)) error {
			var label domain.IssueLabel
			if err := json.Unmarshal(row.data, &label); err != nil {
				return err
			}
			if label.GroupID == id {
				if err := reserve(4*uint64(len(row.data)) + 512); err != nil {
					return err
				}
				base.Labels = append(base.Labels, label)
			}
			return nil
		}, work); err != nil {
			return event, nil, nil, err
		}
	}
	validate := cloneBootstrap(base)
	if err := mutate(&validate); err != nil {
		return event, nil, nil, err
	}
	ids := make([]string, 0, len(base.Labels))
	issueLabels := false
	for _, label := range base.Labels {
		ids = append(ids, label.ID)
		issueLabels = issueLabels || label.ResourceType != "project"
	}
	changes := map[string]map[string]json.RawMessage{}
	remember := func(field, key string, value json.RawMessage) {
		if changes[field] == nil {
			changes[field] = map[string]json.RawMessage{}
		}
		changes[field][key] = value
	}
	// The target rows are already locked. Stage their removal before taking
	// the shared metadata admission for the reference scan and publication.
	for _, labelID := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key=?`, workspace, labelID); err != nil {
			return event, nil, nil, err
		}
		remember("labels", labelID, nil)
	}
	if group {
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='labelGroups' AND record_key=?`, workspace, id); err != nil {
			return event, nil, nil, err
		}
		remember("labelGroups", id, nil)
	}
	var job *PostCommitJob
	if issueLabels {
		if err := tombstoneIssueLabels(ctx, tx, workspace, ids); err != nil {
			return event, nil, nil, err
		}
		tx.queueCacheRevision(workspace, cacheKindIssueLabelVisibility)
		job = &PostCommitJob{Kind: PostCommitCascadeIssueLabels, IDs: ids}
	}
	if beforeMetadata != nil {
		if err := beforeMetadata(); err != nil {
			return event, nil, nil, err
		}
	}
	// Metadata remains row-backed. SQL rejects unrelated rows before decoding;
	// the existing cascade validates any literal match in free-form content.
	referenceIDs := append([]string{}, ids...)
	if group {
		referenceIDs = append(referenceIDs, id)
	}
	var removed map[string]bool
	fields := []string{"projects", "initiatives", "issueTemplates", "projectTemplates", "triageRoutingRules", "savedViews", "favorites", "subscriptions", "workflowDefinitions", "loops"}
	if err := visitLabelReferenceRecords(ctx, tx, workspace, fields, referenceIDs, func(key metadataRecordKey, row metadataRecord, queue func([]byte)) error {
		next := cloneBootstrap(base)
		if key.field == "projects" && work != nil {
			if err := tx.checkProjectWriter(ctx, workspace); err != nil {
				return err
			}
		}
		if err := appendLabelProjection(&next, key.field, row.data); err != nil {
			return err
		}
		before := row.data
		automation := slices.Contains(labelAutomationFields, key.field)
		if automation {
			var err error
			before, err = labelProjectionRecord(next, key.field)
			if err != nil {
				return err
			}
		}
		if err := mutate(&next); err != nil {
			return err
		}
		var updated json.RawMessage
		var err error
		if key.field == "projects" || key.field == "initiatives" {
			if removed == nil {
				if err := reserve(128 + 64*uint64(len(ids))); err != nil {
					return err
				}
				removed = make(map[string]bool, len(ids))
				for _, label := range ids {
					removed[label] = true
				}
			}
			if key.field == "initiatives" {
				if len(next.Initiatives) != 1 || next.Initiatives[0].ID != key.key {
					return ErrMetadataRecordQuery
				}
				updated, err = spliceRemovedLabelIDs(ctx, work, before, next.Initiatives[0].LabelIDs, removed)
			} else {
				updated, err = projectLabelRemoval(ctx, work, key.key, before, next.Projects, removed)
			}
			if key.field == "projects" && work == nil && err == nil && !bytes.Equal(updated, before) {
				err = tx.checkProjectWriter(ctx, workspace)
			}
		} else {
			updated, err = labelProjectionRecord(next, key.field)
		}
		if err != nil || bytes.Equal(updated, before) {
			return err
		}
		if err := reserve(4*uint64(len(updated)) + uint64(len(key.key)) + 512); err != nil {
			return err
		}
		if len(updated) == 0 {
			_, err = tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, workspace, key.field, key.key)
		} else {
			if key.field != "projects" && key.field != "initiatives" {
				updated = StripJSONNUL(updated)
			}
			if automation {
				err = writeMetadataRecordRow(ctx, tx, workspace, key, metadataRecord{order: row.order, data: updated}, row.data)
			} else if queue != nil {
				queue(updated)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, []byte(updated), workspace, key.field, key.key)
			}
		}
		if err == nil {
			remember(key.field, key.key, updated)
		}
		return err
	}, work); err != nil {
		return event, nil, nil, err
	}
	event, err = labelDeletionEvent(eventType, id, ids, base, issueLabels)
	return event, changes, job, err
}

func labelReferenceText(dialect string) string {
	switch dialect {
	case "mysql":
		return "CAST(data AS CHAR)"
	case "postgres":
		return "flow_utf8(data)"
	default:
		return "CAST(data AS TEXT)"
	}
}

type labelReferenceVisitor func(metadataRecordKey, metadataRecord, func([]byte)) error

// Visit candidate rows in bounded pages. A row can name several of the
// labels, so visit it once and let the callback check its actual references.
func visitLabelReferenceRecords(ctx context.Context, tx *sqlTx, workspace string, fields, ids []string, visit labelReferenceVisitor, work *ResourceRead) error {
	var indexed, canonical []string
	for _, field := range fields {
		if work != nil && work.store.metadataResidency.requireCoverage && (field == "projects" || field == "initiatives") {
			complete, err := labelCatalogCollectionComplete(ctx, work.store, tx, workspace, field)
			if err != nil {
				return err
			}
			if complete {
				indexed = append(indexed, field)
				continue
			}
		}
		canonical = append(canonical, field)
	}
	if tx.dialect == "postgres" && len(indexed) > 0 && len(canonical) > 0 {
		return visitPostgresLabelReferences(ctx, tx, workspace, ids, visit, work, labelReferenceSource{indexed, true}, labelReferenceSource{canonical, false})
	}
	if err := visitLabelReferenceCandidates(ctx, tx, workspace, indexed, ids, true, visit, work); err != nil {
		return err
	}
	return visitLabelReferenceCandidates(ctx, tx, workspace, canonical, ids, false, visit, work)
}

func labelReferenceMatch(dialect string, part []string, indexed bool) (string, string, []any) {
	table, matches := "workspace_metadata_records", labelReferenceText(dialect)+` LIKE ? ESCAPE '!'`
	patterns := make([]any, len(part))
	if indexed {
		// The catalog can match a key more than once. A page ending
		// inside that key can skip the remaining matches on the next
		// page because visit has already processed the complete record.
		table = "metadata_catalog_relations"
		matches = "relation='labelIds' AND value_hash=?"
		if len(part) > 1 {
			matches = "relation='labelIds' AND value_hash IN (" + strings.Repeat("?,", len(part)-1) + "?)"
		}
		for i, id := range part {
			patterns[i] = metadataFingerprint([]byte(id))
		}
	} else {
		for i, id := range part {
			patterns[i] = labelReferencePattern(id)
		}
		if len(part) > 1 {
			matches = "(" + matches + strings.Repeat(" OR "+matches, len(part)-1) + ")"
		}
	}
	return table, matches, patterns
}

func visitLabelReferenceCandidates(ctx context.Context, tx *sqlTx, workspace string, fields, ids []string, indexed bool, visit labelReferenceVisitor, work *ResourceRead) error {
	if len(fields) == 0 || len(ids) == 0 {
		return nil
	}
	if tx.dialect == "postgres" {
		return visitPostgresLabelReferences(ctx, tx, workspace, ids, visit, work, labelReferenceSource{fields, indexed})
	}
	clause, fieldArgs := bindList("field", fields)
	const pageSize = 100
	const cursor = "(field>? OR (field=? AND record_key>?))"
	// A group can refer to the same project through multiple children.
	// Deduplicate candidate keys before locking each page.
	columns, batchSize := "field,record_key,collection_order,data", 1
	if work != nil {
		columns, batchSize = "field,record_key", MetadataRecordBatchMaxKeys
	}
	seen := map[metadataRecordKey]bool{}
	lock := fenceLock(tx, true)
	for part := range slices.Chunk(ids, batchSize) {
		table, matches, patterns := labelReferenceMatch(tx.dialect, part, indexed)
		query := `SELECT ` + columns + ` FROM ` + table + ` WHERE workspace_key=? AND ` + clause +
			` AND ` + cursor + ` AND ` + matches + ` ORDER BY field,record_key LIMIT 100`
		if work == nil {
			query += lock
		}
		last := metadataRecordKey{}
		for {
			args := append([]any{workspace}, fieldArgs...)
			args = append(args, last.field, last.field, last.key)
			batch, err := readLabelReferencePage(ctx, tx, query, append(args, patterns...), work != nil)
			if err != nil {
				return deleteLockError(err)
			}
			if len(batch) == 0 {
				break
			}
			last = batch[len(batch)-1].key
			var keys []RecordKey
			for _, item := range batch {
				key := item.key
				if seen[key] {
					continue
				}
				seen[key] = true
				if work == nil {
					if err := visit(key, item.row, nil); err != nil {
						return err
					}
					continue
				}
				if err := work.reserve(ctx, uint64(len(key.key))+128); err != nil {
					return err
				}
				if ctx.Value(labelPointReadsKey{}) == true || len(batch) == 1 {
					err := func() error {
						scratch := &ResourceRead{store: work.store}
						defer scratch.Close()
						row, err := readLabelCascadeRow(ctx, tx, workspace, key, lock, scratch)
						if errors.Is(err, sql.ErrNoRows) {
							return ErrConcurrentWrite
						}
						if err != nil {
							return deleteLockError(err)
						}
						return visit(key, row, nil)
					}()
					if err != nil {
						return err
					}
					continue
				}
				keys = append(keys, RecordKey{key.field, key.key})
			}
			if len(keys) > 0 {
				if err := (labelReferenceBatch{}).lockAndVisit(ctx, tx, workspace, keys, visit, work, lock, "", nil); err != nil {
					return deleteLockError(err)
				}
			}
			if len(batch) < pageSize {
				break
			}
		}
		// The next chunk restarts the cursor. Only a nonempty chunk
		// leaves candidate locks that require a nonblocking restart.
		if tx.dialect == "mysql" && len(seen) != 0 {
			lock = " FOR UPDATE NOWAIT"
		}
	}
	return nil
}

type labelReferenceRow struct {
	key metadataRecordKey
	row metadataRecord
}

func readLabelReferencePage(ctx context.Context, tx *sqlTx, query string, args []any, keysOnly bool) ([]labelReferenceRow, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []labelReferenceRow
	for rows.Next() {
		var item labelReferenceRow
		if keysOnly {
			err = rows.Scan(&item.key.field, &item.key.key)
		} else {
			err = rows.Scan(&item.key.field, &item.key.key, &item.row.order, &item.row.data)
		}
		if err != nil {
			return nil, err
		}
		batch = append(batch, item)
	}
	return batch, rows.Err()
}

func labelReferencePattern(id string) string {
	encoded, _ := json.Marshal(id)
	return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(string(encoded[1:len(encoded)-1])) + "%"
}

func readLabelCascadeRow(ctx context.Context, tx *sqlTx, workspace string, key metadataRecordKey, lock string, work *ResourceRead) (metadataRecord, error) {
	var row metadataRecord
	const where = ` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`
	if work != nil {
		var size uint64
		load := func() error {
			return tx.QueryRowContext(ctx, `SELECT `+labelDataLength(tx)+where+lock, workspace, key.field, key.key).Scan(&size)
		}
		var err error
		if lock != "" && (key.field == "labels" || key.field == "labelGroups") {
			err = tx.measureWriteLock(ctx, load)
		} else {
			err = load()
		}
		if err != nil {
			return row, err
		}
		if err := work.reserve(ctx, 8*size+2048); err != nil {
			return row, err
		}
		lock = ""
	}
	err := tx.QueryRowContext(ctx, `SELECT collection_order,data`+where+lock, workspace, key.field, key.key).Scan(&row.order, &row.data)
	return row, err
}

func labelProjectionField(data *domain.Bootstrap, field string) (reflect.Value, error) {
	root := reflect.ValueOf(data).Elem()
	for i := 0; i < root.NumField(); i++ {
		if strings.Split(root.Type().Field(i).Tag.Get("json"), ",")[0] == field && root.Field(i).Kind() == reflect.Slice {
			return root.Field(i), nil
		}
	}
	return reflect.Value{}, fmt.Errorf("unsupported label reference field %q", field)
}

func appendLabelProjection(data *domain.Bootstrap, field string, raw []byte) error {
	target, err := labelProjectionField(data, field)
	if err != nil {
		return err
	}
	item := reflect.New(target.Type().Elem())
	if err := json.Unmarshal(raw, item.Interface()); err != nil {
		return err
	}
	target.Set(reflect.Append(target, item.Elem()))
	return nil
}

func labelProjectionRecord(data domain.Bootstrap, field string) (json.RawMessage, error) {
	target, err := labelProjectionField(&data, field)
	if err != nil {
		return nil, err
	}
	if target.Len() == 0 {
		return nil, nil
	}
	return json.Marshal(target.Index(0).Interface())
}

func applyLabelMetadataChanges(data domain.Bootstrap, changes map[string]map[string]json.RawMessage) (domain.Bootstrap, error) {
	for field, records := range changes {
		target, err := labelProjectionField(&data, field)
		if err != nil {
			return data, err
		}
		next := reflect.MakeSlice(target.Type(), 0, target.Len())
		for i := 0; i < target.Len(); i++ {
			item := target.Index(i)
			raw, changed := records[item.FieldByName("ID").String()]
			if !changed {
				next = reflect.Append(next, item)
				continue
			}
			if len(raw) == 0 {
				continue
			}
			replacement := reflect.New(item.Type())
			if err := json.Unmarshal(raw, replacement.Interface()); err != nil {
				return data, err
			}
			next = reflect.Append(next, replacement.Elem())
		}
		target.Set(next)
	}
	return data, nil
}

// Only labelIds belongs to the cascade. Re-encoding the project would
// discard explicit empty histories and unknown fields. Splice the validated
// value into the locked preimage instead, and publish exactly the bytes
// persisted in SQL.
func projectLabelRemoval(ctx context.Context, work *ResourceRead, id string, before []byte, projects []domain.Project, removed map[string]bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(projects) != 1 || projects[0].ID != id {
		return nil, ErrMetadataRecordQuery
	}
	return spliceRemovedLabelIDs(ctx, work, before, projects[0].LabelIDs, removed)
}

// Project and initiative callbacks can only subtract the specified labels.
// Keep all other fields, including unknown members and implicit creators,
// byte-for-byte. Empty references in an unrelated literal match are a no-op.
func spliceRemovedLabelIDs(ctx context.Context, work *ResourceRead, before []byte, expected []string, removed map[string]bool) ([]byte, error) {
	if work != nil {
		release, err := work.retain(ctx, metadataRecordChunkBytes+4096)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	parts, err := jsonObjectFields(ctx, legacySessionJSONPart{input: bytes.NewReader(before), size: int64(len(before))}, "labelIds")
	if err != nil {
		return nil, err
	}
	part, present := parts["labelIds"]
	if !present {
		if len(expected) != 0 {
			return nil, ErrMetadataRecordQuery
		}
		return before, nil
	}
	if work != nil {
		release, err := work.retain(ctx, uint64(part.size)*16+uint64(len(before))+4096)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	end := part.start + part.size
	var labels []string
	if err := json.Unmarshal(before[part.start:end], &labels); err != nil {
		return nil, err
	}
	n := len(labels)
	labels = slices.DeleteFunc(labels, func(id string) bool { return removed[id] })
	if !slices.Equal(labels, expected) {
		return nil, ErrMetadataRecordQuery
	}
	if len(labels) == n {
		return before, nil
	}
	value, err := json.Marshal(labels)
	if err != nil {
		return nil, err
	}
	if len(StripJSONNUL(value)) != len(value) {
		return nil, ErrMetadataRecordQuery
	}
	return slices.Concat(before[:part.start], value, before[end:]), ctx.Err()
}

func jsonObjectFields(ctx context.Context, part legacySessionJSONPart, names ...string) (map[string]legacySessionJSONPart, error) {
	scanner := legacySessionJSONScanner(ctx, part)
	if err := scanner.spaces(); err != nil {
		return nil, err
	}
	fields := make(map[string]legacySessionJSONPart, len(names))
	var buffer [128]byte
	err := scanner.object(func(key, value metadataCollectionRange) error {
		if key.size > int64(len(buffer)) {
			return nil
		}
		raw := buffer[:key.size]
		if _, err := part.input.ReadAt(raw, key.offset); err != nil {
			return err
		}
		var name string
		if err := json.Unmarshal(raw, &name); err != nil {
			return err
		}
		for _, wanted := range names {
			if !strings.EqualFold(name, wanted) {
				continue
			}
			if _, found := fields[wanted]; found {
				return ErrMetadataRecordQuery
			}
			fields[wanted] = legacySessionJSONPart{part.input, value.offset, value.size}
			break
		}
		return nil
	}, 0)
	if err != nil {
		return nil, err
	}
	return fields, scanner.end()
}
