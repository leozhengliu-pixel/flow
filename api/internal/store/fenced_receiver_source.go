package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"flow/api/internal/telemetry"
)

// A writer uses READ COMMITTED. A peer can change the viewer between
// reading the root length and reading its bytes. Read both in one statement,
// including the stamp that must still match for every additional page.
// The caller holds the directory parser lease and owns the returned source.
func (a *smallRecordAttempt) readReceiverSource(ctx context.Context, names ...string) (*metadataLogicalSource, error) {
	s := a.store
	ctx = s.metadataLogicalScratchContext(ctx, a.workspace)
	read := &MetadataCollectionRead{ctx: ctx}
	defer read.Close()
	if err := a.readReceiverRoot(ctx, read); err != nil {
		return nil, err
	}
	fields := map[string]bool{"workspace": true}
	for _, name := range names {
		fields[name] = true
	}
	source, err := s.recoverRawMetadataLogicalSource(ctx, a.tx, a.workspace, read, read.stamp, s.metadataResidency != nil && s.metadataResidency.requireCoverage, fields, nil, nil)
	if err != nil {
		// A replacement between chunks can fill every read yet leave
		// invalid JSON. Preserve the field error on a stable revision.
		var field *metadataLogicalFieldError
		var syntax *json.SyntaxError
		var mismatch *json.UnmarshalTypeError
		if errors.As(err, &field) && (errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
			errors.Is(err, sql.ErrNoRows) || errors.As(err, &syntax) || errors.As(err, &mismatch)) {
			after, checkErr := readMetadataStamp(ctx, a.tx, a.workspace)
			if checkErr == nil {
				if after.workspaceID != read.stamp.workspaceID {
					return nil, ErrResourceAccessChanged
				}
				if after.revision > read.stamp.revision {
					return nil, ErrConcurrentWrite
				}
			}
		}
		return nil, err
	}
	if err := validateMetadataLogicalRootIdentity(ctx, source); err != nil {
		source.Release()
		return nil, err
	}
	return source, nil
}

func (a *smallRecordAttempt) readReceiverRoot(ctx context.Context, read *MetadataCollectionRead) error {
	s := a.store
	data := "data"
	if a.tx.dialect == "sqlite" {
		data = "CAST(data AS BLOB)"
	}
	query := "SELECT " + metadataStampColumns + ",LENGTH(" + data + "),SUBSTR(" + data + ",?,?) FROM workspace_states WHERE " + s.metadataRecordKeyEquals("workspace_key", "?")
	width := metadataRecordChunkBytes
	for offset := int64(0); ; {
		var stamp copyStamp
		var size int64
		var page []byte
		args := []any{a.workspace, cacheKindMetadata, offset + 1, width, a.workspace}
		if err := a.tx.scanAuthorizationSnapshotRow(ctx, telemetry.AuthorizationMetadataRoot, query, args, &stamp.workspaceID, &stamp.revision, &size, &page); err != nil {
			return err
		}
		if stamp.workspaceID != a.base.workspaceID {
			return ErrResourceAccessChanged
		}
		if offset == 0 {
			if size > int64(s.maxStateBytes) {
				return fmt.Errorf("workspace state exceeds %d bytes", s.maxStateBytes)
			}
			read.rootSize, read.stamp = size, stamp
		} else if stamp != read.stamp || size != read.rootSize {
			return ErrConcurrentWrite
		}
		if int64(len(page)) != min(int64(width), size-offset) {
			return io.ErrUnexpectedEOF
		}
		if offset == 0 && size <= metadataRecordChunkBytes {
			read.rootBytes = page
			return nil
		}
		if offset == 0 {
			spool, err := newMetadataLogicalRecordSpool(ctx)
			if err != nil {
				return err
			}
			read.root = spool
			// Match snapshot window admission for large rows. Each SQL
			// substring may read the full row, even for a short result.
			if size > metadataReadWindowMinRow {
				want := metadataReadWindowWidth(size)
				if _, release, err := s.tryMetadataWork(ctx, 2*want, true); err == nil {
					defer release()
					width = want
				} else if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			if err := spool.checkAppend(size); err != nil {
				return err
			}
		}
		if _, err := read.root.Write(page); err != nil {
			return err
		}
		offset += int64(len(page))
		if offset == size {
			return nil
		}
	}
}
