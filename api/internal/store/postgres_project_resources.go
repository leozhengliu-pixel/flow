package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"time"
)

// The first row for a key is a header. Only a Go recheck has a size and
// following chunks. Keep every chunk in this statement's snapshot, even
// during the read-committed check in the writer.
const postgresProjectRows = `SELECT p.record_key,octet_length(p.raw),
	CASE WHEN pos>=0 THEN substring(p.raw FROM pos+1 FOR 16384) END
	FROM (`

const postgresProjectOrder = ` OFFSET 0) p
	CROSS JOIN LATERAL generate_series(-16384,coalesce(octet_length(p.raw),0)-1,16384) pos
	ORDER BY p.record_key,pos`

// Admit the driver chunk, two scanner buffers, grammar stack, string
// decoder and reader state before fetching the first body bytes.
func (e *residentDocumentEdit) matchProjectResources(ctx context.Context, rows *sql.Rows, key string, size int64) (bool, error) {
	// The outer array reader has a fixed buffer. The row and nested
	// object readers grow only to the smaller of a chunk or the value.
	chunk := uint64(min(max(size, 16), metadataRecordChunkBytes))
	release, err := e.owner.retain(ctx, metadataRecordChunkBytes+3*chunk+2*MetadataJSONStringChunkBytes+16384)
	if err != nil {
		return false, err
	}
	defer release()
	var part legacySessionJSONPart
	var spool *RecordSpool
	if size > metadataRecordChunkBytes {
		spool, err = newMetadataLogicalRecordSpool(ctx)
		if err != nil {
			return false, err
		}
		defer spool.Close()
	}
	for remaining := size; remaining > 0; {
		if !rows.Next() {
			return false, errors.Join(rows.Err(), io.ErrUnexpectedEOF)
		}
		var rowKey string
		var total int64
		var raw sql.RawBytes
		if err := rows.Scan(&rowKey, &total, &raw); err != nil {
			return false, err
		}
		if rowKey != key || total != size || int64(len(raw)) != min(remaining, metadataRecordChunkBytes) {
			return false, ErrMetadataRecordQuery
		}
		if spool == nil {
			part = legacySessionJSONPart{input: bytes.NewReader(raw), size: size}
		} else if _, err := spool.Write(raw); err != nil {
			return false, err
		}
		remaining -= int64(len(raw))
	}
	if spool != nil {
		part = legacySessionSpoolPart(spool)
	}
	if size == 0 {
		return false, nil
	}
	match, err := projectResourceMatch(ctx, part, e.base.selectedID)
	if errors.Is(err, errMetadataCollectionJSON) || errors.Is(err, ErrMetadataJSONString) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, ctx.Err()
	}
	return match, err
}

// jsonb keeps the last occurrence of an exact key. Scan to the end even
// after a match, so an incomplete object cannot supply a resource.
func projectResourceField(ctx context.Context, part legacySessionJSONPart, name string) (legacySessionJSONPart, error) {
	s := credentialScanner(ctx, part.input, part.start, part.size)
	var field legacySessionJSONPart
	if err := s.spaces(); err != nil {
		return field, err
	}
	if b, err := s.peek(); err != nil || b != '{' {
		return field, err
	}
	err := s.object(func(key, value metadataCollectionRange) error {
		if key.size > 6*int64(len(name))+2 {
			return nil
		}
		k, err := shortJSONString(ctx, part.input, key)
		if err == nil && k == name {
			field = legacySessionJSONPart{part.input, value.offset, value.size}
		}
		return err
	}, 0)
	if err == nil {
		err = s.end()
	}
	return field, err
}

func projectResourceMatch(ctx context.Context, body legacySessionJSONPart, id string) (bool, error) {
	res, err := projectResourceField(ctx, body, "resources")
	if err != nil || res.size == 0 {
		return false, err
	}
	s := legacySessionJSONScanner(ctx, res)
	// ->> also unwraps one JSON string before the containment check.
	if b, _ := s.peek(); b == '"' {
		spool, err := newMetadataLogicalRecordSpool(ctx)
		if err != nil {
			return false, err
		}
		defer spool.Close()
		_, err = VisitMetadataJSONStringChunks(ctx, res.reader(), func(chunk []byte) error { _, err := spool.Write(chunk); return err })
		if err != nil {
			return false, err
		}
		res = legacySessionSpoolPart(spool)
		s = legacySessionJSONScanner(ctx, res)
		if err := s.spaces(); err != nil {
			return false, err
		}
	}
	if b, err := s.peek(); err != nil || b != '[' {
		return false, err
	}
	match := false
	err = s.array(func(item metadataCollectionRange) error {
		if match {
			return nil
		}
		value, err := projectResourceField(ctx, legacySessionJSONPart{res.input, item.offset, item.size}, "id")
		if err != nil || value.size == 0 || value.size > 6*int64(len(id))+2 {
			return err
		}
		var first [1]byte
		if _, err := value.input.ReadAt(first[:], value.start); err != nil || first[0] != '"' {
			return err
		}
		n := 0
		_, err = VisitMetadataJSONStringChunks(ctx, value.reader(), func(chunk []byte) error {
			if n >= 0 && len(chunk) <= len(id)-n && string(chunk) == id[n:n+len(chunk)] {
				n += len(chunk)
			} else {
				n = -1
			}
			return nil
		})
		match = n == len(id)
		return err
	}, 0)
	if err == nil {
		err = s.end()
	}
	return match && err == nil, err
}

