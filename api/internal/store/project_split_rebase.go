package store

import (
	"bytes"
	"context"
)

// A locked compact parent is not a logical merge base. A peer may have
// changed only a comment, leaving every ordinary parent field unchanged.
// Compare against all children under the same parent lock and version.
// Keep the raw locking path for callers that only probe physical identities.
func lockRebaseRecords(ctx context.Context, tx *sqlTx, workspace, field string, keys []string, store *SQLiteStore) (map[string][]byte, *ResourceRead, error) {
	rows, err := lockMetadataRecords(ctx, tx, workspace, field, keys)
	if err != nil || field != "projects" || legacyMetadataDeltaBudget(ctx) != nil {
		return rows, nil, err
	}
	work, err := tx.expandRebaseProjects(ctx, workspace, rows, store)
	if err != nil {
		return nil, nil, err
	}
	return rows, work, nil
}

// SQL rows must already be closed before the first child query. Every
// writer of a child must also lock and advance its parent. The version
// comparison in compactPreimage rejects stale MySQL consistent reads.
func (tx *sqlTx) expandRebaseProjects(ctx context.Context, workspace string, rows map[string][]byte, store *SQLiteStore) (*ResourceRead, error) {
	if len(rows) == 0 || tx.database == nil {
		return nil, nil
	}
	compact := false
	if tx.database.projectSplitReads.Load() {
		if _, err := tx.pinProjectWriter(ctx, workspace); err != nil {
			return nil, err
		}
		compact = tx.projectSplit.phase >= projectSplitCompact
	}
	if store == nil {
		store = tx.database.store
	}
	var owner *ResourceRead
	for id, physical := range rows {
		// A lost phase row can leave a compact parent behind. Do not
		// silently merge it as a project with no children.
		if !compact && !bytes.Contains(physical, []byte(`"`+projectSplitCompactKey+`"`)) {
			continue
		}
		if owner == nil {
			owner = &ResourceRead{store: store}
		}
		if !compact {
			if _, err := legacySummaryImage(ctx, owner, physical); err != nil {
				owner.Close()
				return nil, tx.failProjectSplit(err)
			}
			continue
		}
		image, err := tx.compactPreimage(ctx, owner, workspace, id, physical, nil)
		if err == nil {
			err = reserveProjectRebaseImage(ctx, owner, image)
		}
		if err != nil {
			owner.Close()
			return nil, tx.failProjectSplit(err)
		}
		rows[id] = image
	}
	return owner, nil
}

// The original wire reservation was sized for the much smaller physical
// header. Account for the complete JSON through the last merge comparison,
// with the same limit and copy allowance as a selected legacy row.
func reserveProjectRebaseImage(ctx context.Context, owner *ResourceRead, image []byte) error {
	if len(image) > metadataWorkBytes()/16 {
		return ErrMetadataWorkBudget
	}
	work, err := metadataAggregatePayloadJSONWork(ctx, image)
	if err != nil {
		return err
	}
	extra := uint64(len(image))*3 + 4096
	if extra > uint64(metadataWorkBytes()) || work > (uint64(metadataWorkBytes())-extra)/8 {
		return ErrMetadataWorkBudget
	}
	return owner.reserve(ctx, work*8+extra)
}
