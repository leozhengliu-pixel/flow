package store

import (
	"bytes"
	"context"
)

// Keep offsets in the physical parent. The callback receives an independent
// logical project. Its children belong to the same snapshot as the header.
// The original aggregate and the copy used by the callback must both fit.
func (f *projectResourceFence) summaryProjectImage(ctx context.Context, a *smallRecordAttempt, physical []byte) ([]byte, error) {
	if !a.store.db.projectSplitReads.Load() {
		return legacySummaryImage(ctx, a.owner, physical)
	}
	state, err := readProjectSplitState(ctx, a.tx, a.base.workspaceID)
	if err != nil {
		return nil, err
	}
	f.summaryPhase = state.phase
	if state.phase < projectSplitCompact {
		return legacySummaryImage(ctx, a.owner, physical)
	}
	if f.blob {
		return nil, errProjectChildRows
	}
	if err := a.owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	id := f.project.ID
	if a.tx.dialect == "sqlite" {
		if err := rejectCompactProjectAliases(ctx, a.tx, a.workspace, id); err != nil {
			return nil, err
		}
	}
	index, err := projectSplitCompactHeader(ctx, legacySessionJSONPart{bytes.NewReader(physical), 0, int64(len(physical))}, id, state.phase)
	if err != nil {
		return nil, err
	}
	f.summaryCompact = index.compact
	if !index.compact {
		if id <= state.checkpoint {
			return nil, errProjectChildRows
		}
		return physical, nil
	}
	spool, err := newMetadataLogicalRecordSpool(metadataLogicalSourceScratchContext(ctx, a.source))
	if err != nil {
		return nil, taskIssueSpoolError(err)
	}
	defer spool.Close()
	scratch := &ResourceRead{store: a.store}
	defer scratch.Close()
	writer := projectSplitCompactWriter{ctx: ctx, out: spool}
	// writeProjectSummary holds its initial read snapshot until the callback.
	if err := writer.expandSnapshot(index, scratch, a.tx, a.workspace, id); err != nil {
		return nil, err
	}
	if spool.bytes > int64(metadataWorkBytes()/(3*16+8)) {
		return nil, ErrMetadataWorkBudget
	}
	return largeRowPartBytes(ctx, a.owner, legacySessionSpoolPart(spool), 1)
}

// Only the canonical parent key can be a compact marker. In particular,
// a summary, comment or nested key may itself be "_flowProjectSplit".
func legacySummaryImage(ctx context.Context, owner *ResourceRead, physical []byte) ([]byte, error) {
	if !bytes.Contains(physical, []byte(`"`+projectSplitCompactKey+`"`)) {
		return physical, nil
	}
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	fields, err := projectBackfillFields(ctx, legacySessionJSONPart{bytes.NewReader(physical), 0, int64(len(physical))}, projectSplitCompactKey)
	if err != nil {
		return nil, err
	}
	if _, found := fields[projectSplitCompactKey]; found {
		return nil, errProjectChildRows
	}
	return physical, nil
}