// Without installation rights the plain scan has no exception handler.
// Retry only a decoding error. Bind the inputs through a transaction-local
// cursor so the anonymous block needs no schema objects or SQL literals
// from the caller. Only unreadable row versions need the chunked result.
const postgresProjectRetry = `DO $block$
DECLARE
	args refcursor := 'flow_project_args';
	result refcursor := 'flow_project_matches';
	ws text;
	doc text;
	r record;
	bad tid[] := '{}';
BEGIN
	FETCH args INTO ws,doc;
	CLOSE args;
	FOR r IN SELECT ctid AS location,data FROM workspace_metadata_records WHERE workspace_key=ws AND field='projects' LOOP
		BEGIN
			PERFORM (flow_utf8(r.data)::jsonb ->> 'resources')::jsonb;
		EXCEPTION WHEN data_exception OR program_limit_exceeded THEN
			bad := array_append(bad,r.location);
		END;
	END LOOP;
	OPEN result FOR EXECUTE $query$` + postgresProjectRows + `
		SELECT p.record_key,CASE WHEN p.ctid=ANY($4) THEN p.data END AS raw
		FROM workspace_metadata_records p WHERE p.workspace_key=$1 AND p.field='projects'
		AND CASE WHEN p.ctid=ANY($4) THEN TRUE ELSE ` + postgresProjectMatch + ` END` + postgresProjectOrder + `
	$query$ USING ws,doc,doc,bad;
END
$block$`

func projectDecodeError(err error) bool {
	var state interface{ SQLState() string }
	return errors.As(err, &state) && (strings.HasPrefix(state.SQLState(), "22") || strings.HasPrefix(state.SQLState(), "54"))
}

func (e *residentDocumentEdit) scanPostgresProjects(ctx context.Context, tx *sqlTx) (ids []string, err error) {
	if _, err = tx.Tx.ExecContext(ctx, "SAVEPOINT flow_project_scan"); err != nil {
		return nil, err
	}
	reserved := len(e.owner.release)
	rollback := func(ctx context.Context) error {
		// Rows can precede a decoding error. Discard just this attempt.
		for _, release := range e.owner.release[reserved:] {
			release()
		}
		clear(e.owner.release[reserved:])
		e.owner.release = e.owner.release[:reserved]
		_, err := tx.Tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT flow_project_scan")
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		// Rolling back closes every cursor opened since the savepoint.
		if err != nil {
			if failure := rollback(cleanup); failure != nil {
				err = errors.Join(err, failure)
			}
		}
		if _, failure := tx.Tx.ExecContext(cleanup, "RELEASE SAVEPOINT flow_project_scan"); failure != nil {
			err = errors.Join(err, failure)
		}
	}()
	id := e.base.selectedID
	rows, err := tx.QueryContext(ctx, postgresProjectScan, e.workspace, id, id)
	if err == nil {
		ids, err = e.readProjectLinks(ctx, tx, rows)
	}
	if !projectDecodeError(err) {
		return ids, err
	}
	if err = rollback(ctx); err != nil {
		return nil, err
	}
	if _, err = tx.Tx.ExecContext(ctx, "DECLARE flow_project_args CURSOR FOR SELECT $1::text,$2::text", e.workspace, StripNUL(id)); err != nil {
		return nil, err
	}
	if _, err = tx.Tx.ExecContext(ctx, postgresProjectRetry); err != nil {
		return nil, err
	}
	rows, err = tx.Tx.QueryContext(ctx, "FETCH ALL FROM flow_project_matches")
	if err == nil {
		ids, err = e.readProjectLinks(ctx, tx, rows)
	}
	// At READ COMMITTED the cursor can see a newer row version than
	// the pass that classified the unreadable tuple locations.
	if tx.readCommitted && projectDecodeError(err) {
		return nil, ErrConcurrentWrite
	}
	if err != nil {
		return nil, err
	}
	_, err = tx.Tx.ExecContext(ctx, "CLOSE flow_project_matches")
	return ids, err
}
