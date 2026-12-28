package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

type labelReferenceSource struct {
	fields  []string
	indexed bool
}

type labelReferenceBatch struct {
	ids     []string
	indexed bool
}

// Walk each index in its own collation, then take the union of both
// sources and all label batches in the byte order of the other writers.
func visitPostgresLabelReferences(ctx context.Context, tx *sqlTx, workspace string, ids []string, visit labelReferenceVisitor, work *ResourceRead, sources ...labelReferenceSource) error {
	const pageSize = 100
	var keys []RecordKey
	seen := map[RecordKey]*labelReferenceBatch{}
	var checks []labelReferenceSource
	used := 0
	batchSize := 1
	if work != nil {
		batchSize = MetadataRecordBatchMaxKeys
	}
	for _, source := range sources {
		// Main discovered later pages, label IDs and sources after
		// earlier locks. Repeat those reads once after the locks so a
		// new key causes a retry, never an out-of-order waiting lock.
		// A commit after the final read is outside the scan on both paths.
		recheck := len(keys) > 0 || len(ids) > 1
		clause, fields := bindList("field", source.fields)
		for part := range slices.Chunk(ids, batchSize) {
			table, match, patterns := labelReferenceMatch(tx.dialect, part, source.indexed)
			prefix := "SELECT field,record_key FROM " + table + " WHERE workspace_key=? AND " + clause + " AND "
			query := prefix + "(field,record_key)>(?,?) AND " + match + " ORDER BY field,record_key LIMIT 100"
			args := append([]any{workspace}, fields...)
			group := &labelReferenceBatch{part, source.indexed}
			last := metadataRecordKey{}
			for {
				bindings := append(slices.Clip(args), last.field, last.key)
				page, err := readLabelReferencePage(ctx, tx, query, append(bindings, patterns...), true)
				if err != nil {
					return err
				}
				for _, item := range page {
					key := RecordKey{item.key.field, item.key.key}
					if seen[key] != nil {
						continue
					}
					// Include both the membership map and the sorted slice.
					cost := len(key.Kind) + len(key.ID) + 192
					if work != nil {
						if err := work.reserve(ctx, uint64(cost)); err != nil {
							return err
						}
					} else {
						used, err = boundedMetadataSize(metadataWorkBytes(), used, cost)
						if err != nil {
							return err
						}
					}
					seen[key] = group
					keys = append(keys, key)
				}
				if len(page) < pageSize {
					break
				}
				recheck = true
				last = page[len(page)-1].key
			}
		}
		if recheck && len(keys) > 0 {
			checks = append(checks, source)
		}
	}
	slices.SortFunc(keys, compareRecordKeys)
	// A small bounded selection can check for extra keys with its last
	// body read. Larger selections stream the check without a key list.
	var tail string
	var tailArgs []any
	if work != nil && len(keys) < pageSize && len(ids) <= MetadataRecordBatchMaxKeys && len(checks) > 0 {
		known, bindings := recordFencePredicate(workspace, keys, false)
		for _, source := range checks {
			query, args := source.checkQuery(workspace, ids)
			tail += " AND NOT EXISTS (" + query + " AND NOT (" + known + "))"
			tailArgs = append(tailArgs, args...)
			tailArgs = append(tailArgs, bindings...)
		}
		checks = nil
	}
	for len(keys) > 0 {
		group := seen[keys[0]]
		end := 1
		for end < min(pageSize, len(keys)) && seen[keys[end]] == group {
			end++
		}
		var suffix string
		var bindings []any
		if end == len(keys) {
			suffix, bindings = tail, tailArgs
		}
		if err := group.lockAndVisit(ctx, tx, workspace, keys[:end], visit, work, fenceLock(tx, true), suffix, bindings); err != nil {
			return err
		}
		keys = keys[end:]
	}
	for _, source := range checks {
		for part := range slices.Chunk(ids, pageSize) {
			query, args := source.checkQuery(workspace, part)
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var key RecordKey
				if err := rows.Scan(&key.Kind, &key.ID); err != nil {
					rows.Close()
					return err
				}
				if seen[key] == nil {
					rows.Close()
					return ErrConcurrentWrite
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s labelReferenceSource) checkQuery(workspace string, ids []string) (string, []any) {
	table, match, patterns := labelReferenceMatch("postgres", ids, s.indexed)
	clause, fields := bindList("field", s.fields)
	query := "SELECT field,record_key FROM " + table + " WHERE workspace_key=? AND " + clause + " AND " + match
	return query, append(append([]any{workspace}, fields...), patterns...)
}

func labelDataLength(tx *sqlTx) string {
	if tx.dialect == "sqlite" {
		return "length(data)"
	}
	return "octet_length(data)"
}

// Keep the one-row path for large pages and when there is no room for
// both the prefetch and the callback's retained changes and scratch space.
func admitLabelPage(ctx context.Context, work *ResourceRead, keys []RecordKey, sizes []uint64) func() {
	var bytes uint64
	for i, size := range sizes {
		bytes += size + uint64(len(keys[i].ID))
	}
	if len(keys) < 2 || bytes > MetadataRecordPageMaxBytes || ctx.Value(labelPointReadsKey{}) == true {
		return nil
	}
	cost := 8*int(bytes) + 2048*len(keys)
	_, release, err := work.store.tryMetadataWork(ctx, cost, true)
	if err != nil {
		return nil
	}
	_, spare, err := work.store.tryMetadataWork(ctx, 3*cost+metadataRecordChunkBytes+8192, true)
	if err != nil {
		release()
		return nil
	}
	spare()
	return release
}

func (b labelReferenceBatch) lockAndVisit(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey, visit labelReferenceVisitor, work *ResourceRead, lock, tail string, tailArgs []any) error {
	where, args := recordFencePredicate(workspace, keys, false)
	if b.indexed {
		// The catalog identified candidates. Check the current label IDs
		// on the canonical row as part of its locking read.
		where += " AND jsonb_exists_any(flow_utf8(data)::jsonb->'labelIds',ARRAY[?" + strings.Repeat(",?", len(b.ids)-1) + "]::text[])"
		for _, id := range b.ids {
			args = append(args, id)
		}
	} else if len(b.ids) > 0 {
		_, match, patterns := labelReferenceMatch(tx.dialect, b.ids, false)
		where += " AND " + match
		args = append(args, patterns...)
	}
	order := " ORDER BY " + rowLockOrder(tx.dialect, "field,record_key")
	table := " FROM workspace_metadata_records"
	if tx.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	from := table + " WHERE " + where + order + lock
	if work == nil {
		return visitLabelPage(ctx, tx, workspace, keys, visit, from, args, false)
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+labelDataLength(tx)+from, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var sizes []uint64
	for rows.Next() {
		var size uint64
		if err := rows.Scan(&size); err != nil {
			return err
		}
		sizes = append(sizes, size)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(sizes) != len(keys) {
		return ErrConcurrentWrite
	}
	if release := admitLabelPage(ctx, work, keys, sizes); release != nil {
		defer release()
		where, args := recordFencePredicate(workspace, keys, false)
		return visitLabelPage(ctx, tx, workspace, keys, visit, table+" WHERE "+where+tail+order, append(args, tailArgs...), true)
	}
	for i, key := range keys {
		release, err := work.retain(ctx, 8*sizes[i]+2048)
		if err != nil {
			return err
		}
		k := metadataRecordKey{key.Kind, key.ID}
		query := "SELECT collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?"
		bindings := []any{workspace, key.Kind, key.ID}
		if tail != "" && i == len(keys)-1 {
			query += tail
			bindings = append(bindings, tailArgs...)
		}
		var row metadataRecord
		err = tx.QueryRowContext(ctx, query, bindings...).Scan(&row.order, &row.data)
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrConcurrentWrite
		}
		if err == nil {
			err = visit(k, row, nil)
		}
		release()
		if err != nil {
			return err
		}
	}
	return nil
}

func visitLabelPage(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey, visit labelReferenceVisitor, from string, args []any, admitted bool) error {
	page, err := readLabelReferencePage(ctx, tx, "SELECT field,record_key,collection_order,data"+from, args, false)
	if err != nil {
		return err
	}
	if len(page) != len(keys) {
		return ErrConcurrentWrite
	}
	// Only group ordinary replacements within an admitted single-field page.
	field := keys[0].Kind
	group := admitted && field == keys[len(keys)-1].Kind && field != "favorites" && field != "subscriptions"
	var ids []string
	var values []any
	keyBytes, body := 0, 0
	for i, item := range page {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.key != (metadataRecordKey{keys[i].Kind, keys[i].ID}) {
			return ErrConcurrentWrite
		}
		var queue func([]byte)
		if group {
			queue = func(data []byte) {
				ids = append(ids, item.key.key)
				values = append(values, item.key.key, data)
				keyBytes += len(item.key.key)
				body += len(data) + len(item.key.key)
			}
		}
		if err := visit(item.key, item.row, queue); err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		return nil
	}
	where, bindings := bindList("record_key", ids)
	query := "UPDATE workspace_metadata_records SET data=CASE record_key" + strings.Repeat(" WHEN ? THEN ?", len(ids)) + " ELSE data END WHERE workspace_key=? AND field=? AND " + where
	const point = "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?"
	// CASE binds each key twice. Keep the point writes if batching would
	// increase the transaction byte charge or exceed the page budget.
	if body > MetadataRecordPageMaxBytes || len(query)+keyBytes > len(point)*len(ids) {
		for i, id := range ids {
			if _, err := tx.ExecContext(ctx, point, values[2*i+1], workspace, field, id); err != nil {
				return err
			}
		}
		return nil
	}
	_, err = tx.ExecContext(ctx, query, append(append(values, workspace, field), bindings...)...)
	return err
}
