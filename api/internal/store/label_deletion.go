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
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// MutateLabelDeletion applies the existing label cascade to bounded projections.
// In particular, deleting an unused project label never reads issue bodies,
// discussion records, or serializes the workspace snapshot.
func (s *SQLiteStore) MutateLabelDeletion(ctx context.Context, workspace, eventType, id string, group bool, mutate func(*domain.Bootstrap) error) error {
	if s.metadataResidency != nil {
		return s.mutateBoundedLabelDeletion(ctx, workspace, eventType, id, group, mutate)
	}
	var event domain.DomainEvent
	apply := func() error {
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
		ids, changes, err := s.labelDeletionWrite(ctx, tx, workspace, id, group, mutate, nil)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		payload, err := json.Marshal(map[string]any{"labelIds": ids})
		if err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: id, Payload: payload, CreatedAt: now}
		if err := insertLabelDeletionEvent(ctx, tx, event, workspace, current.Workspace.ID); err != nil {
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
	var err error
	if s.coordinator != nil {
		err = s.coordinator.WithWorkspaceLock(ctx, workspace, apply)
	} else {
		err = apply()
	}
	if err != nil {
		return err
	}
	s.dropMetadataCache(ctx, workspace)
	if sink := s.webhook(); sink != nil {
		sink(workspace, event)
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: id, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: event.Payload, CreatedAt: event.CreatedAt})
	}
	return nil
}

// labelDeletionWrite applies the label cascade in tx: the deleted label or
// group (and its labels) and every referencing metadata record, issue and
// suggested-label row, each through the callback on a one-record projection.
// It returns the deleted label IDs and the metadata records it changed
// (field, key, written value; nil when deleted).
func (s *SQLiteStore) labelDeletionWrite(ctx context.Context, tx *sqlTx, workspace, id string, group bool, mutate func(*domain.Bootstrap) error, work *ResourceRead) ([]string, map[string]map[string]json.RawMessage, error) {
	reserve := func(cost uint64) error {
		if work == nil {
			return nil
		}
		return work.reserve(ctx, cost)
	}
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	field := "labels"
	if group {
		field = "labelGroups"
	}
	row, err := readLabelCascadeRow(ctx, tx, workspace, metadataRecordKey{field, id}, lock, work)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if validationErr := mutate(&domain.Bootstrap{}); validationErr != nil {
				return nil, nil, validationErr
			}
		}
		return nil, nil, err
	}
	base := domain.Bootstrap{}
	if err := appendLabelProjection(&base, field, row.data); err != nil {
		return nil, nil, err
	}
	if group {
		if err := visitLabelReferenceRecords(ctx, tx, workspace, []string{"labels"}, []string{id}, func(_ metadataRecordKey, row metadataRecord) error {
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
			return nil, nil, err
		}
	}
	validate := cloneBootstrap(base)
	if err := mutate(&validate); err != nil {
		return nil, nil, err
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
	// Metadata remains row-backed. SQL rejects unrelated rows before decoding;
	// the existing cascade validates any literal match in free-form content.
	referenceIDs := append([]string{}, ids...)
	if group {
		referenceIDs = append(referenceIDs, id)
	}
	fields := []string{"projects", "initiatives", "issueTemplates", "projectTemplates", "triageRoutingRules", "savedViews", "favorites", "subscriptions", "workflowDefinitions", "loops"}
	if err := visitLabelReferenceRecords(ctx, tx, workspace, fields, referenceIDs, func(key metadataRecordKey, row metadataRecord) error {
		next := cloneBootstrap(base)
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
		updated, err := labelProjectionRecord(next, key.field)
		if err != nil || bytes.Equal(updated, before) {
			return err
		}
		if err := reserve(4*uint64(len(updated)) + uint64(len(key.key)) + 512); err != nil {
			return err
		}
		if len(updated) == 0 {
			_, err = tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, workspace, key.field, key.key)
		} else {
			updated = StripJSONNUL(updated)
			if automation {
				err = writeMetadataRecordRow(ctx, tx, workspace, key, metadataRecord{order: row.order, data: updated}, row.data)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, []byte(updated), workspace, key.field, key.key)
			}
		}
		if err == nil {
			remember(key.field, key.key, updated)
		}
		return err
	}, work); err != nil {
		return nil, nil, err
	}
	if issueLabels {
		for _, labelID := range ids {
			// Applied labels use the label reverse index; suggested labels use
			// the sparse suggestedLabel:<id> attribute rows.
			for _, suggested := range []bool{false, true} {
				lastID := ""
				for {
					query := `SELECT i.id FROM issue_label_records l JOIN issue_records i ON i.workspace_key=l.workspace_key AND i.id=l.issue_id WHERE l.workspace_key=? AND l.label_id=? AND i.id>? ORDER BY i.id LIMIT 100`
					args := []any{workspace, labelID, lastID}
					if suggested {
						query = `SELECT issue_id FROM issue_attribute_records WHERE workspace_key=? AND field=? AND value='true' AND issue_id>? ORDER BY issue_id LIMIT 100`
						args = []any{workspace, indexKey("suggestedLabel:" + labelID), lastID}
					}
					rows, err := tx.QueryContext(ctx, query, args...)
					if err != nil {
						return nil, nil, err
					}
					batch := []string{}
					for rows.Next() {
						var key string
						if err := rows.Scan(&key); err != nil {
							rows.Close()
							return nil, nil, err
						}
						batch = append(batch, key)
					}
					err = rows.Err()
					rows.Close()
					if err != nil {
						return nil, nil, err
					}
					if len(batch) == 0 {
						break
					}
					for _, key := range batch {
						lastID = key
						if err := s.dropLabelIssueReference(ctx, tx, workspace, key, lock, base, mutate, work != nil); err != nil {
							return nil, nil, err
						}
					}
				}
			}
		}
	}
	for _, labelID := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key=?`, workspace, labelID); err != nil {
			return nil, nil, err
		}
		remember("labels", labelID, nil)
	}
	if group {
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='labelGroups' AND record_key=?`, workspace, id); err != nil {
			return nil, nil, err
		}
		remember("labelGroups", id, nil)
	}
	return ids, changes, nil
}

