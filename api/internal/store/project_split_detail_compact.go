package store

import (
	"context"
	"encoding/json"
	"io"
	"slices"

	"flow/api/internal/domain"
)

// The caller has selected the candidate under the original project policy.
// Compare the exact physical row with that decision before reading children.
// Phase 3 keeps its existing projection. A mixed-phase embedded row still
// supplies its counts through the same projection, never its child bodies.
func (r *ResourceRead) projectDetailParent(ctx context.Context, tx *sqlTx, workspace, key string, candidate domain.Project, phase int) (domain.Project, projectSplitParentShape, error) {
	if phase == projectSplitReadRows {
		return r.readProjectSplitParent(ctx, tx, workspace, key)
	}
	var empty domain.Project
	var none projectSplitParentShape
	scratch := &ResourceRead{store: r.store, allowance: r.allowance}
	defer scratch.Close()
	authority, err := scratch.readProjectSplitAuthority(ctx, tx, workspace, key)
	if err != nil {
		return empty, none, err
	}
	if authority.ID != candidate.ID || !slices.Equal(authority.TeamIDs, candidate.TeamIDs) {
		return empty, none, ErrResourceAccessChanged
	}
	var result domain.Project
	var shape projectSplitParentShape
	err = r.withProjectSplitHeader(ctx, tx, workspace, key, phase, func(part legacySessionJSONPart, index *projectSplitCompactIndex) error {
		if !index.compact {
			result, shape, err = r.readProjectSplitParent(ctx, tx, workspace, key)
			return err
		}
		// The compact wire has no embedded children or history. The marker
		// is storage-only and was checked before ordinary JSON decoding.
		raw, err := largeRowPartBytes(ctx, scratch, part, 1)
		if err != nil {
			return err
		}
		cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
		if err != nil {
			return err
		}
		if err := r.reserve(ctx, cost); err != nil {
			return err
		}
		shape = index.marker.shape
		if err := json.Unmarshal(raw, &result); err != nil {
			return err
		}
		return index.display.restore(ctx, r, tx, workspace, &result)
	})
	if err != nil {
		return empty, none, err
	}
	if result.ID != key || !slices.Equal(result.TeamIDs, authority.TeamIDs) || (result.TeamIDs == nil) != (authority.TeamIDs == nil) {
		return empty, none, errProjectSplitMismatch
	}
	return result, shape, ctx.Err()
}

// Both callers hold an authorized projection from readProjectSplitAuthority
// in tx. Validate the original bytes before SQL can fold duplicate keys.
// Never let the index escape the lifetime of the input or parser allowance.
func (r *ResourceRead) withProjectSplitHeader(ctx context.Context, tx *sqlTx, workspace, id string, phase int, visit func(legacySessionJSONPart, *projectSplitCompactIndex) error) error {
	snap, ok := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if !ok || snap.reader != tx || snap.database != r.store.db || snap.workspace != workspace {
		return ErrResourceAccessChanged
	}
	release, err := r.retain(ctx, 4*MetadataRecordPageMaxBytes+128<<10)
	if err != nil {
		return err
	}
	defer release()
	return r.withProjectParentRecord(ctx, tx, workspace, id, MetadataRecordPageMaxBytes, func(input io.ReaderAt, size int64) error {
		part := legacySessionJSONPart{input: input, size: size}
		index, err := projectSplitCompactHeader(ctx, part, id, phase)
		if err != nil {
			return err
		}
		return visit(part, index)
	})
}
