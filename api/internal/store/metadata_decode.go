package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// Decode split metadata records directly into their typed destinations. Do not
// rebuild a second giant JSON blob just to parse it again during startup/reload.
func (s *SQLiteStore) decodeWorkspaceMetadata(ctx context.Context, workspace string, raw []byte, reader metadataReader) (domain.Bootstrap, error) {
	defer telemetry.Begin(ctx, telemetry.MetadataHydrate).End()
	var data domain.Bootstrap
	scope, scoped := metadataRecordScopeFromContext(ctx)
	if s.metadataResidency != nil && !scoped {
		return data, fmt.Errorf("%w: unscoped workspace decode", ErrBoundedMetadataCoverage)
	}
	if s.metadataResidency == nil || !scoped {
		s.metadataDecodes.Add(1)
	}
	budget := newMetadataHydrationBudget()
	if scoped {
		var err error
		raw, err = scopedMetadataRoot(raw, scope)
		if err != nil {
			return data, err
		}
		if err := budget.consume(raw); err != nil {
			return data, err
		}
	}
	if err := decodeMetadataRoot(raw, &data, !scoped); err != nil {
		return data, err
	}
	var header struct {
		Collections map[string]string `json:"_flowCollections"`
	}
	if err := unmarshalMetadataRecord(raw, &header); err != nil {
		return data, err
	}
	if len(header.Collections) == 0 {
		if scoped {
			if err := validateMetadataRecordSelection(data, scope); err != nil {
				return data, err
			}
			data = metadataRecordSnapshot(data, scope, metadataRecordFields(scope))
		}
		return data, nil
	}
	root := reflect.ValueOf(&data).Elem()
	fields := map[string]reflect.Value{}
	rawObjects := map[string]map[string]json.RawMessage{}
	for i := 0; i < root.NumField(); i++ {
		tag := strings.Split(root.Type().Field(i).Tag.Get("json"), ",")[0]
		if _, ok := header.Collections[tag]; ok {
			fields[tag] = root.Field(i)
		}
	}
	var recordRows []metadataCacheRow
	var err error
	var packedOwner *ResourceRead
	if s.db.packedDocuments.Load() || s.db.recoverDocumentCheckpoints.Load() {
		packedOwner = &ResourceRead{store: s}
		defer packedOwner.Close()
	}
	writing, _ := ctx.Value(scopedMetadataWriteKey{}).(bool)
	if scoped && writing && (slices.Equal(scope.Fields, userSettingsUsernameScope.Fields) ||
		slices.Equal(scope.Fields, []string{"workspaceSettings", "members", "integrationConnections"}) ||
		slices.Equal(scope.Fields, []string{"webhooks", "webhookFailureEvents"}) ||
		len(scope.Fields) == 1 && slices.Contains([]string{"workspaceSettings", "integrationConnections", "webhooks", "cycleSettings", "projectDisplayDefault"}, scope.Fields[0])) {
		recordRows, err = s.loadSettingsWriteRows(ctx, workspace, reader, header.Collections, scope, &budget, packedOwner)
	} else if scoped {
		recordRows, err = s.loadScopedMetadataRecordRows(ctx, workspace, reader, header.Collections, scope, &budget, packedOwner)
	} else {
		recordRows, err = s.loadMetadataRecordRows(ctx, workspace, reader, header.Collections, packedOwner)
	}
	if err != nil {
		return data, err
	}
	// Array collections hold most records (hundreds of thousands in large
	// tenants); decode them in parallel into preallocated slices. Rows arrive
	// ordered by field and collection order.
	arrays := map[string][]json.RawMessage{}
	for _, record := range recordRows {
		if target, ok := fields[record.Field]; ok && header.Collections[record.Field] == "array" {
			if target.Kind() != reflect.Slice {
				return data, fmt.Errorf("invalid array field %s", record.Field)
			}
			arrays[record.Field] = append(arrays[record.Field], record.Data)
		}
	}
	if err := decodeArrayFields(fields, arrays); err != nil {
		return data, err
	}
	for _, record := range recordRows {
		field, key, value := record.Field, record.Key, record.Data
		target, ok := fields[field]
		if !ok {
			continue
		}
		switch header.Collections[field] {
		case "array":
			// Decoded above.
		case "map":
			if target.Type() == reflect.TypeFor[json.RawMessage]() {
				object := rawObjects[field]
				if object == nil {
					object = map[string]json.RawMessage{}
					if len(target.Bytes()) > 0 {
						if err := unmarshalMetadataRecord(target.Bytes(), &object); err != nil {
							return data, err
						}
					}
					if object == nil {
						object = map[string]json.RawMessage{}
					}
					rawObjects[field] = object
				}
				object[key] = value
				continue
			}
			if target.Kind() == reflect.Struct {
				encoded, err := marshalMetadataRecord(map[string]json.RawMessage{key: value})
				if err != nil {
					return data, err
				}
				if err := unmarshalMetadataRecord(encoded, target.Addr().Interface()); err != nil {
					return data, err
				}
				continue
			}
			if target.Kind() == reflect.Ptr && target.Type().Elem().Kind() == reflect.Struct {
				if target.IsNil() {
					target.Set(reflect.New(target.Type().Elem()))
				}
				// Map-shaped collections store one JSON value per struct field
				// (same as WorkspaceSettings). Merge each record into the
				// pointed-to struct instead of treating the value as a full
				// WorkspaceInviteLink document.
				encoded, err := marshalMetadataRecord(map[string]json.RawMessage{key: value})
				if err != nil {
					return data, err
				}
				if err := unmarshalMetadataRecord(encoded, target.Interface()); err != nil {
					return data, err
				}
				continue
			}
			if target.Kind() != reflect.Map || target.Type().Key().Kind() != reflect.String {
				return data, fmt.Errorf("invalid map field %s", field)
			}
			if target.IsNil() {
				target.Set(reflect.MakeMap(target.Type()))
			}
			item := reflect.New(target.Type().Elem())
			if err := unmarshalMetadataRecord(value, item.Interface()); err != nil {
				return data, err
			}
			target.SetMapIndex(reflect.ValueOf(key).Convert(target.Type().Key()), item.Elem())
		case "updates":
			if target.Kind() != reflect.Map || target.Type().Elem().Kind() != reflect.Slice {
				return data, fmt.Errorf("invalid update field %s", field)
			}
			if target.IsNil() {
				target.Set(reflect.MakeMap(target.Type()))
			}
			var update metadataUpdate
			if err := unmarshalMetadataRecord(value, &update); err != nil {
				return data, err
			}
			key := reflect.ValueOf(update.Parent).Convert(target.Type().Key())
			items := target.MapIndex(key)
			if len(update.Item) > 0 {
				if !items.IsValid() || items.IsNil() {
					items = reflect.MakeSlice(target.Type().Elem(), 0, 1)
				}
				item := reflect.New(items.Type().Elem())
				if err := unmarshalMetadataRecord(update.Item, item.Interface()); err != nil {
					return data, err
				}
				target.SetMapIndex(key, reflect.Append(items, item.Elem()))
			} else if !items.IsValid() {
				if update.Null {
					target.SetMapIndex(key, reflect.Zero(target.Type().Elem()))
				} else {
					target.SetMapIndex(key, reflect.MakeSlice(target.Type().Elem(), 0, 0))
				}
			}
		default:
			return data, fmt.Errorf("unknown collection shape for %s", field)
		}
	}
	for field, object := range rawObjects {
		encoded, err := marshalMetadataRecord(object)
		if err != nil {
			return data, err
		}
		fields[field].SetBytes(encoded)
	}
	if scoped {
		if err := validateMetadataRecordSelection(data, scope); err != nil {
			return data, err
		}
		data = metadataRecordSnapshot(data, scope, metadataRecordFields(scope))
	}
	return data, nil
}

