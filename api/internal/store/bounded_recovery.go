package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

const metadataRecoveryPageRows = 32

type optimisticResidentReloadKey struct{}

var errResidentReloadRace = errors.New("resident reload raced with a newer installed generation")

// ErrWorkspaceReloadRace lets logs name a reload that gave up because the
// workspace changed during each of its attempts.
var ErrWorkspaceReloadRace = errResidentReloadRace

// Canonical policy projections remain admitted through their final consumer.
// This is separate from installed recovery, which must retain complete Teams.
type teamPolicyRowsRead struct {
	rows    []metadataCacheRow
	release func()
}

func (r *teamPolicyRowsRead) Close() {
	if r != nil && r.release != nil {
		r.rows = nil
		r.release()
		r.release = nil
	}
}

// Read only canonical Team policy fields within the caller's SQL snapshot.
// Installed recovery still retains complete Teams from its own source.
func (s *SQLiteStore) readTeamPolicyRows(ctx context.Context, tx *sqlTx, workspace string) (_ *teamPolicyRowsRead, err error) {
	if tx == nil || tx.database != s.db || tx.dialect != s.dialect {
		return nil, ErrMetadataRecordQuery
	}
	// The 12 MiB independent allowance covers retained <=256 KiB rows,
	// bounded headers and <=256 KiB raw pages, marshal's 6x escaping/growth
	// and temporary typed copies. Each row owns the projector's 4 MiB until encoded.
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 12<<20)
	if err != nil {
		return nil, err
	}
	result := &teamPolicyRowsRead{release: release}
	defer func() {
		if err != nil {
			result.Close()
		}
	}()
	byteLength, keyType := "LENGTH", "''"
	if s.dialect == "postgres" {
		byteLength = "OCTET_LENGTH"
	}
	keyLength, bodyLength := byteLength+"(record_key)", byteLength+"(data)"
	if s.dialect == "sqlite" {
		keyLength, bodyLength = "LENGTH(CAST(record_key AS BLOB))", "LENGTH(CAST(data AS BLOB))"
		keyType = "typeof(record_key)"
	}
	table := "workspace_metadata_records"
	if s.dialect == "mysql" {
		table += " FORCE INDEX (workspace_metadata_order_idx)"
	}
	preflight := `SELECT 1 FROM ` + table + ` WHERE workspace_key=? AND field='teams' AND ` + keyLength + `>191 LIMIT 1`
	args := []any{workspace}
	var invalid int
	if check := s.db.scanAuthorizationRow(ctx, tx, telemetry.AuthorizationTeam, telemetry.SQL, preflight, args, &invalid); check == nil {
		return nil, ErrMetadataRecordQuery
	} else if !errors.Is(check, sql.ErrNoRows) {
		return nil, check
	}
	last, lastOrder, started := any(""), 0, false
	for {
		where := "workspace_key=? AND field='teams'"
		args = []any{workspace}
		if started {
			where += " AND (collection_order>? OR (collection_order=? AND record_key>?))"
			args = append(args, lastOrder, lastOrder, last)
		}
		// Preserve the old column collation and SQLite TEXT/BLOB ordering.
		// The cursor and point read retain the physical SQLite storage class.
		pageArgs := append([]any{MetadataRecordPageMaxBytes / metadataRecoveryPageRows}, args...)
		query := `SELECT record_key,` + keyType + `,collection_order,` + bodyLength + `,CASE WHEN ` + bodyLength + `<=? THEN data ELSE NULL END FROM ` + table + ` WHERE ` + where + ` ORDER BY collection_order,record_key LIMIT 32`
		type header struct {
			key, storage string
			order        int
			size         int64
			raw          []byte
		}
		page := make([]header, 0, 32)
		err := s.db.visitAuthorizationRowsFrom(ctx, tx, telemetry.AuthorizationTeam, telemetry.SQL, query, pageArgs, func(rows *sql.Rows) error {
			var item header
			if err := rows.Scan(&item.key, &item.storage, &item.order, &item.size, &item.raw); err != nil {
				return err
			}
			// These are trusted physical SQL locators, not external record
			// requests. The preflight bounds bytes; preserve empty/NUL keys.
			if item.size < 0 {
				return ErrMetadataRecordQuery
			}
			page = append(page, item)
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return result, nil
		}
		used := metadataPageOverhead
		budget := newMetadataHydrationBudget()
		for _, item := range page {
			var input io.ReaderAt = &teamPolicyReaderAt{
				ctx: ctx, tx: tx, workspace: workspace, key: item.key,
				blob: s.dialect == "mysql" || item.storage == "blob", size: item.size,
			}
			if item.raw != nil {
				if int64(len(item.raw)) != item.size {
					return nil, io.ErrUnexpectedEOF
				}
				input = bytes.NewReader(item.raw)
			}
			projected, err := s.beginTeamProjection(ctx, MetadataArrayRecord{
				Reader: io.NewSectionReader(input, 0, item.size), EncodedBytes: item.size,
			})
			if err != nil {
				return nil, err
			}
			encoded, encodeErr := json.Marshal(projected.Team)
			projected.Close()
			if encodeErr != nil {
				return nil, encodeErr
			}
			cost := len(encoded) + len(item.key) + 128
			if cost > MetadataRecordPageMaxBytes-used {
				return nil, ErrMetadataPageBudget
			}
			used += cost
			if err := budget.consume(encoded); err != nil {
				return nil, err
			}
			result.rows = append(result.rows, metadataCacheRow{Field: "teams", Key: item.key, Order: item.order, Data: encoded})
		}
		tail := page[len(page)-1]
		last, lastOrder, started = tail.key, tail.order, true
		if s.dialect == "mysql" || tail.storage == "blob" {
			last = []byte(tail.key)
		}
	}
}

type teamPolicyReaderAt struct {
	ctx            context.Context
	tx             *sqlTx
	workspace, key string
	blob           bool
	size           int64
}

