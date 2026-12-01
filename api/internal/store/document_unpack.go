package store

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

const documentUnpackChunkBytes = 1 << 20

type DocumentUnpackReport struct {
	PendingCheckpoints bool `json:"pendingCheckpoints"`
	PackedRecords      int  `json:"packedRecords"`
	ConvertedRecords   int  `json:"convertedRecords"`
}

func withDocumentMaintenanceDatabase(ctx context.Context, config DatabaseConfig, name string, action func(*SQLiteStore) error) error {
	dialect := normalizeDatabaseDriver(config.Driver)
	driver, dsn, sqlitePath, err := databaseConnection(config, dialect)
	if err != nil {
		return err
	}
	if sqlitePath != "" {
		path := sqliteFilePath(sqlitePath)
		if path == "" {
			return errors.New("document maintenance requires a file-backed SQLite database")
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			if err == nil {
				err = errors.New("document maintenance requires an existing SQLite database file")
			}
			return err
		}
	}
	lock, err := openStartupLockBackend(ctx, dialect, driver, dsn, sqlitePath)
	if err != nil {
		return err
	}
	return withStartupLock(ctx, lock, startupLockOptions{name: name, timeout: config.MigrationLockTimeout}, func() error {
		db, err := openDatabasePool(driver, dsn)
		if err != nil {
			return err
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		limit := config.MaxTransactionBytes
		if limit <= 0 {
			limit = 32 << 20
		}
		s := &SQLiteStore{
			db: &sqlDatabase{DB: db, dialect: dialect, maxTransactionBytes: limit}, dialect: dialect,
			metadataResidency: newMetadataResidency(),
		}
		return action(s)
	})
}

// UnpackDocuments operates on the stopped database. The startup lock also
// prevents a new API or a second conversion from starting during the pass.
// Each committed row is already readable by the previous release.
func UnpackDocuments(ctx context.Context, config DatabaseConfig, check bool, progress func(DocumentUnpackReport)) (DocumentUnpackReport, error) {
	var report DocumentUnpackReport
	if config.documentCheckpointsRequested() && !check {
		return report, errors.New("disable document checkpoint acceptance before running `flow-api documents unpack`")
	}
	err := withDocumentMaintenanceDatabase(ctx, config, "document unpack", func(s *SQLiteStore) error {
		applied, err := s.migrationApplied(ctx, documentCheckpointSchemaVersion)
		if err != nil || !applied {
			return err
		}
		report.PendingCheckpoints, err = s.hasDocumentCheckpoints(ctx)
		if err != nil || report.PendingCheckpoints && !check {
			return err
		}
		limits := documentUnpackLimits{chunk: documentUnpackChunkBytes}
		if !check && s.dialect == "mysql" {
			if err := s.db.QueryRowContext(ctx, `SELECT @@SESSION.max_allowed_packet`).Scan(&limits.packet); err != nil {
				return err
			}
			limits.chunk = min(limits.chunk, limits.packet/8)
		}
		journalConfigured := check
		for _, events := range []bool{false, true} {
			var after documentUnpackRow
			for {
				row, err := s.nextDocumentUnpackRow(ctx, after, events)
				if errors.Is(err, sql.ErrNoRows) {
					break
				}
				if err != nil {
					return err
				}
				if !journalConfigured {
					if err := s.configureDocumentUnpackJournal(ctx); err != nil {
						return err
					}
					journalConfigured = true
				}
				after = row
				changed, err := s.unpackDocumentRow(ctx, row, check, limits)
				if errors.Is(err, ErrTransactionWriteBudget) {
					return fmt.Errorf("%w: increase server.database.maxTransactionBytes for this conversion", err)
				}
				if err != nil {
					return err
				}
				if changed {
					report.PackedRecords++
					if !check {
						report.ConvertedRecords++
					}
					if progress != nil {
						progress(report)
					}
				}
			}
		}
		if check {
			return nil
		}
		// The next upgrade must wait for the downgraded writers to leave.
		applied, err = s.migrationApplied(ctx, documentCheckpointRolloutSchemaVersion)
		if err != nil || !applied {
			return err
		}
		return s.setDocumentCheckpointRollout(ctx, 0)
	})
	return report, err
}

// Reuse the installed journal capture, including MySQL application capture.
// No migrations, workspace loads or background tasks run during conversion.
func (s *SQLiteStore) configureDocumentUnpackJournal(ctx context.Context) error {
	var enabled int
	if err := s.db.QueryRowContext(ctx, `SELECT enabled FROM record_journal_mode WHERE id=1`).Scan(&enabled); err != nil {
		return err
	}
	if enabled != 0 && recordJournalMode(s.dialect) == "off" {
		return errors.New("run document unpack with the installed record journal enabled")
	}
	if s.dialect == "sqlite" && enabled != 0 {
		if err := s.ensureSQLiteRecordJournalCommit(ctx); err != nil {
			return err
		}
	}
	if s.dialect == "mysql" && enabled != 0 {
		state, err := s.persistedRecordJournalCapture(ctx)
		if err != nil {
			return err
		}
		s.db.appCapture.Store(state.mode == RecordJournalCaptureApplication)
		s.db.captureTriggers.Store(state.triggers)
	}
	s.db.journalReady.Store(enabled != 0)
	s.db.boundedCatalog.Store(enabled != 0)
	return nil
}

type documentUnpackRow struct {
	workspace, field, id string
	event                bool
}

type documentUnpackLimits struct {
	chunk, packet int
}

func (s *SQLiteStore) hasDocumentUnpackRows(ctx context.Context) (bool, error) {
	for _, events := range []bool{false, true} {
		_, err := s.nextDocumentUnpackRow(ctx, documentUnpackRow{}, events)
		if !errors.Is(err, sql.ErrNoRows) {
			return err == nil, err
		}
	}
	return false, nil
}

// Only rows written by the packed writers are candidates. The parser below
// checks the actual document fields, since rich content can contain marker keys.
func (s *SQLiteStore) nextDocumentUnpackRow(ctx context.Context, after documentUnpackRow, events bool) (documentUnpackRow, error) {
	row := documentUnpackRow{event: events}
	contains := func(column string) string {
		switch s.dialect {
		case "postgres":
			return "POSITION(? IN " + column + ")>0"
		case "mysql":
			return "LOCATE(?," + column + ")>0"
		default:
			return "INSTR(" + column + ",?)>0"
		}
	}
	packed := `"` + packedDocumentMarker + `":{"key":"` + packedDocumentKey
	revision := `"_offloaded":{"body":{"key":"` + packedDocumentKey
	if events {
		err := s.db.QueryRowContext(ctx, `SELECT COALESCE(w.workspace_key,''),e.event_type,e.id
			FROM domain_events e LEFT JOIN workspace_states w ON w.workspace_id=e.workspace_id
			WHERE e.id>? AND (e.event_type LIKE 'document.%' OR e.event_type LIKE 'trash.%')
			AND (`+contains("e.previous_values")+` OR `+contains("e.previous_values")+`)
			ORDER BY e.id LIMIT 1`, after.id, packed, revision).Scan(&row.workspace, &row.field, &row.id)
		return row, err
	}
	var packedArg, revisionArg any = packed, revision
	if s.dialect == "postgres" || s.dialect == "sqlite" {
		packedArg, revisionArg = []byte(packed), []byte(revision)
	}
	err := s.db.QueryRowContext(ctx, `SELECT workspace_key,field,record_key FROM workspace_metadata_records
		WHERE field IN ('documents','trash') AND (workspace_key>? OR
			(workspace_key=? AND (field>? OR (field=? AND record_key>?))))
		AND (`+contains("data")+` OR `+contains("data")+`) ORDER BY workspace_key,field,record_key LIMIT 1`,
		after.workspace, after.workspace, after.field, after.field, after.id, packedArg, revisionArg).Scan(&row.workspace, &row.field, &row.id)
	return row, err
}

func (row documentUnpackRow) source() (table, column, predicate string, args []any) {
	if row.event {
		return "domain_events", "previous_values", "id=?", []any{row.id}
	}
	return "workspace_metadata_records", "data", "workspace_key=? AND field=? AND record_key=?",
		[]any{row.workspace, row.field, row.id}
}

func (s *SQLiteStore) unpackDocumentRow(ctx context.Context, row documentUnpackRow, check bool, limits documentUnpackLimits) (bool, error) {
	var tx *sqlTx
	var err error
	if check {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	} else {
		var release func()
		tx, release, err = s.beginDocumentCheckpointWrite(ctx)
		if release != nil {
			defer release()
		}
	}
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if !check && s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, `SELECT `+documentCheckpointPostgresCommit); err != nil {
			return false, err
		}
	}
	table, column, predicate, args := row.source()
	data, lock := column, ""
	switch {
	case s.dialect == "sqlite":
		data = "CAST(" + data + " AS BLOB)"
	case row.event && s.dialect == "postgres":
		data = "convert_to(" + data + ",'UTF8')"
	case row.event && s.dialect == "mysql":
		data = "CAST(" + data + " AS BINARY)"
	}
	if !check && s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var size int64
	if err := tx.QueryRowContext(ctx, `SELECT LENGTH(`+data+`) FROM `+table+` WHERE `+predicate+lock, args...).Scan(&size); err != nil {
		return false, err
	}
	spool, err := newRecordSpool(true)
	if err != nil {
		return false, err
	}
	defer spool.Close()
	if err := spool.checkAppend(size); err != nil {
		return false, err
	}
	for offset := int64(0); offset < size; {
		var raw []byte
		width := min(int64(documentUnpackChunkBytes), size-offset)
		if err := tx.QueryRowContext(ctx, `SELECT SUBSTR(`+data+`,?,?) FROM `+table+` WHERE `+predicate,
			append([]any{offset + 1, width}, args...)...).Scan(&raw); err != nil {
			return false, err
		}
		if int64(len(raw)) != width {
			return false, io.ErrUnexpectedEOF
		}
		if _, err := spool.Write(raw); err != nil {
			return false, err
		}
		offset += width
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	p := documentUnpackPlan{ctx: ctx, tx: tx, owner: owner, workspace: row.workspace, check: check, limits: limits}
	object, err := p.record(row, legacySessionSpoolPart(spool))
	if err != nil || object == nil {
		return false, err
	}
	if check {
		return true, nil
	}
	if row.workspace == "" {
		return false, errors.New("packed document body has no installed workspace")
	}
	stage, err := p.beginStage()
	if err != nil {
		return false, err
	}
	if err := p.writeObject(stage, object); err != nil {
		return false, err
	}
	if err := stage.flush(true); err != nil {
		return false, err
	}
	value, err := stage.value()
	if err != nil {
		return false, err
	}
	if !row.event {
		switch s.dialect {
		case "sqlite":
			value = "CAST(" + value + " AS BLOB)"
		case "mysql":
			value = "CAST(" + value + " AS BINARY)"
		case "postgres":
			value = "convert_to(" + value + ",'UTF8')"
		}
	}
	restoreSearch, err := pauseDocumentUnpackPostgresSearch(ctx, tx, row)
	if err != nil {
		return false, err
	}
	var result sql.Result
	if row.event {
		result, err = tx.ExecContext(ctx, `UPDATE domain_events SET previous_values=(SELECT `+value+
			` FROM bounded_metadata_write_stage WHERE operation_id=?) WHERE id=?`, stage.id, row.id)
	} else {
		result, err = tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=(SELECT `+value+
			` FROM bounded_metadata_write_stage WHERE operation_id=?) WHERE workspace_key=? AND field=? AND record_key=?`,
			stage.id, row.workspace, row.field, row.id)
	}
	if err != nil {
		return false, err
	}
	if restoreSearch != nil {
		if err := restoreSearch(); err != nil {
			return false, err
		}
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, errors.Join(errors.New("document unpack could not install the full row"), err)
	}
	var installedSize int64
	if err := tx.QueryRowContext(ctx, `SELECT LENGTH(`+data+`) FROM `+table+` WHERE `+predicate, args...).Scan(&installedSize); err != nil {
		return false, err
	}
	if installedSize != stage.written {
		return false, errors.New("document unpack installed an incomplete row")
	}
	if err := stage.close(); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func pauseDocumentUnpackPostgresSearch(ctx context.Context, tx *sqlTx, row documentUnpackRow) (func() error, error) {
	if tx.dialect != "postgres" || row.field != "documents" {
		return nil, nil
	}
	var mode string
	err := tx.QueryRowContext(ctx, `SELECT tgenabled FROM pg_trigger
		WHERE tgrelid='workspace_metadata_records'::regclass AND tgname='metadata_records_search_sync'`).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) || err == nil && mode != "O" && mode != "A" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The packed writer already installed the search text. The trigger
	// reparses the full body for every search field, so keep that index
	// through the format-only update. A rollback restores the trigger.
	const alter = `ALTER TABLE workspace_metadata_records `
	const name = `TRIGGER metadata_records_search_sync`
	if _, err := tx.ExecContext(ctx, alter+`DISABLE `+name); err != nil {
		return nil, fmt.Errorf("pause PostgreSQL search trigger for unpack: %w", err)
	}
	return func() error {
		enable := `ENABLE `
		if mode == "A" {
			enable += `ALWAYS `
		}
		_, err := tx.ExecContext(ctx, alter+enable+name)
		return err
	}, nil
}

type documentUnpackStage struct {
	ctx     context.Context
	tx      *sqlTx
	id      string
	buffer  []byte
	chunks  int
	written int64
	packet  int
}

func (p documentUnpackPlan) beginStage() (*documentUnpackStage, error) {
	id := idgen.New("unpack")
	if _, err := p.tx.ExecContext(p.ctx, `INSERT INTO bounded_metadata_write_stage(operation_id,data,content) VALUES(?,'','')`, id); err != nil {
		return nil, err
	}
	return &documentUnpackStage{ctx: p.ctx, tx: p.tx, id: id, buffer: make([]byte, 0, p.limits.chunk), packet: p.limits.packet}, nil
}

func (s *documentUnpackStage) value() (string, error) {
	if s.tx.dialect == "postgres" {
		// The aggregate reads each chunk into one growing buffer.
		return `(SELECT COALESCE(string_agg(chunk,'' ORDER BY seq),'') FROM bounded_metadata_write_chunks
			WHERE operation_id=bounded_metadata_write_stage.operation_id AND part=0)`, nil
	}
	return metadataSQLStageColumnValue(0, s.chunks)
}

func (s *documentUnpackStage) close() error {
	if _, err := s.tx.ExecContext(s.ctx, `DELETE FROM bounded_metadata_write_chunks WHERE operation_id=?`, s.id); err != nil {
		return err
	}
	_, err := s.tx.ExecContext(s.ctx, `DELETE FROM bounded_metadata_write_stage WHERE operation_id=?`, s.id)
	return err
}

func (s *documentUnpackStage) Write(raw []byte) (int, error) {
	size := len(raw)
	for len(raw) > 0 {
		n := min(len(raw), cap(s.buffer)-len(s.buffer))
		s.buffer = append(s.buffer, raw[:n]...)
		raw = raw[n:]
		if len(s.buffer) == cap(s.buffer) {
			if err := s.flush(false); err != nil {
				return size - len(raw), err
			}
		}
	}
	return size, nil
}

func (s *documentUnpackStage) flush(final bool) error {
	n, err := metadataSQLStageUTF8Prefix(s.buffer, final)
	if err != nil || n == 0 {
		return err
	}
	// MySQL bounds the result of CONCAT as well as a protocol packet.
	// Leave room for the journal's row comparison and protocol overhead.
	if s.packet > 0 && s.written+int64(n)+4096 >= int64(s.packet) {
		return fmt.Errorf("document unpack needs more than %d bytes of MySQL max_allowed_packet", s.packet)
	}
	chunk := "?"
	if s.tx.dialect == "mysql" {
		chunk = "CONVERT(CAST(? AS BINARY) USING utf8mb4)"
	}
	if _, err := s.tx.ExecContext(s.ctx, `INSERT INTO bounded_metadata_write_chunks(operation_id,part,seq,chunk) VALUES(?,0,?,`+chunk+`)`,
		s.id, s.chunks, string(s.buffer[:n])); err != nil {
		return err
	}
	s.chunks++
	s.written += int64(n)
	copy(s.buffer, s.buffer[n:])
	s.buffer = s.buffer[:len(s.buffer)-n]
	return nil
}

type documentUnpackObject struct {
	fields map[string]legacySessionJSONPart
	body   *domain.ContentRef
	nested map[string]func(io.Writer) error
}

type documentUnpackPlan struct {
	ctx       context.Context
	tx        *sqlTx
	owner     *ResourceRead
	workspace string
	check     bool
	limits    documentUnpackLimits
}

func (p documentUnpackPlan) record(row documentUnpackRow, part legacySessionJSONPart) (*documentUnpackObject, error) {
	fields, err := legacySessionJSONObject(p.ctx, p.owner, part)
	if err != nil {
		return nil, err
	}
	if row.field != "trash" && !strings.HasPrefix(row.field, "trash.") {
		return p.document(fields)
	}
	if kind := fields["resourceType"]; kind.size != 0 {
		var name string
		if err := documentUnpackReadHeader(kind, &name); err != nil || name != "document" {
			return nil, err
		}
	}
	payload, ok := fields["payload"]
	if !ok {
		return nil, nil
	}
	document, err := legacySessionJSONObject(p.ctx, p.owner, payload)
	if err != nil {
		return nil, err
	}
	child, err := p.document(document)
	if err != nil || child == nil {
		return nil, err
	}
	return &documentUnpackObject{fields: fields, nested: map[string]func(io.Writer) error{
		"payload": func(w io.Writer) error { return p.writeObject(w, child) },
	}}, nil
}

func (p documentUnpackPlan) document(fields map[string]legacySessionJSONPart) (*documentUnpackObject, error) {
	object := &documentUnpackObject{fields: fields}
	if part, ok := fields[packedDocumentMarker]; ok {
		var ref domain.ContentRef
		if err := documentUnpackReadHeader(part, &ref); err != nil || !packedDocumentRef(ref.Key) {
			return nil, ErrMetadataRecordQuery
		}
		delete(fields, packedDocumentMarker)
		object.body = &ref
	}
	if part, ok := fields["revisions"]; ok {
		items, err := legacySessionJSONArray(p.ctx, p.owner, part)
		if err != nil {
			return nil, err
		}
		converted := map[int]*documentUnpackObject{}
		for i, item := range items {
			revision, err := p.revision(item)
			if err != nil {
				return nil, err
			}
			if revision != nil {
				converted[i] = revision
			}
		}
		if len(converted) != 0 {
			object.nested = map[string]func(io.Writer) error{"revisions": func(w io.Writer) error {
				if _, err := io.WriteString(w, "["); err != nil {
					return err
				}
				for i, item := range items {
					if i != 0 {
						if _, err := io.WriteString(w, ","); err != nil {
							return err
						}
					}
					if revision := converted[i]; revision != nil {
						if err := p.writeObject(w, revision); err != nil {
							return err
						}
					} else if _, err := io.Copy(w, item.reader()); err != nil {
						return err
					}
				}
				_, err := io.WriteString(w, "]")
				return err
			}}
		}
	}
	if object.body == nil && len(object.nested) == 0 {
		return nil, nil
	}
	return object, nil
}

func (p documentUnpackPlan) revision(part legacySessionJSONPart) (*documentUnpackObject, error) {
	if part.size == 4 {
		return nil, nil // null revision
	}
	fields, err := legacySessionJSONObject(p.ctx, p.owner, part)
	if err != nil || fields[offloadMarker].size == 0 {
		return nil, err
	}
	var marker map[string]json.RawMessage
	if err := documentUnpackReadHeader(fields[offloadMarker], &marker); err != nil {
		return nil, err
	}
	var ref domain.ContentRef
	if json.Unmarshal(marker["body"], &ref) != nil || !strings.HasPrefix(ref.Key, packedDocumentKey) {
		return nil, nil // inline, current-body alias, or a legacy offloaded revision
	}
	if !packedDocumentRef(ref.Key) || len(marker) != 1 {
		return nil, ErrMetadataRecordQuery
	}
	if !p.check {
		if p.workspace == "" {
			return nil, errors.New("packed document revision has no installed workspace")
		}
		ref, err = p.writeLegacyRevision(ref)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(domain.OffloadedContent{"body": ref})
		if err != nil {
			return nil, err
		}
		fields[offloadMarker] = legacySessionJSONPart{input: strings.NewReader(string(raw)), size: int64(len(raw))}
	}
	return &documentUnpackObject{fields: fields}, nil
}

// The previous release already supports a gzip body in metadata_blobs.
// Use that format so a document with many revisions still fits in one row.
func (p documentUnpackPlan) writeLegacyRevision(packed domain.ContentRef) (domain.ContentRef, error) {
	manifest, err := p.readBody(packed)
	if err != nil {
		return domain.ContentRef{}, err
	}
	ref := domain.ContentRef{Key: "document-revisions/unpack/" + strings.TrimPrefix(packed.Key, packedDocumentKey), Size: packed.Size}
	var stored int
	err = p.tx.QueryRowContext(p.ctx, `SELECT size FROM metadata_blobs WHERE workspace_key=? AND blob_key=? AND LENGTH(data)>0`,
		p.workspace, ref.Key).Scan(&stored)
	if err == nil {
		if stored != ref.Size {
			return domain.ContentRef{}, ErrMetadataRecordQuery
		}
		_, err := p.tx.ExecContext(p.ctx, `UPDATE metadata_blobs SET orphaned_at=0 WHERE workspace_key=? AND blob_key=? AND orphaned_at<>0`, p.workspace, ref.Key)
		return ref, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.ContentRef{}, err
	}
	stage, err := p.beginStage()
	if err != nil {
		return domain.ContentRef{}, err
	}
	zipped := gzip.NewWriter(hex.NewEncoder(stage))
	if err := manifest.writeTo(p.ctx, p.tx, p.workspace, zipped); err != nil {
		return domain.ContentRef{}, err
	}
	if err := zipped.Close(); err != nil {
		return domain.ContentRef{}, err
	}
	if err := stage.flush(true); err != nil {
		return domain.ContentRef{}, err
	}
	value, err := stage.value()
	if err != nil {
		return domain.ContentRef{}, err
	}
	data := "unhex(" + value + ")"
	if p.tx.dialect == "postgres" {
		data = "decode(" + value + ",'hex')"
	}
	_, err = p.tx.ExecContext(p.ctx, `INSERT INTO metadata_blobs(workspace_key,blob_key,size,data,created_at,orphaned_at)
		SELECT ?,?,?,`+data+`,?,0 FROM bounded_metadata_write_stage WHERE operation_id=?
		ON CONFLICT(workspace_key,blob_key) DO UPDATE SET data=excluded.data,size=excluded.size,orphaned_at=0`,
		p.workspace, ref.Key, ref.Size, time.Now().UnixMilli(), stage.id)
	if err != nil {
		return domain.ContentRef{}, err
	}
	var compressedSize int64
	if err := p.tx.QueryRowContext(p.ctx, `SELECT LENGTH(data) FROM metadata_blobs WHERE workspace_key=? AND blob_key=?`,
		p.workspace, ref.Key).Scan(&compressedSize); err != nil {
		return domain.ContentRef{}, err
	}
	if compressedSize != stage.written/2 {
		return domain.ContentRef{}, errors.New("document unpack installed an incomplete revision")
	}
	return ref, stage.close()
}

func (p documentUnpackPlan) readBody(ref domain.ContentRef) (packedDocumentManifest, error) {
	manifest, err := readPackedDocumentManifest(p.ctx, p.tx, p.workspace, ref.Key)
	if err != nil {
		return manifest, err
	}
	size, err := manifest.wireSize()
	if err != nil {
		return manifest, err
	}
	if size != ref.Size || len(manifest[0].Parts) == 0 {
		return manifest, ErrMetadataRecordQuery
	}
	return manifest, nil
}

func documentUnpackReadHeader(part legacySessionJSONPart, dst any) error {
	if part.size <= 0 || part.size > 4<<10 {
		return ErrMetadataRecordQuery
	}
	return json.NewDecoder(part.reader()).Decode(dst)
}

func (p documentUnpackPlan) writeObject(w io.Writer, object *documentUnpackObject) error {
	if _, err := io.WriteString(w, "{"); err != nil {
		return err
	}
	first := true
	field := func(name string) error {
		key, _ := json.Marshal(name)
		separator := ""
		if !first {
			separator = ","
		}
		first = false
		_, err := io.WriteString(w, separator+string(key)+":")
		return err
	}
	if object.body != nil {
		manifest, err := p.readBody(*object.body)
		if err != nil {
			return err
		}
		for i, name := range revisionBodyFields {
			delete(object.fields, name)
			if len(manifest[i].Parts) > 0 {
				if err := field(name); err != nil {
					return err
				}
				if err := manifest[i].writeTo(p.ctx, p.tx, p.workspace, w); err != nil {
					return err
				}
			}
		}
	}
	for _, name := range sortedKeys(object.fields) {
		if err := field(name); err != nil {
			return err
		}
		if write := object.nested[name]; write != nil {
			if err := write(w); err != nil {
				return err
			}
		} else if _, err := io.Copy(w, object.fields[name].reader()); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "}")
	return err
}
