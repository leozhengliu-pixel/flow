package store

import (
	"bytes"
	"database/sql"
	"errors"
	"io"

	"flow/api/internal/telemetry"
)

type metadataRecoveryRowKey struct {
	id   string
	blob bool // SQLite may store both a TEXT and a BLOB key with the same bytes.
}

func (key metadataRecoveryRowKey) sqlValue(dialect string) any {
	if key.blob || dialect == "mysql" {
		return []byte(key.id)
	}
	return key.id
}

type metadataRecoveryRow struct {
	key  metadataRecoveryRowKey
	size int64
	raw  []byte
}

// loadedRecordRowsKey carries every row of the recovered collections, read
// ahead in canonical order. A row without a body is still read by key.
type loadedRecordRowsKey struct{}

func (r *metadataLogicalRecovery) canonicalColumns() (where, data, bodyLength, keyLength, physical string) {
	where, data, bodyLength, keyLength, physical = "workspace_key=? AND field=?", "data", "LENGTH(data)", "LENGTH(record_key)", "0"
	switch r.store.dialect {
	case "sqlite":
		data = "CAST(data AS BLOB)"
		bodyLength, keyLength = "LENGTH("+data+")", "LENGTH(CAST(record_key AS BLOB))"
		physical = "CASE WHEN typeof(record_key)='blob' THEN 1 ELSE 0 END"
	case "postgres":
		bodyLength, keyLength = "OCTET_LENGTH(data)", "OCTET_LENGTH(record_key)"
	case "mysql":
		// Keep the indexed predicate and filter out collation aliases of
		// field names. The old local stage also compared the names by bytes.
		where += " AND CAST(field AS BINARY)=CAST(? AS BINARY)"
	}
	return
}

func (r *metadataLogicalRecovery) canonicalArgs(name string) []any {
	args := []any{r.workspace, name}
	if r.store.dialect == "mysql" {
		args = append(args, name)
	}
	return args
}

// Keep only one field's locators on disk. Sorting the short locators preserves
// (collection_order, key bytes, physical SQL order) without copying bodies or
// asking the source database to sort BLOBs. Close its cursor before fetching
// any bodies, so all reads can use the same repeatable-read transaction.
func (r *metadataLogicalRecovery) stageCanonicalHeaders(name string) (bool, error) {
	where, _, bodyLength, keyLength, physical := r.canonicalColumns()
	args := r.canonicalArgs(name)
	table := "workspace_metadata_records"
	_, scoped := r.ctx.Value(authorizationSnapshotKey{}).(authorizationSnapshotScope)
	if name == "projectUpdates" && r.projectUpdateParent != nil {
		var predicate string
		table, predicate, args = r.projectUpdateParentLookup(table, where, args, *r.projectUpdateParent)
		where = predicate
	} else if scoped && r.store.dialect == "mysql" {
		table += " FORCE INDEX (workspace_metadata_order_idx)"
	}
	directory, _ := r.ctx.Value(lifecycleDirectoryKey{}).(*lifecycleDirectory)
	paged := false
	if directory != nil {
		filter, params := directory.predicate(name)
		if filter == "1=0" {
			return false, nil
		}
		paged = filter == "1=1"
		where += " AND (" + filter + ")"
		args = append(args, params...)
	}
	var maxKey sql.NullInt64
	query := `SELECT MAX(` + keyLength + `) FROM ` + table + ` WHERE ` + where
	if err := r.tx.scanAuthorizationSnapshotRow(r.ctx, telemetry.AuthorizationMetadataRows, query, args, &maxKey); err != nil {
		return false, err
	}
	if !maxKey.Valid {
		return false, nil
	}
	if _, _, err := r.recordWork(maxKey.Int64); err != nil {
		return false, err
	}
	query = `SELECT record_key,collection_order,` + bodyLength + `,` + physical + ` FROM ` + table + ` WHERE ` + where
	var last metadataRecoveryRowKey
	sequence := int64(0)
	stage := func(rows *sql.Rows) error {
		var key string
		var position, size int64
		var blob bool
		if err := rows.Scan(&key, &position, &size, &blob); err != nil {
			return err
		}
		last = metadataRecoveryRowKey{key, blob}
		if paged && directory.reserve != nil && !directory.read[RecordKey{name, key}] {
			if err := directory.reserve(r.ctx, uint64(len(key))+192); err != nil {
				return err
			}
		}
		directory.remember(name, key)
		if sequence == 0 {
			if err := r.ensureStage(); err != nil {
				return err
			}
		}
		sequence++
		_, err := r.stage.exec(r.ctx, int64(len(key)+128), `INSERT INTO canonical(position,key,seq,physical,size) VALUES(?,?,?,?,?)`,
			position, []byte(key), sequence, blob, size)
		return err
	}
	if !paged {
		err := r.visitCanonicalRows(query+" ORDER BY record_key", args, stage)
		return sequence != 0, err
	}
	// Rule collections can span many pages. Keep the original physical
	// key type for SQLite, where TEXT and BLOB have distinct sort orders.
	for {
		page, values := query, args
		if sequence != 0 {
			page += " AND record_key>?"
			values = append(values, last.sqlValue(r.store.dialect))
		}
		before := sequence
		err := r.visitCanonicalRows(page+" ORDER BY record_key LIMIT ?", append(values, metadataRecoveryPageRows), stage)
		if err != nil || sequence-before < metadataRecoveryPageRows {
			return sequence != 0, err
		}
	}
}

