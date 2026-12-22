package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"

	"flow/api/internal/domain"
)

// The cascade already owns the parent write lock. Pin the phase before
// reading any children. Ordinary child writers need the same parent and
// erasure takes the phase exclusively, so header sizes and child bodies
// stay together even in a READ COMMITTED label transaction. The phase
// lock uses NOWAIT to avoid inversion with a compaction pass.
// A nil result means the physical row is itself the callback image.
func (tx *sqlTx) projectLabelImage(ctx context.Context, work *ResourceRead, source *metadataLogicalSource, workspace, id string, physical []byte) (_ []byte, err error) {
	if _, err := tx.pinProjectWriter(ctx, workspace); err != nil {
		return nil, err
	}
	pin := tx.projectSplit
	part := legacySessionJSONPart{bytes.NewReader(physical), 0, int64(len(physical))}
	if pin.phase < projectSplitCompact {
		// A lost phase row must not turn a compact project into a legacy
		// one. Ignore unrelated occurrences in nested or free-form data.
		if bytes.Contains(physical, []byte(`"_flowProjectSplit"`)) {
			fields, err := projectBackfillFields(ctx, part, projectSplitCompactKey)
			if err != nil {
				return nil, err
			}
			if _, exists := fields[projectSplitCompactKey]; exists {
				return nil, errProjectSplitMismatch
			}
		}
		return nil, nil
	}
	if !tx.database.projectSplitReads.Load() || source == nil || pin.id != source.Stamp().workspaceID {
		return nil, ErrBoundedMetadataCoverage
	}
	scratch := &ResourceRead{store: work.store}
	defer scratch.Close()
	if err := scratch.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	index, err := projectSplitCompactHeader(ctx, part, id, pin.phase)
	if err != nil {
		return nil, err
	}
	if !index.compact {
		if id <= pin.checkpoint {
			return nil, errProjectSplitMismatch
		}
		// Still in the mixed suffix. Check that the embedded copy agrees
		// with the authoritative children before exposing it.
		return nil, scratch.writeExpandedProject(ctx, tx, workspace, id, pin.phase, io.Discard)
	}
	if tx.dialect == "sqlite" {
		if err := rejectCompactProjectAliases(ctx, tx, workspace, id); err != nil {
			return nil, err
		}
	}
	spool, err := newMetadataLogicalRecordSpool(metadataLogicalSourceScratchContext(ctx, source))
	if err != nil {
		return nil, taskIssueSpoolError(err)
	}
	defer func() { err = errors.Join(err, spool.Close()) }()
	writer := projectSplitCompactWriter{ctx: ctx, out: spool}
	if err := writer.expand(index, scratch, tx, workspace, id); err != nil {
		return nil, err
	}
	// The callback decodes this image while the original locked bytes
	// stay live. Charge both in the caller's per-row scope.
	raw, err := largeRowPartBytes(ctx, work, legacySessionSpoolPart(spool), 1)
	if err != nil {
		return nil, err
	}
	cost, err := resourceWindowTypedJSONWork(ctx, raw, reflect.TypeFor[domain.Project]())
	if err != nil {
		return nil, err
	}
	return raw, work.reserve(ctx, cost)
}
