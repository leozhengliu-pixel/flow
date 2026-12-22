package store

import (
	"bytes"
	"context"
	"errors"
	"io"
)

// Only pin the phase for this patch. In particular, don't populate the
// transaction's dual-write cache with a successful compact phase check.
func (a *smallRecordAttempt) lockResourceSplitPhase(ctx context.Context, id string, phase int, compact bool) error {
	if a.tx.writeErr != nil {
		return a.tx.writeErr
	}
	state, err := a.tx.lockProjectSplitState(ctx, a.base.workspaceID)
	if err != nil {
		return err
	}
	if state.phase != phase || !compact && (phase == projectSplitComplete || id <= state.checkpoint) {
		return ErrConcurrentWrite
	}
	return nil
}

// Validate the exact header used to derive the two byte ranges, including
// the case where the parent is still embedded during the compact pass.
// The caller rechecks its version under lock before using the ranges.
func (a *smallRecordAttempt) compactResourceRanges(ctx context.Context, reader *canonicalMetadataReader, phase int, marker *projectSplitCompactMarker, association *projectResourceAssociation) (ranges [2]projectSplitPatchRange, compact bool, err error) {
	id := reader.key.ID
	if !validProjectChildID(id) || !validProjectSplitWorkspace(a.workspace) {
		return ranges, false, errProjectSplitMismatch
	}
	if a.tx.dialect == "sqlite" {
		if err := rejectCompactProjectAliases(ctx, a.tx, a.workspace, id); err != nil {
			return ranges, false, err
		}
	}
	release, err := a.owner.retain(ctx, 128<<10)
	if err != nil {
		return ranges, false, err
	}
	defer release()
	part := legacySessionJSONPart{size: reader.size}
	if reader.size <= MetadataRecordPageMaxBytes {
		raw := make([]byte, reader.size)
		if _, err := io.ReadFull(reader, raw); err != nil {
			return ranges, false, err
		}
		part.input = bytes.NewReader(raw)
	} else {
		spool, err := newMetadataLogicalRecordSpool(metadataLogicalSourceScratchContext(ctx, a.source))
		if err != nil {
			return ranges, false, taskIssueSpoolError(err)
		}
		defer func() {
			if closeErr := spool.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}()
		if err := spool.checkAppend(reader.size); err != nil {
			return ranges, false, taskIssueSpoolError(err)
		}
		n, err := io.CopyBuffer(spool, reader, make([]byte, metadataRecordChunkBytes))
		if err != nil {
			return ranges, false, taskIssueSpoolError(err)
		}
		if n != reader.size {
			return ranges, false, io.ErrUnexpectedEOF
		}
		part.input = spool
	}
	index, err := projectSplitCompactHeader(ctx, part, id, phase)
	if err != nil {
		return ranges, false, err
	}
	*marker = index.marker
	if association != nil {
		association.display = index.display
	}
	return index.resourceRanges(), index.compact, nil
}

// Both members can be absent. Insert them after the mandatory ID rather
// than re-scanning for the closing brace or normalizing object whitespace.
func (index *projectSplitCompactIndex) resourceRanges() [2]projectSplitPatchRange {
	var ranges [2]projectSplitPatchRange
	id := index.fields["id"]
	for i, field := range []string{"resources", "updatedAt"} {
		if p, ok := index.fields[field]; ok {
			ranges[i] = projectSplitPatchRange{offset: p.start, size: p.size, field: field}
		} else {
			ranges[i] = projectSplitPatchRange{offset: id.start + id.size, field: field, prefix: ",\"" + field + "\":"}
		}
	}
	if ranges[1].offset < ranges[0].offset {
		ranges[0], ranges[1] = ranges[1], ranges[0]
	}
	return ranges
}
