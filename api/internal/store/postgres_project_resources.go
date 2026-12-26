package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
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
	release, err := e.owner.retain(ctx, 4*metadataRecordChunkBytes+2*MetadataJSONStringChunkBytes+16384)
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