func (s *SQLiteStore) loadMetadataRecordRows(ctx context.Context, workspace string, reader metadataReader, collections map[string]string, owner *ResourceRead) ([]metadataCacheRow, error) {
	if s.metadataResidency != nil {
		return nil, fmt.Errorf("%w: unscoped metadata records for %q", ErrBoundedMetadataCoverage, workspace)
	}
	// The copy must be the metadata reader sees: the stamp is read through
	// reader, before the rows (see metadataGenerationKey).
	stamp, stamped := s.metadataStamp(ctx, reader, workspace)
	if stamped {
		if cached, ok := s.metadataRecordsFromCache(ctx, workspace, stamp, collections); ok {
			sortMetadataRecordRows(cached)
			return cached, s.inlineOffloadedRows(ctx, workspace, reader, cached, owner)
		}
	}
	// Read in primary-key order and sort in memory: ordering by
	// collection_order on the server sorts every record with its data
	// (seconds at ~200k records on MySQL).
	value := `CASE WHEN field='projects' THEN ` + projectRecordWithoutProgressSQL(s.dialect) + ` ELSE data END`
	rows, err := reader.QueryContext(ctx, `SELECT field,record_key,collection_order,`+value+` FROM workspace_metadata_records WHERE workspace_key=? ORDER BY field,record_key`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []metadataCacheRow{}
	for rows.Next() {
		var row metadataCacheRow
		if err := rows.Scan(&row.Field, &row.Key, &row.Order, &row.Data); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortMetadataRecordRows(result)
	// The shared cache keeps rows as stored; bodies are inlined per process.
	if stamped {
		s.fillMetadataRecordsCacheAt(ctx, workspace, result, stamp)
	}
	return result, s.inlineOffloadedRows(ctx, workspace, reader, result, owner)
}

// sortMetadataRecordRows orders rows by field, collection order and key.
func sortMetadataRecordRows(rows []metadataCacheRow) {
	slices.SortFunc(rows, func(a, b metadataCacheRow) int {
		if c := strings.Compare(a.Field, b.Field); c != 0 {
			return c
		}
		if a.Order != b.Order {
			return cmp.Compare(a.Order, b.Order)
		}
		return strings.Compare(a.Key, b.Key)
	})
}

// decodeArrayFields decodes each array field's records into a new slice
// (appended to any value the root document held), spreading the work over
// the available CPUs.
func decodeArrayFields(fields map[string]reflect.Value, arrays map[string][]json.RawMessage) error {
	type job struct {
		items  []json.RawMessage
		target reflect.Value
		offset int
	}
	jobs := []job{}
	for field, items := range arrays {
		target := fields[field]
		base := target.Len()
		grown := reflect.MakeSlice(target.Type(), base+len(items), base+len(items))
		reflect.Copy(grown, target)
		target.Set(grown)
		const chunk = 2048
		for start := 0; start < len(items); start += chunk {
			jobs = append(jobs, job{items: items[start:min(start+chunk, len(items))], target: grown, offset: base + start})
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	workers := min(runtime.GOMAXPROCS(0), len(jobs))
	next := make(chan job)
	errs := make(chan error, workers)
	var wait sync.WaitGroup
	for range workers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for work := range next {
				for index, raw := range work.items {
					if err := unmarshalMetadataRecord(raw, work.target.Index(work.offset+index).Addr().Interface()); err != nil {
						errs <- err
						for range next {
						}
						return
					}
				}
			}
		}()
	}
	for _, work := range jobs {
		next <- work
	}
	close(next)
	wait.Wait()
	select {
	case err := <-errs:
		return err
	default:
		return nil
	}
}

// The workspace row already protects collection membership. Lock each settings
// field in key order, sharing one hydration budget across batches and points.
// Restore collection order before decoding the callback's stored preimage.
func (s *SQLiteStore) loadSettingsWriteRows(ctx context.Context, workspace string, reader metadataReader, collections map[string]string, scope MetadataRecordScope, budget *metadataHydrationBudget, owner *ResourceRead) ([]metadataCacheRow, error) {
	if err := validateMetadataRecordScope(scope); err != nil {
		return nil, err
	}
	fields := metadataRecordFields(scope)
	slices.Sort(fields)
	var result []metadataCacheRow
	table, order := metadataRowLockOrder(s.dialect)
	query := `SELECT record_key,collection_order,CASE WHEN LENGTH(data)<=? THEN data END FROM ` + table + ` WHERE workspace_key=? AND field=? ORDER BY ` + order + " LIMIT ? OFFSET ?" + s.lockClause()
	for _, field := range fields {
		shape, split := collections[field]
		if !split {
			continue
		}
		if !slices.Contains(scope.Fields, field) {
			rows, err := s.loadScopedMetadataRecordRows(ctx, workspace, reader, map[string]string{field: shape}, scope, budget, owner)
			if err != nil {
				return nil, err
			}
			result = append(result, rows...)
			continue
		}
		for offset := 0; ; offset += MetadataRecordBatchMaxKeys {
			rows, err := reader.QueryContext(ctx, query, budget.bytes, workspace, field, MetadataRecordBatchMaxKeys+1, offset)
			if err != nil {
				return nil, err
			}
			n := 0
			for ; n < MetadataRecordBatchMaxKeys && rows.Next(); n++ {
				row := metadataCacheRow{Field: field}
				if err := rows.Scan(&row.Key, &row.Order, &row.Data); err != nil {
					rows.Close()
					return nil, err
				}
				if row.Data == nil || budget.consume(row.Data) != nil {
					rows.Close()
					return nil, ErrMetadataPageBudget
				}
				result = append(result, row)
			}
			more := n == MetadataRecordBatchMaxKeys && rows.Next()
			if err := legacyMetadataDeltaRowsError(rows); err != nil {
				return nil, err
			}
			if !more {
				break
			}
		}
	}
	sortMetadataRecordRows(result)
	return result, nil
}