func (s *SQLiteStore) dropLabelIssueReference(ctx context.Context, tx *sqlTx, workspace, id, lock string, base domain.Bootstrap, mutate func(*domain.Bootstrap) error, admit bool) error {
	const where = ` FROM issue_records WHERE workspace_key=? AND id=?`
	if admit {
		var bytes uint64
		if err := tx.QueryRowContext(ctx, `SELECT `+metadataByteLength(tx.dialect, "data")+where+lock, workspace, id).Scan(&bytes); err != nil {
			return err
		}
		owner := &ResourceRead{store: s}
		defer owner.Close()
		if err := owner.reserve(ctx, 8*bytes+2048); err != nil {
			return err
		}
		lock = ""
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data`+where+lock, workspace, id).Scan(&raw); err != nil {
		return err
	}
	next := cloneBootstrap(base)
	if err := appendLabelProjection(&next, "issues", raw); err != nil {
		return err
	}
	if err := mutate(&next); err != nil {
		return err
	}
	updated, err := json.Marshal(next.Issues[0])
	if err != nil || bytes.Equal(raw, updated) {
		return err
	}
	next.Issues[0].Version++
	next.Issues[0].UpdatedAt = time.Now().UTC()
	return s.writeIssueRecord(ctx, tx, workspace, next.Issues[0])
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

// Visit candidate rows in bounded pages. A row can name several of the
// labels, so visit it once and let the callback check its actual references.
func visitLabelReferenceRecords(ctx context.Context, tx *sqlTx, workspace string, fields, ids []string, visit func(metadataRecordKey, metadataRecord) error, work *ResourceRead) error {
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
	if err := visitLabelReferenceCandidates(ctx, tx, workspace, indexed, ids, true, visit, work); err != nil {
		return err
	}
	return visitLabelReferenceCandidates(ctx, tx, workspace, canonical, ids, false, visit, work)
}

func visitLabelReferenceCandidates(ctx context.Context, tx *sqlTx, workspace string, fields, ids []string, indexed bool, visit func(metadataRecordKey, metadataRecord) error, work *ResourceRead) error {
	if len(fields) == 0 || len(ids) == 0 {
		return nil
	}
	clause, fieldArgs := bindList("field", fields)
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	const pageSize = 100
	columns := "field,record_key,collection_order,data"
	scanLock := lock
	if work != nil {
		columns = "field,record_key"
		scanLock = ""
	}
	table, matches := "workspace_metadata_records", labelReferenceText(tx.dialect)+` LIKE ? ESCAPE '!'`
	if indexed {
		// Only projects and initiatives use the index. Their cascade touches
		// labelIds exclusively. Free-form references use the canonical scan.
		table, matches = "metadata_catalog_relations", `relation='labelIds' AND value_hash=?`
	}
	query := `SELECT ` + columns + ` FROM ` + table + ` WHERE workspace_key=? AND ` + clause +
		` AND (field>? OR (field=? AND record_key>?)) AND ` + matches + ` ORDER BY field,record_key LIMIT 100` + scanLock
	seen := map[metadataRecordKey]bool{}
	for _, id := range ids {
		last := metadataRecordKey{}
		pattern := labelReferencePattern(id)
		if indexed {
			pattern = metadataFingerprint([]byte(id))
		}
		for {
			args := append([]any{workspace}, fieldArgs...)
			rows, err := tx.QueryContext(ctx, query, append(args, last.field, last.field, last.key, pattern)...)
			if err != nil {
				return err
			}
			type record struct {
				key metadataRecordKey
				row metadataRecord
			}
			var batch []record
			for rows.Next() {
				var item record
				var err error
				if work != nil {
					err = rows.Scan(&item.key.field, &item.key.key)
				} else {
					err = rows.Scan(&item.key.field, &item.key.key, &item.row.order, &item.row.data)
				}
				if err != nil {
					rows.Close()
					return err
				}
				batch = append(batch, item)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for _, item := range batch {
				last = item.key
				if !seen[last] {
					if work != nil {
						if err := work.reserve(ctx, uint64(len(last.key))+128); err != nil {
							return err
						}
						scratch := &ResourceRead{store: work.store}
						err := func() error {
							defer scratch.Close()
							row, err := readLabelCascadeRow(ctx, tx, workspace, last, lock, scratch)
							if errors.Is(err, sql.ErrNoRows) {
								return ErrConcurrentWrite
							}
							if err != nil {
								return err
							}
							return visit(last, row)
						}()
						if err != nil {
							return err
						}
						seen[last] = true
						continue
					}
					if err := visit(last, item.row); err != nil {
						return err
					}
					seen[last] = true
				}
			}
			if len(batch) < pageSize {
				break
			}
		}
	}
	return nil
}

func labelReferencePattern(id string) string {
	encoded, _ := json.Marshal(id)
	return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(string(encoded[1:len(encoded)-1])) + "%"
}

func readLabelCascadeRow(ctx context.Context, tx *sqlTx, workspace string, key metadataRecordKey, lock string, work *ResourceRead) (metadataRecord, error) {
	var row metadataRecord
	const where = ` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`
	if work != nil {
		length := "octet_length(data)"
		if tx.dialect == "sqlite" {
			length = "length(data)"
		}
		var size uint64
		load := func() error {
			return tx.QueryRowContext(ctx, `SELECT `+length+where+lock, workspace, key.field, key.key).Scan(&size)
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
