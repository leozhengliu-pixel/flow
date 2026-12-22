package store

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
)

// The locking read of the parent has already finished. A consistent read
// in an older MySQL transaction must not mix this row with older children.
func (tx *sqlTx) checkCompactParentRead(ctx context.Context, owner *ResourceRead, workspace, id string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE NOWAIT"
	}
	_, current, err := owner.store.projectSplitParentHead(ctx, tx, workspace, id, lock, lock)
	if err != nil {
		return err
	}
	_, snapshot, err := owner.store.projectSplitParentHead(ctx, tx, workspace, id, "", "")
	if err != nil {
		return err
	}
	if snapshot != current {
		return ErrConcurrentWrite
	}
	return nil
}

func (tx *sqlTx) nextCompactSerial(id string, index *projectSplitCompactIndex, serial *uint64) error {
	// A legacy row can only remain ahead of the compaction cursor.
	// Expand it through the same verifier to compare every child before
	// applying a diff. Otherwise a missing, unchanged child stays missing.
	if !index.compact && id <= tx.projectSplit.checkpoint {
		return errProjectChildRows
	}
	if index.compact && serial != nil {
		if index.marker.serial == math.MaxUint64 {
			return errProjectSplitMismatch
		}
		*serial = index.marker.serial + 1
	}
	return nil
}

func (tx *sqlTx) compactPreimage(ctx context.Context, owner *ResourceRead, workspace, id string, physical []byte, serial *uint64) ([]byte, error) {
	phase := tx.projectSplit.phase
	if err := tx.checkCompactParentRead(ctx, owner, workspace, id); err != nil {
		return nil, err
	}
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	index, err := projectSplitCompactHeader(ctx, legacySessionJSONPart{bytes.NewReader(physical), 0, int64(len(physical))}, id, phase)
	if err != nil {
		return nil, err
	}
	if err := tx.nextCompactSerial(id, index, serial); err != nil {
		return nil, err
	}
	if err := index.display.pinPreimage(ctx, tx, workspace); err != nil {
		return nil, err
	}
	spool, err := newMetadataLogicalRecordSpool(owner.store.metadataLogicalScratchContext(ctx, workspace))
	if err != nil {
		return nil, err
	}
	defer spool.Close()
	if err := owner.writeExpandedProject(ctx, tx, workspace, id, phase, spool); err != nil {
		return nil, err
	}
	return largeRowPartBytes(ctx, owner, legacySessionSpoolPart(spool), 1)
}

// The caller owns the existing parent lock or will use INSERT for absence.
// Keep the logical image for the child diff, search and mention processing.
func (tx *sqlTx) compactReplacement(ctx context.Context, id string, serial uint64, after []byte) ([]byte, func(), error) {
	owner := &ResourceRead{store: tx.database.store}
	if err := owner.reserve(ctx, 256<<10); err != nil {
		return nil, owner.Close, err
	}
	input := legacySessionJSONPart{bytes.NewReader(after), 0, int64(len(after))}
	index, err := projectSplitCompactHeader(ctx, input, id, projectSplitCompact)
	if err != nil {
		return nil, owner.Close, err
	}
	if index.compact {
		return nil, owner.Close, errProjectSplitMismatch
	}
	data, err := tx.encodeCompactReplacement(ctx, owner, id, serial, index, after)
	return data, owner.Close, err
}

// index always points at the full postimage. children may be just the
// losslessly copied child fields and ID, keeping long descriptions out
// of the decode budget and preserving their exact stored bytes.
func (tx *sqlTx) encodeCompactReplacement(ctx context.Context, owner *ResourceRead, id string, serial uint64, index *projectSplitCompactIndex, children []byte) ([]byte, error) {
	next, err := decodeProjectSplitRows(ctx, owner, id, children)
	if err != nil {
		return nil, err
	}
	m := projectSplitCompactMarker{serial: serial}
	m.mask, err = projectSplitExactProgress(ctx, owner, index.fields, next)
	if err != nil {
		return nil, err
	}
	for i, c := range []struct {
		name     string
		items    any
		n        int
		nilItems bool
	}{
		{"comments", next.Comments, len(next.Comments), next.Comments == nil},
		{"descriptionRevisions", next.DescriptionRevisions, len(next.DescriptionRevisions), next.DescriptionRevisions == nil},
		{"milestones", next.Milestones, len(next.Milestones), next.Milestones == nil},
	} {
		counter := m.counters()[i]
		*counter.count, *counter.null = c.n, c.nilItems
		scratch := &ResourceRead{store: owner.store}
		err = exactReplacementItems(ctx, scratch, index.fields[c.name], c.items)
		scratch.Close()
		if err != nil {
			return nil, err
		}
	}
	// A detached encoder (e.g. a fixture before the phase pin) has no
	// proof of workspace identity and must keep the original display.
	if pin := tx.projectSplit; pin != nil && pin.phase >= projectSplitCompact {
		if err := index.prepareDisplay(ctx, tx, pin.key, m, nil); err != nil {
			return nil, err
		}
	}
	capacity, err := index.compactBytes(m)
	if err != nil {
		return nil, err
	}
	if err := owner.reserve(ctx, uint64(capacity)); err != nil {
		return nil, err
	}
	var dst bytes.Buffer
	dst.Grow(capacity)
	writer := projectSplitCompactWriter{ctx: ctx, out: &dst}
	if err := writer.compact(index, m); err != nil {
		return nil, err
	}
	return dst.Bytes(), nil
}

func exactReplacementItems(ctx context.Context, owner *ResourceRead, part legacySessionJSONPart, value any) error {
	if part.size > projectSplitBatchBytes {
		return ErrMetadataWorkBudget
	}
	raw, err := largeRowPartBytes(ctx, owner, part, 1)
	if err != nil {
		return err
	}
	if err := owner.reserve(ctx, uint64(len(raw))*4+4096); err != nil {
		return err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return projectSplitExactJSON(ctx, owner, raw, encoded)
}