func (r *metadataLogicalRecovery) visitCanonicalRows(query string, args []any, visit func(*sql.Rows) error) error {
	if _, scoped := r.ctx.Value(authorizationSnapshotKey{}).(authorizationSnapshotScope); scoped {
		return r.store.db.visitAuthorizationRowsFrom(r.ctx, r.tx, telemetry.AuthorizationMetadataRows, telemetry.SQL, query, args, visit)
	}
	rows, err := r.tx.QueryContext(r.ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

func (r *metadataLogicalRecovery) checkOrphanRows(name string) (err error) {
	defer func() { err = r.closeField(err) }()
	return r.rows(name, func(string, []byte) error { return nil })
}

func (r *metadataLogicalRecovery) rows(name string, visit func(string, []byte) error) error {
	return r.rowsWithFrames(name, visit, nil)
}

func (r *metadataLogicalRecovery) rowsWithFrames(name string, visit func(string, []byte) error, stream func(string, int64, bool) error) error {
	if loaded, ok := r.ctx.Value(loadedRecordRowsKey{}).(map[string][]metadataRecoveryRow); ok {
		for _, row := range loaded[name] {
			if err := r.visitCanonicalRow(name, row, visit, stream); err != nil {
				return err
			}
		}
		return nil
	}
	found, err := r.stageCanonicalHeaders(name)
	if err != nil || !found {
		return err
	}
	// This cursor reads only canonical. Merges on the private SQLite
	// connection write only values_stage, and bodies come from the source tx.
	headers, err := r.stage.db.QueryContext(r.ctx, `SELECT key,physical,size FROM canonical ORDER BY position,key,seq`)
	if err != nil {
		return err
	}
	defer headers.Close()
	_, work := r.recordLimits()
	pageLimit := min(int64(MetadataRecordPageMaxBytes), int64(max(work-(128<<10), 0))/16)
	if _, _, err := r.holdWork(int(pageLimit)*4 + 128<<10); err != nil {
		return err
	}
	page := make([]metadataRecoveryRow, 0, metadataRecoveryPageRows)
	used := int64(0)
	flush := func() error {
		if len(page) == 0 {
			return nil
		}
		// Charge retained raw bodies and key/driver copies beside the work
		// admitted while decoding the current record.
		r.pageWork = int(used) * 4
		defer func() { r.pageWork = 0 }()
		if err := r.readCanonicalPage(name, page); err != nil {
			return err
		}
		for _, row := range page {
			if err := r.visitCanonicalRow(name, row, visit, nil); err != nil {
				return err
			}
		}
		clear(page)
		page, used = page[:0], 0
		return nil
	}
	for headers.Next() {
		var row metadataRecoveryRow
		if err := headers.Scan(&row.key.id, &row.key.blob, &row.size); err != nil {
			return err
		}
		if row.size < 0 {
			return ErrMetadataRecordQuery
		}
		cost := row.size + int64(len(row.key.id)) + 128
		if cost > pageLimit-used || len(page) == cap(page) {
			if err := flush(); err != nil {
				return err
			}
		}
		if cost > pageLimit {
			if err := r.visitCanonicalRow(name, row, visit, stream); err != nil {
				return err
			}
			continue
		}
		page = append(page, row)
		used += cost
	}
	if err := errors.Join(headers.Err(), headers.Close()); err != nil {
		return err
	}
	return flush()
}

func (r *metadataLogicalRecovery) readCanonicalPage(name string, page []metadataRecoveryRow) error {
	where, _, bodyLength, _, physical := r.canonicalColumns()
	keys := make([]any, 0, len(page))
	byKey := make(map[metadataRecoveryRowKey]int, len(page))
	for i, row := range page {
		keys = append(keys, row.key.sqlValue(r.store.dialect))
		byKey[row.key] = i
	}
	query := `SELECT record_key,` + physical + `,CASE WHEN ` + bodyLength + `<=? THEN data END
		FROM workspace_metadata_records WHERE ` + where + ` AND record_key IN (` + placeholders(len(keys)) + `)`
	args := append(append([]any{MetadataRecordPageMaxBytes}, r.canonicalArgs(name)...), keys...)
	err := r.visitCanonicalRows(query, args, func(rows *sql.Rows) error {
		var key metadataRecoveryRowKey
		var raw []byte
		if err := rows.Scan(&key.id, &key.blob, &raw); err != nil {
			return err
		}
		i, ok := byKey[key]
		if !ok || int64(len(raw)) != page[i].size {
			return io.ErrUnexpectedEOF
		}
		page[i].raw = raw
		if raw == nil {
			page[i].raw = []byte{}
		}
		delete(byKey, key)
		return nil
	})
	if err != nil {
		return err
	}
	if len(byKey) != 0 {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (r *metadataLogicalRecovery) visitCanonicalRow(name string, row metadataRecoveryRow, visit func(string, []byte) error, stream func(string, int64, bool) error) error {
	if stream != nil && row.size >= checkpointDocumentStreamBytes {
		return stream(row.key.id, row.size, row.key.blob)
	}
	ctx, release, err := r.recordWork(row.size)
	if err != nil {
		return err
	}
	defer release()
	raw := row.raw
	if raw == nil {
		where, data, _, _, _ := r.canonicalColumns()
		args := append(r.canonicalArgs(name), row.key.sqlValue(r.store.dialect))
		raw = make([]byte, int(row.size))
		for offset := int64(0); offset < row.size; {
			length := min(canonicalMetadataReadBytes(offset), row.size-offset)
			var chunk []byte
			if err := r.tx.scanAuthorizationSnapshotRow(ctx, telemetry.AuthorizationMetadataRows,
				`SELECT SUBSTR(`+data+`,?,?) FROM workspace_metadata_records WHERE `+where+` AND record_key=?`,
				append([]any{offset + 1, length}, args...), &chunk); err != nil {
				return err
			}
			if int64(len(chunk)) != length {
				return io.ErrUnexpectedEOF
			}
			copy(raw[offset:], chunk)
			offset += length
		}
	}
	if !isPackedDocumentRecord(name, raw) && (name == "documents" || name == "trash") && bytes.Contains(raw, documentMarkerBytes) {
		rows := []metadataCacheRow{{Field: name, Key: row.key.id, Data: raw}}
		if err := r.store.inlineOffloadedRows(ctx, r.workspace, r.tx, rows, nil); err != nil {
			return err
		}
		raw = rows[0].Data
		if _, _, err := r.recordWork(int64(len(raw))); err != nil {
			return err
		}
	}
	r.currentValueWork, r.currentValueBytes = 0, 0
	return visit(row.key.id, raw)
}