func (r *teamPolicyReaderAt) ReadAt(p []byte, offset int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if offset < 0 {
		return 0, ErrMetadataRecordQuery
	}
	if len(p) == 0 {
		return 0, nil
	}
	if offset >= r.size {
		return 0, io.EOF
	}
	n := 0
	key := any(r.key)
	if r.blob {
		key = []byte(r.key)
	}
	body := "data"
	if r.tx.dialect == "sqlite" {
		body = "CAST(data AS BLOB)"
	}
	for n < len(p) && offset+int64(n) < r.size {
		size := min(int64(metadataRecordChunkBytes), int64(len(p)-n), r.size-offset-int64(n))
		var chunk []byte
		err := r.tx.QueryRowContext(r.ctx, `SELECT SUBSTR(`+body+`,?,?) FROM workspace_metadata_records
			WHERE workspace_key=? AND field='teams' AND record_key=?`,
			offset+int64(n)+1, size, r.workspace, key).Scan(&chunk)
		if err != nil {
			return n, err
		}
		if int64(len(chunk)) != size {
			return n, io.ErrUnexpectedEOF
		}
		n += copy(p[n:], chunk)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// Catalog completion is necessary, but cannot certify an old writer's later
// changes. Verify trigger dirty keys and canonical/sidecar coverage together
// in the caller's snapshot before accepting residency.
//
// This is the admission audit. Only an admission pass runs it
// (validateResidentCoverage, metadata_backfill_audit.go). A write's own COLD
// publication relies on the indexed journal check (validateResidentJournal);
// stale reads' snapshot recoveries, journaled peer applies and other reloads
// add the indexed collection check (validateResidentCollections).
//
// Every probe is driven by keys. The workspace's canonical rows are visited
// once and each is checked by primary-key lookups in record_versions,
// metadata_catalog and metadata_catalog_collections. A canonical row then has
// its own catalog row (both tables are keyed by workspace, field and record
// key), so the catalog holds no orphan exactly when it holds as many rows of
// the workspace as the canonical table; both counts are index range scans.
// No probe joins from the catalog into the canonical table: on MySQL their
// key columns differ in character set, so such a join has no usable key and
// is planned as a scan of the canonical table per catalog row (EXPLAIN: ALL,
// "Range checked for each record").
func (s *SQLiteStore) validateResidentBackfill(ctx context.Context, tx *sqlTx, workspace string) error {
	if err := s.validateResidentJournal(ctx, tx, workspace); err != nil {
		return err
	}
	hint := ""
	if tx.dialect == "mysql" {
		// The probes need only keys. InnoDB's clustered index holds every
		// record body inline, so a secondary index (each holds the primary
		// key) is read instead: about 0.3 s rather than 3.4 s for 26k 4 KiB
		// records on a cold 128 MiB buffer pool.
		hint = " IGNORE INDEX (PRIMARY)"
	}
	var incomplete int
	err := tx.QueryRowContext(ctx, `SELECT
		CASE WHEN EXISTS(SELECT 1 FROM record_journal_dirty WHERE workspace_key=?) THEN 1 ELSE 0 END +
		CASE WHEN EXISTS(SELECT 1 FROM workspace_metadata_records r`+hint+` WHERE r.workspace_key=? AND (
			NOT EXISTS(SELECT 1 FROM record_versions v WHERE v.workspace_key=? AND v.field=r.field AND v.record_key=r.record_key AND v.deleted=0) OR
			NOT EXISTS(SELECT 1 FROM metadata_catalog c WHERE c.workspace_key=? AND c.field=r.field AND c.record_key=r.record_key) OR
			NOT EXISTS(SELECT 1 FROM metadata_catalog_collections p WHERE p.workspace_key=? AND p.field=r.field AND p.phase=2))) THEN 1 ELSE 0 END +
		CASE WHEN (SELECT COUNT(*) FROM metadata_catalog WHERE workspace_key=?)<>(SELECT COUNT(*) FROM workspace_metadata_records`+hint+` WHERE workspace_key=?) THEN 1 ELSE 0 END`,
		workspace, workspace, workspace, workspace, workspace, workspace, workspace).Scan(&incomplete)
	if err != nil {
		return err
	}
	if incomplete != 0 {
		return fmt.Errorf("%w: canonical records, catalog or old-writer repair is incomplete for %q", ErrBoundedMetadataCoverage, workspace)
	}
	return nil
}

// validateResidentJournal is the indexed part of validateResidentBackfill:
// the live record journal is authoritative and has no repair or dirty key
// pending for workspace in the caller's snapshot.
func (s *SQLiteStore) validateResidentJournal(ctx context.Context, tx *sqlTx, workspace string) error {
	if !s.RecordJournalReady() {
		return fmt.Errorf("%w: record journal is not authoritative", ErrBoundedMetadataCoverage)
	}
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		return fmt.Errorf("%w: record journal authority: %w", ErrBoundedMetadataCoverage, err)
	}
	return nil
}

func (s *SQLiteStore) scanResidentMetadataField(ctx context.Context, reader metadataReader, workspace, field string, stamp copyStamp, visit func([]metadataCacheRow) error) error {
	return s.scanResidentPolicyFields(ctx, reader, workspace, []string{field}, stamp, func(_ string, rows []metadataCacheRow) error {
		return visit(rows)
	})
}

// A fixed snapshot lets us reject invalid keys for the whole projection
// before transferring any of them. Keep per-field checks on moving reads.
func (s *SQLiteStore) scanResidentPolicyFields(ctx context.Context, reader metadataReader, workspace string, fields []string, stamp copyStamp, visit func(string, []metadataCacheRow) error) error {
	for _, field := range fields {
		if metadataResidencyFields()[field] != "policy" {
			return fmt.Errorf("%w: unregistered resident field %q", ErrBoundedMetadataCoverage, field)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, direct := reader.(*sqlTx)
	fixedSnapshot := direct && (tx.repeatableRead || tx.dialect == "sqlite")
	for i, field := range fields {
		if i == 0 || !fixedSnapshot {
			check := fields
			if !fixedSnapshot {
				check = fields[i : i+1]
			}
			if err := s.checkResidentPolicyKeys(ctx, reader, workspace, check); err != nil {
				return err
			}
		}
		if err := s.scanCheckedResidentField(ctx, reader, workspace, field, stamp, fixedSnapshot, nil, visit); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) invalidResidentKeysSQL(workspace string, fields []string) (string, []any) {
	clause, args := bindList("field", fields)
	args = append([]any{workspace}, args...)
	from := " FROM workspace_metadata_records WHERE workspace_key=? AND " + clause
	length := "LENGTH(record_key)"
	if s.dialect == "postgres" {
		length = "OCTET_LENGTH(record_key)"
	}
	query := "SELECT 1" + from + " AND " + length + ">191 LIMIT 1"
	if s.dialect == "sqlite" {
		// TEXT and BLOB can alias one cache key, but only within a field.
		query = "SELECT 1 WHERE EXISTS(SELECT 1" + from + " AND LENGTH(CAST(record_key AS BLOB))>191)" +
			" OR EXISTS(SELECT 1" + from + " GROUP BY field,CAST(record_key AS BLOB) HAVING COUNT(*)>1)"
		args = append(args, args...)
	}
	return query, args
}

func (s *SQLiteStore) checkResidentPolicyKeys(ctx context.Context, reader metadataReader, workspace string, fields []string) error {
	query, args := s.invalidResidentKeysSQL(workspace, fields)
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	invalid := rows.Next()
	readErr, closeErr := rows.Err(), rows.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return err
	}
	if invalid {
		return ErrMetadataRecordQuery
	}
	return nil
}

// Header pages never carry bodies. Only rows fitting the next byte-bounded
// page are fetched, with the same per-field ordering as the typed decoder.
func (s *SQLiteStore) scanCheckedResidentField(ctx context.Context, reader metadataReader, workspace, field string, stamp copyStamp, fixedSnapshot bool, first []residentPolicyHeader, visit func(string, []metadataCacheRow) error) error {
	keyOrder, keyBound, bodyLength := "record_key", "?", "LENGTH(data)"
	if s.dialect == "sqlite" {
		keyOrder, keyBound = "CAST(record_key AS BLOB)", "CAST(? AS BLOB)"
		bodyLength = "LENGTH(CAST(data AS BLOB))"
	}
	structOrder := field == "workspaceSettings"
	if structOrder && s.dialect == "postgres" {
		keyOrder = `record_key COLLATE "C"`
	}
	last, lastOrder, started := "", 0, false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		headers := first
		first = nil
		if headers == nil {
			where, args := "workspace_key=? AND field=?", []any{workspace, field}
			if started {
				if structOrder {
					where += " AND (collection_order>? OR (collection_order=? AND " + keyOrder + ">" + keyBound + "))"
					args = append(args, lastOrder, lastOrder, last)
				} else {
					where += " AND " + keyOrder + ">" + keyBound
					args = append(args, last)
				}
			}
			orderBy := keyOrder
			if structOrder {
				orderBy = "collection_order," + keyOrder
			}
			rows, err := reader.QueryContext(ctx, `SELECT record_key,collection_order,`+bodyLength+` FROM workspace_metadata_records WHERE `+where+` ORDER BY `+orderBy+` LIMIT ?`, append(args, metadataRecoveryPageRows)...)
			if err != nil {
				return err
			}
			headers = make([]residentPolicyHeader, 0, metadataRecoveryPageRows)
			for rows.Next() {
				var h residentPolicyHeader
				if err := rows.Scan(&h.key, &h.order, &h.size); err != nil {
					rows.Close()
					return err
				}
				if !validMetadataKey(RecordKey{field, h.key}) || h.size < 0 {
					rows.Close()
					return ErrMetadataRecordQuery
				}
				headers = append(headers, h)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		} else {
			for _, h := range headers {
				if !validMetadataKey(RecordKey{field, h.key}) || h.size < 0 {
					return ErrMetadataRecordQuery
				}
			}
		}
		if len(headers) == 0 {
			return nil
		}
		used, keys := metadataPageOverhead, []string{}
		for _, h := range headers {
			cost := h.size + len(h.key) + len(field) + 64
			if cost > MetadataRecordPageMaxBytes-used {
				if len(keys) == 0 {
					return ErrMetadataPageBudget
				}
				break
			}
			used += cost
			keys = append(keys, h.key)
		}
		batch := make([]metadataCacheRow, 0, len(keys))
		missing := []string{}
		for _, key := range keys {
			cacheKey := metadataResidentCacheKey{workspace, stamp.workspaceID, stamp.revision, field, key}
			if cached, ok := s.metadataResidency.cached(cacheKey); ok {
				batch = append(batch, cached)
			} else {
				missing = append(missing, key)
			}
		}
		hits := len(batch)
		if len(missing) > 0 {
			clause, values := bindList(keyOrder, missing)
			if s.dialect == "sqlite" {
				for index, key := range missing {
					values[index] = []byte(key)
				}
			}
			args := append([]any{MetadataRecordPageMaxBytes - metadataPageOverhead, workspace, field}, values...)
			rows, err := reader.QueryContext(ctx, `SELECT record_key,collection_order,`+bodyLength+`,CASE WHEN `+bodyLength+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+clause+` ORDER BY `+keyOrder, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				row, size := metadataCacheRow{Field: field}, 0
				if err := rows.Scan(&row.Key, &row.Order, &size, &row.Data); err != nil {
					rows.Close()
					return err
				}
				if row.Data == nil || len(row.Data) != size {
					rows.Close()
					return ErrMetadataPageBudget
				}
				batch = append(batch, row)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		if len(batch) != len(keys) {
			return ErrConcurrentWrite
		}
		budget := newMetadataHydrationBudget()
		used = metadataPageOverhead
		for _, row := range batch {
			used += len(row.Data) + len(row.Key) + len(row.Field) + 64
			if used > MetadataRecordPageMaxBytes {
				return ErrMetadataPageBudget
			}
			if err := budget.consume(row.Data); err != nil {
				return err
			}
		}
		// Validate the whole page before caching the SQL suffix. Hits
		// already moved to the LRU front and have private visitor copies.
		for _, row := range batch[hits:] {
			s.metadataResidency.cacheRow(metadataResidentCacheKey{workspace, stamp.workspaceID, stamp.revision, field, row.Key}, row)
		}
		// Repeated physical aliases can update the same typed struct field.
		// Apply them in the legacy decoder's order even on mixed cache hits.
		if structOrder {
			sortMetadataRecordRows(batch)
		}
		// Teams restore canonical order after decoding. Struct properties
		// already use canonical order because aliases can update one field.
		if err := visit(field, batch); err != nil {
			return err
		}
		// In this snapshot a short header page proves exhaustion only
		// when the byte limit left no rows for the next page.
		if len(headers) < metadataRecoveryPageRows && len(keys) == len(headers) && fixedSnapshot {
			return ctx.Err()
		}
		last, lastOrder, started = keys[len(keys)-1], headers[len(keys)-1].order, true
	}
}

func residentMetadataRoot(raw []byte) ([]byte, map[string]string, error) {
	return residentMetadataRootForPolicy(raw, false)
}

type rootRecordSelection struct {
	inline, required []string
	needsInstalled   *bool
	stream           *inlineRecordStream
}

func residentMetadataRootForPolicy(raw []byte, legacyInlineTeams bool) ([]byte, map[string]string, error) {
	return selectResidentRoot(raw, legacyInlineTeams, rootRecordSelection{})
}

func selectResidentRoot(raw []byte, legacyInlineTeams bool, selection rootRecordSelection) ([]byte, map[string]string, error) {
	if len(raw) > MetadataRecordPageMaxBytes || !metadataRootFieldsBounded(raw) {
		return nil, nil, ErrMetadataPageBudget
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, nil, err
	}
	shapes := map[string]string{}
	if err := json.Unmarshal(root[metadataCollectionsKey], &shapes); err != nil {
		return nil, nil, fmt.Errorf("%w: split metadata backfill is required", ErrBoundedMetadataCoverage)
	}
	for _, name := range selection.required {
		value := strings.TrimSpace(string(root[name]))
		if name == "documents" && shapes[name] != "array" || value != "" && value != "null" && value != "[]" {
			*selection.needsInstalled = true
		}
	}
	for name, shape := range shapes {
		mode, ok := metadataResidencyFields()[name]
		if !ok {
			return nil, nil, fmt.Errorf("%w: unknown collection %q", ErrBoundedMetadataCoverage, name)
		}
		if mode == "core" {
			return nil, nil, fmt.Errorf("%w: core field %q must remain inline", ErrBoundedMetadataCoverage, name)
		}
		if shape != "array" && shape != "map" && shape != "updates" {
			return nil, nil, ErrMetadataRecordQuery
		}
	}
	for name, value := range root {
		if name == metadataCollectionsKey {
			delete(root, name)
			continue
		}
		mode, known := metadataResidencyFields()[name]
		if !known {
			return nil, nil, fmt.Errorf("%w: unknown field %q", ErrBoundedMetadataCoverage, name)
		}
		trimmed := strings.TrimSpace(string(value))
		if shapes[name] == "" && len(trimmed) > 2 && (trimmed[0] == '[' || trimmed[0] == '{') && mode != "core" && mode != "records" {
			inline := false
			if legacyInlineTeams && name == "teams" {
				var items []json.RawMessage
				if err := json.Unmarshal(value, &items); err != nil {
					return nil, nil, err
				}
				seen := map[string]bool{}
				for _, item := range items {
					var entity struct {
						ID string `json:"id"`
					}
					if json.Unmarshal(item, &entity) != nil || entity.ID == "" || len(entity.ID) > 191 || seen[entity.ID] {
						inline = true
						break
					}
					seen[entity.ID] = true
				}
			}
			if !inline {
				return nil, nil, fmt.Errorf("%w: unsplit field %q", ErrBoundedMetadataCoverage, name)
			}
		}
		if mode != "core" && mode != "policy" && !(shapes[name] == "" && slices.Contains(selection.inline, name)) {
			delete(root, name)
		}
	}
	encoded, err := json.Marshal(root)
	return encoded, shapes, err
}

func (s *SQLiteStore) readResidentWorkspace(ctx context.Context, tx *sqlTx, workspace string) (domain.Bootstrap, copyStamp, int, error) {
	return s.readResidentWorkspaceAdmitted(ctx, tx, workspace, nil)
}

func (s *SQLiteStore) readResidentWorkspaceAdmitted(ctx context.Context, tx *sqlTx, workspace string, reserve func(uint64) error) (domain.Bootstrap, copyStamp, int, error) {
	return s.readResidentWorkspacePolicy(ctx, tx, workspace, reserve, false)
}

// The parent remains complete through the read-rows phase. Milestone
// rows remain outside the top-level collections even after compaction.
// The logical reader expands them, the policy projection excludes them.
// Only widen the physical coverage predicate, never the manifest or the
// set of fields to hydrate. The phase lookup is uncorrelated and shares
// the recovery snapshot, including when publication borrows the root.
func recoveryRecordFields(dialect, workspace string, shapes map[string]string) (string, []any) {
	names := make([]string, 0, len(shapes))
	for name := range shapes {
		names = append(names, name)
	}
	slices.Sort(names)
	clause, args := bindList("field", names)
	if shapes["projects"] != "array" {
		return clause, args
	}
	mirror := "field=?"
	args = append(args, projectMilestoneField)
	if dialect == "mysql" {
		mirror = "CAST(field AS BINARY)=? AND CAST(workspace_key AS BINARY)=?"
		args = append(args, workspace)
	}
	clause += " OR (" + mirror + ` AND EXISTS (
		SELECT 1 FROM workspace_states w JOIN project_split_state p ON p.workspace_id=w.workspace_id
		WHERE w.workspace_key=? AND p.phase IN (?,?,?,?,?)))`
	return clause, append(args, workspace, projectSplitDualWrite, projectSplitBackfill, projectSplitReadRows, projectSplitCompact, projectSplitComplete)
}

// When fields are selected for a SQL point read, auxiliary indexes and
// unrelated collections are outside that read's authority.
func (s *SQLiteStore) readResidentWorkspacePolicy(ctx context.Context, tx *sqlTx, workspace string, reserve func(uint64) error, legacyInlineTeams bool, fieldsOnly ...string) (domain.Bootstrap, copyStamp, int, error) {
	return s.readSelectedWorkspacePolicy(ctx, tx, workspace, reserve, legacyInlineTeams, rootRecordSelection{}, fieldsOnly...)
}

func (s *SQLiteStore) readSelectedWorkspacePolicy(ctx context.Context, tx *sqlTx, workspace string, reserve func(uint64) error, legacyInlineTeams bool, selection rootRecordSelection, fieldsOnly ...string) (domain.Bootstrap, copyStamp, int, error) {
	var data domain.Bootstrap
	var stamp copyStamp
	if err := ctx.Err(); err != nil {
		return data, stamp, 0, err
	}
	var raw []byte
	var size int
	bodyLength := "LENGTH(data)"
	if s.dialect == "sqlite" {
		bodyLength = "LENGTH(CAST(data AS BLOB))"
	}
	query := "SELECT " + metadataStampColumns + "," + bodyLength + ",CASE WHEN " + bodyLength + "<=? THEN data ELSE NULL END"
	args := []any{workspace, cacheKindMetadata, MetadataRecordPageMaxBytes}
	dest := []any{&stamp.workspaceID, &stamp.revision, &size, &raw}
	// On a fixed snapshot both issue policy and session settings can
	// check key bounds with the root, before transferring any keys.
	preflight := (tx.repeatableRead || tx.dialect == "sqlite") &&
		(slices.Equal(fieldsOnly, []string{"workspaceSettings"}) ||
			slices.Equal(fieldsOnly, []string{"teams", "teamSettings", "workspaceSettings"}))
	var invalid int
	if preflight {
		probe, values := s.invalidResidentKeysSQL(workspace, fieldsOnly)
		query += ",CASE WHEN EXISTS(" + probe + ") THEN 1 ELSE 0 END"
		args = append(args, values...)
		dest = append(dest, &invalid)
	}
	query += " FROM workspace_states WHERE workspace_key=?"
	if err := tx.QueryRowContext(ctx, query, append(args, workspace)...).Scan(dest...); err != nil {
		return data, stamp, 0, err
	}
	var root []byte
	var shapes map[string]string
	var err error
	if size > MetadataRecordPageMaxBytes {
		root, shapes, err = s.readSelectedInlineRoot(ctx, tx, workspace, size, legacyInlineTeams, selection)
		// Only the projection is decoded; unrelated inline record bodies are
		// structurally validated using fixed-size SQL reads.
		raw = root
	} else if raw == nil {
		return data, stamp, 0, ErrMetadataPageBudget
	}
	if err != nil {
		return data, stamp, 0, err
	}
	if reserve != nil {
		// A page-sized root uses the original map decoder. A larger root
		// has already streamed unrelated fields out of this projection.
		budget := metadataHydrationBudget{bytes: len(raw), work: metadataWorkBytes()}
		if err := budget.consume(raw); err != nil {
			return data, stamp, 0, err
		}
		if err := reserve(uint64(metadataWorkBytes() - budget.work)); err != nil {
			return data, stamp, 0, err
		}
	}
	if root == nil {
		root, shapes, err = selectResidentRoot(raw, legacyInlineTeams, selection)
		if err != nil {
			return data, stamp, 0, err
		}
	}
	if len(fieldsOnly) == 0 {
		clause, values := recoveryRecordFields(tx.dialect, workspace, shapes)
		var unknown string
		err = tx.QueryRowContext(ctx, `SELECT field FROM workspace_metadata_records WHERE workspace_key=? AND NOT (`+clause+`) ORDER BY field,record_key LIMIT 1`, append([]any{workspace}, values...)...).Scan(&unknown)
		if err == nil {
			return data, stamp, 0, fmt.Errorf("%w: canonical field %q is outside the collection manifest", ErrBoundedMetadataCoverage, unknown)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return data, stamp, 0, err
		}
		if s.metadataResidency.requireCoverage {
			if err := s.validateResidentCoverage(ctx, tx, workspace); err != nil {
				return data, stamp, 0, err
			}
		}
	} else {
		var missing []string
		for _, field := range fieldsOnly {
			if shapes[field] == "" {
				missing = append(missing, field)
			}
		}
		if len(missing) > 0 {
			clause, args := bindList("field", missing)
			var found int
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND `+clause+` LIMIT 1`, append([]any{workspace}, args...)...).Scan(&found)
			if err == nil {
				return data, stamp, 0, ErrBoundedMetadataCoverage
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return data, stamp, 0, err
			}
		}
	}
	cost, err := metadataResidentCost(root)
	if err != nil {
		return data, stamp, 0, err
	}
	if reserve != nil {
		if err := reserve(uint64(cost) + uint64(reflect.TypeFor[domain.Bootstrap]().Size())*2 + 128); err != nil {
			return data, stamp, 0, err
		}
	}
	if err := json.Unmarshal(root, &data); err != nil {
		return data, stamp, 0, err
	}
	if data.Workspace.ID != stamp.workspaceID {
		return data, stamp, 0, ErrMetadataRecordQuery
	}
	inlineTeams := len(data.Teams)
	fields := []string{}
	for name, mode := range metadataResidencyFields() {
		if mode == "policy" && shapes[name] != "" && (len(fieldsOnly) == 0 || slices.Contains(fieldsOnly, name)) {
			fields = append(fields, name)
		}
	}
	slices.Sort(fields)
	type teamOrder struct {
		key          string
		order, index int
	}
	teamOrders := []teamOrder{}
	visit := func(field string, rows []metadataCacheRow) error {
		for _, row := range rows {
			rowCost, err := metadataResidentCost(row.Data)
			if err != nil {
				return err
			}
			if rowCost > s.metadataResidency.policyLimit-cost {
				return ErrMetadataWorkBudget
			}
			cost += rowCost
			if reserve != nil {
				if err := reserve(metadataPolicyRowWork(row, rowCost)); err != nil {
					return err
				}
			}
			if err := appendResidentMetadataRow(&data, row, shapes[field]); err != nil {
				return err
			}
			if field == "teams" {
				teamOrders = append(teamOrders, teamOrder{row.Key, row.Order, len(data.Teams) - inlineTeams - 1})
			}
		}
		return nil
	}
	if preflight {
		// The missing-field check above already rejected any rows outside
		// the manifest. The remaining fields were checked by this same tx.
		if err := ctx.Err(); err != nil {
			return data, stamp, 0, err
		}
		if invalid != 0 {
			return data, stamp, 0, ErrMetadataRecordQuery
		}
		heads, err := issuePolicyHeaders(ctx, tx, workspace, fields)
		if err != nil {
			return data, stamp, 0, err
		}
		for i, field := range fields {
			var first []residentPolicyHeader
			if heads != nil {
				first = heads.pages[i][:heads.count[i]]
			}
			if err := s.scanCheckedResidentField(ctx, tx, workspace, field, stamp, true, first, visit); err != nil {
				return data, stamp, 0, err
			}
		}
	} else if err := s.scanResidentPolicyFields(ctx, tx, workspace, fields, stamp, visit); err != nil {
		return data, stamp, 0, err
	}
	// The typed decoder keeps inline Teams first, then appends split rows in
	// canonical order. Reorder only that suffix, without a second Team slice.
	slices.SortStableFunc(teamOrders, func(a, b teamOrder) int {
		if a.order < b.order {
			return -1
		}
		if a.order > b.order {
			return 1
		}
		return strings.Compare(a.key, b.key)
	})
	for index := range teamOrders {
		if teamOrders[index].index == index {
			continue
		}
		saved := data.Teams[inlineTeams+index]
		for current := index; ; {
			from := teamOrders[current].index
			teamOrders[current].index = current
			if from == index {
				data.Teams[inlineTeams+current] = saved
				break
			}
			data.Teams[inlineTeams+current] = data.Teams[inlineTeams+from]
			current = from
		}
	}
	if reserve != nil {
		if err := reserveMetadataPolicyDirectory(ctx, data, reserve); err != nil {
			return data, stamp, 0, err
		}
	}
	domain.RebuildTeamDirectory(&data)
	return data, stamp, cost, nil
}

func appendResidentMetadataRow(data *domain.Bootstrap, row metadataCacheRow, shape string) error {
	value := reflect.ValueOf(data).Elem()
	for _, field := range persistedMetadataFields() {
		if field.name != row.Field {
			continue
		}
		target := value.Field(field.index)
		switch {
		case shape == "array" && target.Kind() == reflect.Slice:
			item := reflect.New(target.Type().Elem())
			if err := json.Unmarshal(row.Data, item.Interface()); err != nil {
				return err
			}
			target.Set(reflect.Append(target, item.Elem()))
			return nil
		case shape == "map" && target.Kind() == reflect.Map && target.Type().Key().Kind() == reflect.String:
			if target.IsNil() {
				target.Set(reflect.MakeMap(target.Type()))
			}
			item := reflect.New(target.Type().Elem())
			if err := json.Unmarshal(row.Data, item.Interface()); err != nil {
				return err
			}
			target.SetMapIndex(reflect.ValueOf(row.Key).Convert(target.Type().Key()), item.Elem())
			return nil
		case shape == "map" && target.Kind() == reflect.Struct:
			known := false
			for i := 0; i < target.NumField(); i++ {
				name, _, _ := strings.Cut(target.Type().Field(i).Tag.Get("json"), ",")
				if name == row.Key || strings.EqualFold(name, row.Key) {
					known = true
					break
				}
			}
			if !known {
				return fmt.Errorf("%w: unknown policy field %s/%s", ErrBoundedMetadataCoverage, row.Field, row.Key)
			}
			encoded, err := json.Marshal(map[string]json.RawMessage{row.Key: row.Data})
			if err != nil {
				return err
			}
			// Keep the original property spelling: encoding/json chooses its
			// exact-name match first and its own folded-name match otherwise.
			return json.Unmarshal(encoded, target.Addr().Interface())
		}
		return fmt.Errorf("%w: invalid resident shape %s/%s", ErrMetadataRecordQuery, row.Field, shape)
	}
	return fmt.Errorf("%w: unknown resident field %s", ErrBoundedMetadataCoverage, row.Field)
}

// Startup and private views have no concurrent publishers. A live reload
// passes its normal queue admission and takes writeMu only after commit.
func (s *SQLiteStore) loadResidentWorkspaces(ctx context.Context, lock ...func(context.Context) error) error {
	// Admission: every workspace this pass installs is audited in full.
	ctx = withMetadataBackfillAudit(metadataLogicalUnpinnedContext(ctx))
	r := s.metadataResidency
	ctx, release, err := r.work.acquire(ctx, metadataPolicyBytes+2<<20)
	if err != nil {
		return err
	}
	defer release()
	var base *residentCatalogBase
	if len(lock) != 0 {
		var finish func()
		base, finish, err = s.captureCatalogBase(ctx)
		if err != nil {
			return err
		}
		defer finish()
	}
	// Read local defaults before taking a SQL connection. A legacy writer
	// may hold mu while waiting for that very connection.
	s.mu.RLock()
	lastWorkspace, viewer := s.lastWorkspaceKey, s.viewer
	initial := len(s.workspaces) == 0
	s.mu.RUnlock()
	r.mu.Lock()
	buildLogical := r.requireCoverage || len(r.logical) != 0
	viewerCost := r.policy[""]
	beforeMarks := r.markSequence
	r.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	workspaces, costs := map[string]domain.Bootstrap{}, map[string]int{}
	stamps, heads := map[string]copyStamp{}, map[string]int64{}
	sources := map[string]*metadataLogicalSource{}
	defer func() {
		for _, source := range sources {
			source.Release()
		}
	}()
	states := map[string]*coldPublishState{}
	var reused *catalogProjectReuse
	if initial {
		var raw []byte
		var size int
		err := tx.QueryRowContext(ctx, `SELECT last_workspace_key,LENGTH(viewer),CASE WHEN LENGTH(viewer)<=? THEN viewer ELSE NULL END FROM account_state WHERE id=1`, MetadataRecordPageMaxBytes).Scan(&lastWorkspace, &size, &raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if raw == nil || size > MetadataRecordPageMaxBytes {
				return ErrMetadataPageBudget
			}
			cost, err := metadataResidentCost(raw)
			if err != nil {
				return err
			}
			costs[""] = cost
			// A live store can become empty after its last workspace is
			// deleted. Decoding into its shallow viewer copy must not mutate
			// the installed slices or timestamp before the catalog swap.
			viewer.AppScopes = slices.Clone(viewer.AppScopes)
			viewer.AppTeamIDs = slices.Clone(viewer.AppTeamIDs)
			if viewer.OutOfOfficeUntil != nil {
				until := *viewer.OutOfOfficeUntil
				viewer.OutOfOfficeUntil = &until
			}
			if err := json.Unmarshal(raw, &viewer); err != nil {
				return err
			}
		}
	} else {
		costs[""] = viewerCost
	}
	var workspaceCount int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_states`).Scan(&workspaceCount); err != nil {
		return err
	}
	if buildLogical && initial {
		if err := checkMetadataSourceBudget(workspaceCount); err != nil {
			return err
		}
	}
	last, started, total, loaded := "", false, 0, 0
	total = costs[""]
	for {
		query, args := `SELECT workspace_key FROM workspace_states`, []any{}
		if started {
			query += ` WHERE workspace_key>?`
			args = append(args, last)
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY workspace_key LIMIT 128`, args...)
		if err != nil {
			return err
		}
		keys := []string{}
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, key)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			break
		}
		for _, key := range keys {
			var data domain.Bootstrap
			var stamp copyStamp
			var cost int
			if buildLogical {
				stamp, err = readMetadataStamp(ctx, tx, key)
				if err != nil {
					return err
				}
				var source *metadataLogicalSource
				current, currentErr := s.retainMetadataLogicalSource(ctx, key)
				var reuse bool
				if currentErr == nil && !current.behind.Load() && current.Stamp() == stamp {
					reuse, reused, err = s.catalogProjectSource(ctx, tx, base, workspaceCount, key, stamp, current)
					if err != nil {
						current.Release()
						return fmt.Errorf("verify catalog source: %w", err)
					}
				}
				if reuse {
					source = current
					if s.metadataResidency.requireCoverage {
						err = s.validateResidentBackfill(ctx, tx, key)
					}
					if err == nil {
						data, cost, err = s.metadataLogicalPolicy(ctx, source)
					}
				} else {
					if current != nil {
						current.Release()
					}
					data, stamp, cost, source, err = s.readMetadataLogicalWorkspace(ctx, tx, key)
				}
				if err != nil {
					if source != nil {
						source.Release()
					}
					return fmt.Errorf("recover logical workspace: %w", err)
				}
				sources[key] = source
				if reused == nil {
					if state := s.coldPublishReloadState(ctx, tx, key, source); state != nil {
						states[key] = state
					}
				}
			} else {
				data, stamp, cost, err = s.readResidentWorkspace(ctx, tx, key)
				if err != nil {
					return fmt.Errorf("recover resident workspace: %w", err)
				}
			}
			if cost > s.metadataResidency.policyLimit-total {
				return metadataPolicyBudgetError(s.metadataResidency.policyLimit, total+cost, loaded+1, workspaceCount)
			}
			total += cost
			loaded++
			workspaces[key], costs[key] = data, cost
			stamps[key] = stamp
			if reused != nil {
				heads[key] = reused.head
			} else if heads[key], err = residentJournalHead(ctx, tx, data.Workspace.ID); err != nil {
				return err
			}
		}
		last, started = keys[len(keys)-1], true
	}
	if len(workspaces) == 0 {
		var legacy int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_state WHERE id=1`).Scan(&legacy); err != nil {
			return err
		}
		if legacy != 0 || strings.EqualFold(s.fixtureProfile, "test") {
			return fmt.Errorf("%w: seed or migrate legacy workspace state before bounded startup", ErrBoundedMetadataCoverage)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Legacy copy revisions certify complete metadata. Policy-only copies
	// leave them unknown so native record readers use canonical SQL records.
	if _, ok := workspaces[lastWorkspace]; !ok {
		lastWorkspace = firstWorkspaceKey(workspaces)
	}
	if viewer.ID == "" {
		viewer = workspaces[lastWorkspace].Viewer
		if viewer.ID == "" {
			viewer = bootstrapViewer()
		}
	}
	// The scan already accounted for every policy. Check the viewer
	// charge too, including the empty catalog and any invalid cost.
	total = 0
	for _, cost := range costs {
		if cost < 0 || cost > r.policyLimit-total {
			return ErrMetadataWorkBudget
		}
		total += cost
	}
	// Dropping a displaced generation may close its spool. Do it after
	// releasing all locks, including the writer queue.
	capacity := len(states)
	if base != nil {
		capacity += len(base.logical)
	}
	displaced := make([]*metadataLogicalSource, 0, capacity)
	defer func() {
		for _, source := range displaced {
			source.Release()
		}
	}()
	if base != nil {
		if err := lock[0](ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		// Compact reuse is limited to a single-workspace catalog. All
		// scanning has finished and the snapshot connection is closed.
		if reused != nil {
			if err := reused.boundary.checkProjectBoundary(ctx, s.db, reused.head); err != nil {
				if errors.Is(err, errColdPublishInexact) {
					return errResidentReloadRace
				}
				return err
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if base != nil && !base.unchanged(s) {
		return errResidentReloadRace
	}
	if reused != nil && !reused.installBoundary() {
		return errResidentReloadRace
	}
	s.workspaces, s.copyRevisions = workspaces, nil
	r.policy, r.policyBytes = costs, total
	r.stamps, r.applied = stamps, heads
	r.logical, sources = sources, r.logical
	// A missed commit need not acquire writeMu or change the old source.
	retired := func(key string) bool {
		old := sources[key]
		return r.logical[key] == nil || old != nil && old.Stamp().workspaceID != r.logical[key].Stamp().workspaceID
	}
	maps.DeleteFunc(r.documentDisplay, func(key string, _ *documentDisplayMemo) bool { return retired(key) })
	r.journalRepairFailed.Range(func(key, _ any) bool {
		if retired(key.(string)) {
			r.journalRepairFailed.Delete(key)
		}
		return true
	})
	r.unpublished.Range(func(k, value any) bool {
		key, mark := k.(string), value.(*unpublishedWrite)
		if retired(key) && mark.sequence <= beforeMarks {
			r.forgetWorkspaceMemos(key, sources[key] != nil)
		} else if r.logical[key] != nil && (sources[key] == nil || retired(key)) && !mark.passive {
			r.wakeRepair(key)
		}
		return true
	})
	s.lastWorkspaceKey, s.viewer = lastWorkspace, viewer
	displaced = retireCatalogPublications(r, sources, displaced)
	for key, state := range states {
		if previous := replaceKnownPublication(coldLabelCacheKey{r, key}, r.logical[key], state); previous != nil {
			displaced = append(displaced, previous)
		}
	}
	return nil
}

func (s *SQLiteStore) reloadResidentWorkspace(ctx context.Context, workspace string) error {
	return s.reloadResidentWorkspaceLogical(ctx, workspace, false)
}

// A preflight is only a hint. Check again under the writer lock, against
// the installed logical source itself. A policy-only stamp cannot certify it.
func (s *SQLiteStore) checkResidentMutationCopy(ctx context.Context, workspace string) error {
	r := s.metadataResidency
	if r == nil {
		return ErrBoundedMetadataCoverage
	}
	source, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	if errors.Is(err, ErrBoundedMetadataCoverage) {
		return errMutationCopyStale
	}
	if err != nil {
		return err
	}
	defer source.Release()
	readStamp := readMetadataStamp
	if r.requireCoverage {
		readStamp = readMetadataStampWithCoverage
	}
	stamp, err := readStamp(ctx, s.db, workspace)
	if err != nil {
		return PreWriteDatabaseError(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.logical[workspace] != source || source.Stamp() != stamp || source.behind.Load() {
		return errMutationCopyStale
	}
	return nil
}

func (r *metadataResidency) checkInstalledStamp(workspace string, stamp copyStamp) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	if source == nil || source.Stamp() != stamp || source.behind.Load() {
		return errMutationCopyStale
	}
	return nil
}

func (s *SQLiteStore) reloadResidentWorkspaceOptimistic(ctx context.Context, workspace string) (bool, error) {
	r := s.metadataResidency
	if r == nil || !r.requireCoverage {
		return false, nil
	}
	ctx = context.WithValue(ctx, optimisticResidentReloadKey{}, true)
	return true, s.reloadResidentWorkspaceLogical(ctx, workspace, false)
}

var lockedFullReloads, installOnlyFullReloads atomic.Int64

// reloadResidentWorkspaceLogical is reloadResidentWorkspace; logical also
// builds the installed logical source of a workspace a test view does not
// hold yet (a COLD rename's new key on a view that captured the old one).
func (s *SQLiteStore) reloadResidentWorkspaceLogical(ctx context.Context, workspace string, logical bool) error {
	return s.recoverResidentWorkspace(ctx, workspace, logical, nil)
}

func (s *SQLiteStore) recoverResidentWorkspace(ctx context.Context, workspace string, logical bool, retry *fullReloadRetry) error {
	ctx = trackMetadataWorkDemand(metadataLogicalUnpinnedContext(ctx))
	optimistic, _ := ctx.Value(optimisticResidentReloadKey{}).(bool)
	s.metadataResidency.mu.Lock()
	base := s.metadataResidency.logical[workspace]
	baseStamp, baseHead := s.metadataResidency.stamps[workspace], s.metadataResidency.applied[workspace]
	baseBehind := base != nil && base.behind.Load()
	hasLogical := base != nil || logical
	s.metadataResidency.mu.Unlock()
	if !s.metadataResidency.requireCoverage && !hasLogical {
		ctx, release, err := s.metadataResidency.work.acquire(ctx, metadataPolicyBytes+2<<20)
		if err != nil {
			return err
		}
		defer release()
		return s.reloadResidentPolicyWorkspace(ctx, workspace)
	}
	// The installed loader meters normalization separately. Own the actual
	// retained policy and directory before allocating their native values.
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	if hasLogical && !optimistic && s.reloadResidentWorkspaceFromKnown(ctx, workspace) {
		return nil
	}
	started := time.Now()
	trace := workspaceReloadTrace(ctx)
	var buildDone time.Time
	if optimistic && trace != nil {
		trace.FullAttempts++
		defer func() {
			if buildDone.IsZero() {
				buildDone = time.Now()
			}
			trace.FullBuild += buildDone.Sub(started)
		}()
	}
	markBuildPhase(ctx, "full.admit")
	ctx, releaseParser, err := s.metadataResidency.work.acquire(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer releaseParser()
	owner := &ResourceRead{store: s}
	defer owner.Close()
	markBuildPhase(ctx, "full.begin")
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	markBuildPhase(ctx, "full.check")
	storedStamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return err
	}
	if !optimistic {
		if current, err := s.retainMetadataLogicalSource(ctx, workspace); err == nil {
			exact := !current.behind.Load() && current.Stamp() == storedStamp && s.checkColdProjectReuse(ctx, tx, storedStamp) == nil
			current.Release()
			if exact {
				return tx.Commit()
			}
		}
	}
	var head int64
	var generation string
	var state *coldPublishState
	finish := func(image *metadataLogicalSource) error {
		var err error
		head, err = residentJournalHead(ctx, tx, image.Stamp().workspaceID)
		if err != nil {
			return err
		}
		generation, err = residentJournalGeneration(ctx, tx)
		if err != nil {
			return err
		}
		state = s.coldPublishReloadState(ctx, tx, workspace, image)
		if optimistic && peerInstall(ctx) && s.db.projectSplitReads.Load() && image.projectBoundary.Load() == nil {
			// A missing optional directory can still be safe before
			// compaction. After it, a revision cannot cover child rows.
			phase, err := s.coldProjectPhase(ctx, tx, image.Stamp())
			if err != nil {
				return err
			}
			if phase >= projectSplitCompact {
				return errResidentReloadRace
			}
		}
		return tx.Commit()
	}
	var older bool
	var finishRead func(*metadataLogicalSource) error
	if optimistic {
		finishRead = func(raw *metadataLogicalSource) error {
			if raw.Stamp() != storedStamp {
				return errResidentReloadRace
			}
			return finish(raw)
		}
	}
	data, stamp, cost, source, err := s.readLogicalWorkspaceWithFinish(ctx, tx, workspace, func(cost uint64) error {
		return owner.reserve(ctx, cost)
	}, finishRead)
	if err != nil {
		return err
	}
	defer func() {
		if source != nil {
			source.Release()
		}
	}()
	if data.Workspace.ID != stamp.workspaceID {
		return ErrMetadataRecordQuery
	}
	if !optimistic {
		if err := finish(source); err != nil {
			return err
		}
	}
	var expected *metadataLogicalSource
	if optimistic {
		if hook := residentReloadBeforeInstall.Load(); hook != nil {
			(*hook)()
		}
		markBuildPhase(ctx, "full.install-wait")
		buildDone = time.Now()
		if base != nil && baseStamp.workspaceID != "" && baseStamp.workspaceID != stamp.workspaceID && ctx.Value(settlingWriteKey{}) != nil {
			// A recreated key replaces only the previous owner's source.
			// Check its identity again inside the swap after the live probe.
			expected = base
		} else {
			err := s.writeMu.LockInstall(ctx, reloadInstallKey{workspace, stamp})
			if trace != nil {
				trace.InstallWait += time.Since(buildDone)
			}
			if err != nil {
				return err
			}
			defer s.writeMu.Unlock()
		}
		markBuildPhase(ctx, "full.install")
		var boundary *coldPublishState
		probe := ctx
		if peerInstall(ctx) {
			boundary = source.projectBoundary.Load()
			probe = s.db.withCriticalReads(ctx)
		}
		beforeCompact := peerInstall(ctx) && boundary == nil && s.db.projectSplitReads.Load()
		current, currentHead, currentGeneration, err := s.publicationStampAt(probe, workspace, data.Workspace.ID, boundary, head, beforeCompact)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		r := s.metadataResidency
		r.mu.Lock()
		winner := r.logical[workspace]
		policy, applied := r.stamps[workspace], r.applied[workspace]
		unchanged := winner == base && policy == baseStamp && applied == baseHead
		// A local writer may have installed while we were building. Its
		// receipt is only a lower bound, never evidence for the image.
		replaced := retry != nil && peerInstall(ctx) && base != nil && winner != nil && winner != base &&
			canRetryAfterLocalInstall(stamp, current, winner.committedStamp(), policy, applied, currentHead)
		behind := winner != nil && winner.behind.Load()
		r.mu.Unlock()
		// The SQL stamp certifies the image, as for an incremental build.
		// Comments and events can advance the journal without changing it.
		// Install the head this snapshot captured and leave the later records
		// to the next refresh, unless a local commit missed its installation.
		advanced := currentHead > head && behind == baseBehind
		// The last attempt still brings the copy forward (canInstallOlderBuild).
		older = unchanged && current != stamp && currentHead >= head && currentGeneration == generation && state != nil &&
			s.canInstallOlderBuild(ctx, workspace, base, baseBehind, state, head, current)
		if !older && (!unchanged || current != stamp || currentHead != head && !advanced || currentGeneration != generation) {
			if retry != nil && (unchanged || replaced) && base != nil && metadataStampPrecedes(stamp, current) &&
				currentHead > head && currentGeneration == generation && state != nil &&
				state.projectPhase == projectSplitComplete && state.generation == generation &&
				state.settledProjectJournal(head) && state.journal.head == head {
				// Transfer only the private, normalized source. The read transaction
				// is closed and the policy and parser leases end with this attempt.
				source.pinFenceState(workspace, state)
				if source.fenceState.Load() == state {
					retry.known = coldPublishKnown{source: source, state: state, buildOnly: true}
					retry.base, retry.stamp, retry.head = winner, policy, applied
					retry.behind, retry.floor = behind, current
					source = nil
				}
			}
			return errResidentReloadRace
		}
	}
	if err := s.swapResidentPolicy(workspace, data, stamp, head, cost, false, true, expected, source); err != nil {
		return err
	}
	if older {
		s.keepMissedCommit(workspace, base)
	}
	installed := source
	source = nil
	if state != nil {
		rememberInstalledPublication(coldLabelCacheKey{s.metadataResidency, workspace}, installed, state)
	}
	if base == nil {
		// The first snapshot settles only the mark its reader started with.
		mark, _ := s.metadataResidency.unpublished.Load(workspace)
		if m, _ := mark.(*unpublishedWrite); m != nil && m.absent && !m.passive && m != ctx.Value(settlingWriteKey{}) {
			s.metadataResidency.wakeRepair(workspace)
		}
	}
	// Only the optimistic path built outside writeMu. An incremental
	// refresh returned earlier, unless it fell back to this full build.
	if optimistic {
		installOnlyFullReloads.Add(1)
	} else {
		lockedFullReloads.Add(1)
	}
	residentReloadFulls.Add(1)
	residentReloadFullNanos.Add(int64(time.Since(started)))
	return nil
}

// Policy-only probes exercise the storage projection independently of the
// installed logical lifecycle. They cannot activate production coverage.
func (s *SQLiteStore) reloadResidentPolicyWorkspace(ctx context.Context, workspace string) error {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	data, stamp, cost, err := s.readResidentWorkspace(ctx, tx, workspace)
	if err != nil {
		return err
	}
	head, err := residentJournalHead(ctx, tx, data.Workspace.ID)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.installResidentPolicy(workspace, data, stamp, head, cost)
}

// Startup settings are projected inside the migration transaction. Its
// sampled revision orders the policy but does not certify the committed copy.
const stagedPolicyHead int64 = -1

func (s *SQLiteStore) installResidentPolicy(workspace string, data domain.Bootstrap, stamp copyStamp, head int64, cost int, sources ...*metadataLogicalSource) error {
	return s.installResidentPolicySource(workspace, data, stamp, head, cost, false, sources...)
}

func (s *SQLiteStore) installResidentPolicySource(workspace string, data domain.Bootstrap, stamp copyStamp, head int64, cost int, last bool, sources ...*metadataLogicalSource) error {
	return s.swapResidentPolicy(workspace, data, stamp, head, cost, last, false, nil, sources...)
}

// installConflictRefresh installs a conflict-refresh copy only while expected
// is still the installed generation for workspace.
func (s *SQLiteStore) installConflictRefresh(workspace string, data domain.Bootstrap, stamp copyStamp, cost int, expected, candidate *metadataLogicalSource) error {
	return s.swapResidentPolicy(workspace, data, stamp, 0, cost, false, false, expected, candidate)
}

// Only a verified SQL snapshot can clear a prior install's uncertainty.
// A writer supplies its private candidate and a commit for ordering.
func (s *SQLiteStore) swapResidentPolicy(workspace string, data domain.Bootstrap, stamp copyStamp, head int64, cost int, last, snapshot bool, expected *metadataLogicalSource, sources ...*metadataLogicalSource) error {
	if len(sources) > 1 {
		return ErrMetadataRecordQuery
	}
	s.mu.Lock()
	residency := s.metadataResidency
	residency.mu.Lock()
	current := residency.logical[workspace]
	if expected != nil && current != expected {
		residency.mu.Unlock()
		s.mu.Unlock()
		if snapshot {
			return errResidentReloadRace
		}
		if len(sources) == 1 {
			sources[0].Release()
		}
		return nil
	}
	// A record write can commit later and install first without a policy.
	// Keep its copy, but apply this commit's policy: policy writers hold
	// writeMu from commit to install, so no newer policy can be in place
	// under an unknown stamp. A policy without a source has no such order.
	newer := current != nil && metadataStampPrecedes(stamp, current.committedStamp())
	drop := len(sources) == 1 && preferExactMetadata(current, sources[0], stamp) ||
		metadataStampPrecedes(stamp, residency.stamps[workspace]) ||
		len(sources) == 0 && current != nil && (newer ||
			stamp == current.committedStamp() && (current.behind.Load() || current.Stamp() != stamp))
	// A migration sampled its stamp before commit. Even an intervening
	// exact install can predate that commit when the staged policy loses.
	if head == stagedPolicyHead && current != nil {
		current.behind.Store(true)
		residency.markUnpublishedLocked(workspace, unpublishedWrite{})
	}
	if drop {
		if len(sources) == 1 && markDroppedCommit(current, sources[0]) {
			residency.markUnpublishedLocked(workspace, unpublishedWrite{})
		}
		residency.mu.Unlock()
		s.mu.Unlock()
		if len(sources) == 1 {
			sources[0].Release()
		}
		return nil
	}
	total, err := boundedMetadataSize(residency.policyLimit, residency.policyBytes-residency.policy[workspace], cost)
	if err != nil {
		residency.mu.Unlock()
		s.mu.Unlock()
		return err
	}
	if residency.policy == nil {
		residency.policy = map[string]int{}
	}
	residency.policy[workspace], residency.policyBytes = cost, total
	s.workspaces[workspace] = data
	if last {
		s.lastWorkspaceKey = workspace
	}
	s.forgetCopyRevisionLocked(workspace)
	// Use the commit for ordering. The policy can only certify the
	// revision covered by the source from which it was projected.
	policyStamp := stamp
	if !snapshot && len(sources) == 1 && current != nil && current.Stamp().workspaceID == stamp.workspaceID &&
		(current.behind.Load() || stamp.revision >= 0 && current.committedStamp() == stamp && current.Stamp() != stamp) {
		sources[0].stampCommitted(stamp, false, true, sources[0].confirmed)
	}
	if newer || head == stagedPolicyHead || len(sources) == 1 && (sources[0].behind.Load() || sources[0].Stamp().revision < 0) {
		policyStamp.revision, head = -1, 0
	}
	residency.stamps[workspace], residency.applied[workspace] = policyStamp, head
	var previous *metadataLogicalSource
	if newer {
		// The kept copy may lack this commit. Only SQL holds both.
		current.behind.Store(true)
		residency.markUnpublishedLocked(workspace, unpublishedWrite{})
		previous = sources[0]
	} else if len(sources) == 1 {
		if residency.logical == nil {
			residency.logical = map[string]*metadataLogicalSource{}
		}
		previous = residency.logical[workspace]
		residency.logical[workspace] = sources[0]
		if !snapshot && (sources[0].behind.Load() || sources[0].Stamp().revision < 0 && residency.localRepair() != nil) {
			residency.markUnpublishedLocked(workspace, unpublishedWrite{})
		} else if previous == nil && !snapshot && s.SaveCatchUpPending(workspace) {
			residency.wakeRepair(workspace)
		}
	}
	residency.mu.Unlock()
	s.mu.Unlock()
	if previous != nil {
		previous.Release()
	}
	return nil
}

func residentJournalHead(ctx context.Context, tx *sqlTx, workspaceID string) (int64, error) {
	var head int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(head),0) FROM workspace_record_journal_heads WHERE workspace_id=?`, workspaceID).Scan(&head)
	return head, err
}

func residentJournalGeneration(ctx context.Context, tx *sqlTx) (string, error) {
	var enabled, capturing int
	var generation string
	if err := tx.QueryRowContext(ctx, `SELECT enabled,capturing,generation FROM record_journal_mode WHERE id=1`).Scan(&enabled, &capturing, &generation); err != nil {
		return "", err
	}
	if enabled != 1 || capturing != 1 {
		return "", nil
	}
	return generation, nil
}

// checkMetadataSourceBudget refuses a bounded start up front when the
// installed sources of every workspace cannot fit the source budget, rather
// than after recovering hundreds of workspaces.
func checkMetadataSourceBudget(workspaces int64) error {
	limit := metadataLogicalDescriptorCap()
	if workspaces < 0 || workspaces > (math.MaxInt64-metadataSourceReloadHeadroom)/metadataLogicalDescriptorBytes {
		return fmt.Errorf("%w: workspace count exceeds the supported FLOW_METADATA_SOURCE_BYTES range", ErrMetadataWorkBudget)
	}
	need := workspaces*metadataLogicalDescriptorBytes + metadataSourceReloadHeadroom
	used := metadataLogicalDescriptorsUsed.Load()
	if need > limit-used {
		recommended := need + min(used, math.MaxInt64-need)
		return fmt.Errorf("%w: %d workspaces need %d MiB of installed workspace sources (%d KiB each plus %d MiB for reloads), over FLOW_METADATA_SOURCE_BYTES (%d MiB); set FLOW_METADATA_SOURCE_BYTES to at least %d",
			ErrMetadataWorkBudget, workspaces, ceilMiB(need), metadataLogicalDescriptorBytes>>10, metadataSourceReloadHeadroom/metadataMiB, ceilMiB(limit), recommended)
	}
	return nil
}

// metadataPolicyBudgetError names the setting and estimates what every
// workspace needs from the ones recovered so far.
func metadataPolicyBudgetError(limit, used, loaded int, workspaces int64) error {
	estimate := int64(used)
	if loaded > 0 && workspaces > int64(loaded) {
		estimate = int64(used) / int64(loaded) * workspaces
	}
	return fmt.Errorf("%w: the resident policy of %d of %d workspaces takes %d MiB, over FLOW_METADATA_POLICY_BYTES (%d MiB); all %d need about %d MiB, so set FLOW_METADATA_POLICY_BYTES to at least %d",
		ErrMetadataWorkBudget, loaded, workspaces, ceilMiB(int64(used)), ceilMiB(int64(limit)), workspaces, ceilMiB(estimate), estimate+estimate/4)
}
