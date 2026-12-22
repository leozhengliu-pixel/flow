package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"reflect"
)

// One proof per write plan. The node identifies an immutable frame in
// this attempt. Do not keep its borrowed read window or any decoded values.
// Even a write to another key invalidates the proof, as does a savepoint
// rollback. A new attempt has a different transaction.
type largeProjectLock struct {
	key    largeProjectLockKey
	serial uint64
}

type largeProjectLockKey struct {
	tx            *sqlTx
	workspace, id string
	before        metadataLogicalNode
	writes        uint64
}

func (p *legacyMetadataWritePlan) largeProjectLockFor(row *legacyMetadataWriteRow) largeProjectLockKey {
	before := row.before
	before.window = nil
	return largeProjectLockKey{p.tx, p.workspace, row.id, before, p.tx.metadataWrites}
}

// rebaseLargeRow is rebaseRow's rebaseMetadata kernel for one large changed
// entity row. It locks and streams the canonical row, then decides in order:
//
//  1. storedRecordEqual's display comparison of the canonical row and the
//     encoded base, streamed member by member (no other write changed it);
//  2. for offloaded records, storedRecordEqual's stored-form exit and
//     mergeWithStoredRecord's loaded exit on the complete encodings, each
//     in its own admitted phase (no typed images of the writer);
//  3. otherwise the original comparison and merge on typed headers: every
//     large top-level string is framed (canonical and native), compared by
//     its encoded bytes and spliced back afterwards, as the project progress
//     kernel does for descriptions. A string the writer replaced merges as
//     mergeMetadataRecord merges a string: ours when the canonical body is
//     still the base (or already ours), otherwise a conflict.
//
// Missing rows, inline fields, conflicts, the canonical ID and the
// rebased-key bookkeeping follow rebaseRow/rebaseMetadata. It reports false
// (leaving the generic kernel to decide) only when load normalization reads
// or rewrites a framed body, which no current record type does.
func (p *legacyMetadataWritePlan) rebaseLargeRow(ctx context.Context, f *legacyMetadataWriteField, index int) (bool, error) {
	kind, ok := largeRowKind(f)
	row := &f.rows[index]
	if !ok || row.before.typ == nil || row.next.typ == nil || !largeRowSelected(row.before, row.next) {
		return false, nil
	}
	name := f.field.name
	key := metadataRecordKey{name, row.id}
	if p.tx.rebasedMetadata[key] {
		return true, nil
	}
	var projectLock largeProjectLock
	if name == "projects" {
		dual, err := p.tx.pinProjectWriter(ctx, p.workspace)
		if err != nil {
			return true, err
		}
		if dual {
			projectLock.key = p.largeProjectLockFor(row)
		}
	}
	mark := func() {
		if p.tx.rebasedMetadata == nil {
			p.tx.rebasedMetadata = map[metadataRecordKey]bool{}
		}
		p.tx.rebasedMetadata[key] = true
	}
	owner := &ResourceRead{store: p.store}
	defer owner.Close()
	if err := owner.reserve(ctx, 512<<10); err != nil {
		return true, err
	}
	lock := ""
	nowait := p.tx.mysqlWorkflowDefinitionNowait(p.workspace, name)
	if nowait {
		lock = " FOR UPDATE NOWAIT"
	} else if p.tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	remember := p.tx.dialect == "sqlite" && p.tx.database != nil && p.tx.database.journalReady.Load()
	if remember {
		p.tx.journalOrder.valid = false
	}
	var size, order int64
	err := p.tx.QueryRowContext(ctx, "SELECT "+owner.byteLength("data")+",collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?"+lock,
		p.workspace, name, row.id).Scan(&size, &order)
	if nowait && DatabaseErrorCode(err) == "mysql_3572" {
		return true, ErrConcurrentWrite
	}
	if errors.Is(err, sql.ErrNoRows) {
		backed, err := metadataFieldRecordBacked(ctx, p.tx, p.workspace, name, f.before.typ)
		if err != nil {
			return true, err
		}
		if !backed {
			// An inline field has no rows; rebaseMetadata leaves it as is.
			return true, nil
		}
		// Deleted by another write: ours does not bring it back.
		mark()
		row.deleted = true
		return true, nil
	}
	if err != nil {
		return true, err
	}
	if remember {
		p.tx.journalOrder = recordJournalOrder{p.workspace, name, row.id, order, true}
	}
	if size < 0 || size > metadataLogicalFrameBytes {
		return true, ErrMetadataWorkBudget
	}
	_, scopedDocument := documentUpdateWriteFromContext(ctx)
	scopedDocument = scopedDocument && name == "documents"
	packDocument := scopedDocument && checkpointDocumentWrite(ctx) == nil && p.tx.database.canPackFullDocument()
	largeSave, _ := ctx.Value(largeFullDocumentSaveKey{}).(bool)
	if packDocument && (size >= packedFullDocumentMin || largeSave) {
		stamp, err := readMetadataStamp(ctx, p.tx, p.workspace)
		if err != nil {
			return true, err
		}
		if stamp == p.baseStamp {
			// At the installed revision, the callback already saw the
			// canonical document. SQLite keeps this snapshot through the write.
			row.packDocument = true
			mark()
			return true, nil
		}
	}
	canonical, err := newMetadataLogicalRecordSpool(ctx)
	if err != nil {
		return true, err
	}
	defer canonical.Close()
	if err := canonical.checkAppend(size); err != nil {
		return true, err
	}
	if projectLock.key.tx != nil && p.tx.projectSplit.phase >= projectSplitCompact {
		if err := p.expandLargeProject(ctx, row.id, canonical, &projectLock.serial); err != nil {
			return true, p.tx.failProjectSplit(err)
		}
		size = canonical.bytes
	} else if projectLock.key.tx != nil && p.tx.dialect == "mysql" {
		// On REPEATABLE READ a plain SELECT could return a snapshot
		// older than the locking read of the length above.
		if err := p.readLockedLargeProject(ctx, row.id, size, canonical); err != nil {
			return true, err
		}
	} else {
		reader := &canonicalMetadataReader{ctx: ctx, tx: p.tx, workspace: p.workspace, key: RecordKey{name, row.id}, size: size}
		if copied, err := io.CopyBuffer(canonical, reader, make([]byte, metadataRecordChunkBytes)); err != nil || copied != size {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return true, err
		}
	}
	if name == "documents" && size >= int64(len(packedDocumentPrefix)) {
		var prefix [len(packedDocumentPrefix)]byte
		if _, err := canonical.ReadAt(prefix[:], 0); err != nil {
			return true, err
		}
		if isPackedDocumentRecord(name, prefix[:]) {
			if scopedDocument {
				// The scoped writer reads committed rows. Check the stamp
				// after locking the document to avoid expanding its packed
				// body when the callback already saw the exact preimage.
				stamp, err := readMetadataStamp(ctx, p.tx, p.workspace)
				if err != nil {
					return true, err
				}
				if stamp == p.baseStamp {
					row.packDocument = packDocument && row.next.size >= packedFullDocumentMin
					mark()
					return true, nil
				}
			}
			// Full writers still compare the canonical document and its
			// revisions. Expand the packed body in an admitted scratch
			// phase so the merge sees the same fields as the callback.
			resolved, err := newMetadataLogicalRecordSpool(ctx)
			if err != nil {
				return true, err
			}
			defer resolved.Close()
			if err := largeRowPhase(ctx, p.store, func(scratch *ResourceRead) error {
				raw, err := largeRowPartBytes(ctx, scratch, legacySessionSpoolPart(canonical), 1)
				if err != nil {
					return err
				}
				full, err := p.store.resolveStoredDocument(ctx, p.tx, p.workspace, name, raw, scratch)
				if err != nil {
					return err
				}
				_, err = resolved.Write(full)
				return err
			}); err != nil {
				return true, err
			}
			canonical, size = resolved, resolved.bytes
		}
	}
	base, err := legacySessionNodeSpool(ctx, owner, row.before)
	if err != nil {
		return true, err
	}
	defer base.Close()
	same := false
	if err := largeRowPhase(ctx, p.store, func(scratch *ResourceRead) error {
		equal, decided, err := largeRowDisplayEqual(ctx, scratch, p.requested, legacySessionSpoolPart(canonical), legacySessionSpoolPart(base), projectLock.key.tx != nil)
		same = decided && equal
		return err
	}); err != nil {
		return true, err
	}
	if same {
		mark()
		if projectLock.key.tx != nil {
			p.projectLock = projectLock
		}
		return true, nil
	}
	offloadMarked := false
	if offloadFields[name] && p.tx.database != nil && p.tx.database.content != nil {
		// storedRecordEqual's offload exit: the canonical row keeps
		// version bodies as references. It needs both complete encodings
		// (no typed header), each admitted for the stored-form rewrite.
		marked, err := largeRowContains(ctx, legacySessionSpoolPart(canonical).reader(), offloadMarkerBytes)
		if err != nil {
			return true, err
		}
		offloadMarked = marked
		if marked {
			same := false
			if err := largeRowPhase(ctx, p.store, func(scratch *ResourceRead) error {
				stored, err := largeRowPartBytes(ctx, scratch, legacySessionSpoolPart(canonical), 2)
				if err != nil {
					return err
				}
				encoded, err := largeRowPartBytes(ctx, scratch, legacySessionSpoolPart(base), 2)
				if err != nil {
					return err
				}
				if err := reserveOffloadRecordWork(ctx, scratch, name, encoded); err != nil {
					return fmt.Errorf("compare offloaded %s: %w", name, err)
				}
				refs, err := p.references(ctx, p.requested, scratch, nil, nil, stored, encoded)
				if err != nil {
					return err
				}
				same = storedRecordEqual(p.tx, refs, name, stored, encoded)
				return nil
			}); err != nil {
				return true, err
			}
			if same {
				mark()
				return true, nil
			}
		}
	}
	if offloadFields[name] {
		// mergeWithStoredRecord's first exit without the writer's typed
		// images: the canonical row as a load presents it (markers
		// resolved, typed, normalized, display users current) equals the
		// encoded base. A decode error is left to the header kernel, which
		// reports it as the original does.
		same := false
		if err := largeRowPhase(ctx, p.store, func(scratch *ResourceRead) error {
			stored, err := largeRowPartBytes(ctx, scratch, legacySessionSpoolPart(canonical), 1)
			if err != nil {
				return err
			}
			encoded, err := largeRowPartBytes(ctx, scratch, legacySessionSpoolPart(base), 3)
			if err != nil {
				return err
			}
			resolved, err := resolveDocumentMarkersOwned(ctx, scratch, name, stored)
			if err != nil {
				if errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, errMetadataWorkContended) || ctx.Err() != nil {
					return err
				}
				return nil
			}
			typed, err := largeRowTypedJSONWork(ctx, scratch, resolved, kind)
			if err != nil {
				return nil
			}
			if err := scratch.reserve(ctx, typed+uint64(len(resolved))*3+4096); err != nil {
				return err
			}
			value, err := decodeMetadataRecord(kind, resolved, reflect.Value{})
			if err != nil {
				return nil
			}
			loaded, err := encodeRetainedMetadataRecord(ctx, scratch, normalizedMetadataRecordValue(f.field, row.id, value))
			if err != nil {
				return fmt.Errorf("encode loaded %s: %w", name, err)
			}
			refs, err := p.references(ctx, p.requested, scratch, nil, nil, stored, encoded)
			if err != nil {
				return err
			}
			same = refs.equalDisplayData(refs.canonicalDisplayData(loaded), encoded)
			return nil
		}); err != nil {
			return true, err
		}
		if same {
			mark()
			return true, nil
		}
	}
	var bodies []largeRowBody
	if !offloadFields[name] {
		// Offloaded records compare revision bodies with the record's own
		// content; their complete members stay in the header.
		if bodies, err = largeRowBodies(ctx, kind, row.before, row.next); err != nil {
			return true, err
		}
	}
	placeholder := largeRowPlaceholders[0]
	left, nativeBodies, err := largeRowHeader(ctx, owner, row.before, bodies, placeholder)
	if err != nil {
		return true, err
	}
	right, oursBodies, err := largeRowHeader(ctx, owner, row.next, bodies, placeholder)
	if err != nil {
		return true, err
	}
	raw, canonicalBodies, rawBodies, err := largeRowCanonicalHeader(ctx, owner, p.frames, canonical, size, kind, bodies, placeholder)
	if err != nil {
		return true, err
	}
	sameStored := true
	for index := range bodies {
		same, err := legacyProjectStoredBodyEqual(ctx, owner, nativeBodies[index], canonical, rawBodies[index])
		if err != nil {
			return true, err
		}
		sameStored = sameStored && same
	}
	// The typed kernel keeps both encodings, the canonical header, the
	// load-normalized and display copies, the four member maps of the merge
	// and its result: four copies of each encoding beyond the encodings.
	baseRaw, ours := []byte(nil), []byte(nil)
	for index, value := range []reflect.Value{left, right} {
		encoded, err := encodeRetainedMetadataRecord(ctx, owner, value)
		if err != nil {
			return true, fmt.Errorf("encode %s rebase input: %w", name, err)
		}
		if index == 0 {
			baseRaw = encoded
		} else {
			ours = encoded
		}
	}
	if total := uint64(len(baseRaw)) + uint64(len(ours)) + uint64(len(raw)); total > uint64(metadataWorkBytes())/4 {
		return true, ErrMetadataWorkBudget
	} else if err := owner.reserve(ctx, total*4+64<<10); err != nil {
		return true, err
	}
	refs, err := p.references(ctx, p.requested, owner, left.Interface(), right.Interface(), raw)
	if err != nil {
		return true, err
	}
	if offloadMarked {
		// The complete-row offload comparison above already decided
		// storedRecordEqual; header bodies cannot stand in for it.
		sameStored = false
	}
	if sameStored && storedRecordEqual(p.tx, refs, name, raw, baseRaw) {
		mark()
		return true, nil
	}
	resolved, err := resolveDocumentMarkersOwned(ctx, owner, name, raw)
	if err != nil {
		return true, err
	}
	if err := owner.reserve(ctx, uint64(len(resolved))*4+1024); err != nil {
		return true, err
	}
	stored, err := decodeMetadataRecord(kind, resolved, reflect.Value{})
	if err != nil {
		return true, fmt.Errorf("rebase %s record: %w", name, err)
	}
	theirs, err := encodeRetainedMetadataRecord(ctx, owner, stored)
	if err != nil {
		return true, fmt.Errorf("encode canonical %s: %w", name, err)
	}
	loaded, normalized, err := largeRowNormalized(owner, ctx, f.field, row.id, stored, bodies)
	if err != nil {
		return true, err
	}
	if !normalized {
		return false, nil
	}
	mark()
	loaded = refs.canonicalDisplayData(loaded)
	// sameLoaded: every canonical body loads as the base body (encoded);
	// keptBodies: every body the writer left unchanged does.
	// mergeMetadataRecord skips a member whose encoding the writer kept.
	for index, body := range bodies {
		if !body.changed {
			continue
		}
		same, err := legacyProjectBodyEqual(ctx, owner, nativeBodies[index], oursBodies[index])
		if err != nil {
			return true, err
		}
		bodies[index].changed = !same
	}
	sameLoaded, keptBodies := true, true
	theirsChanged := make([]bool, len(bodies))
	for index, body := range bodies {
		same, err := legacyProjectBodyEqual(ctx, owner, nativeBodies[index], canonicalBodies[index])
		if err != nil {
			return true, err
		}
		sameLoaded = sameLoaded && same
		keptBodies = keptBodies && (same || body.changed)
		theirsChanged[index] = !same
	}
	if sameLoaded && refs.equalDisplayData(loaded, baseRaw) {
		// The row only lacks what the load fills in: no other write
		// changed it.
		return true, nil
	}
	merged, conflict, err := mergeMetadataRecord(baseRaw, ours, theirs, loaded)
	if err != nil {
		return true, err
	}
	// A body the writer replaced is a string member mergeMetadataRecord
	// decides by equality: ours when the canonical body is still the base
	// (or already ours), otherwise a conflict. Encoded equality is
	// jsonEqual here: an absent string loads as the empty string.
	for index, body := range bodies {
		if conflict || !body.changed || !theirsChanged[index] {
			continue
		}
		same, err := legacyProjectBodyEqual(ctx, owner, oursBodies[index], canonicalBodies[index])
		if err != nil {
			return true, err
		}
		conflict = !same
	}
	if conflict {
		return true, &metadataConflictError{keys: []metadataRecordKey{key}}
	}
	actualLeft, err := decodeMetadataRecord(kind, theirs, left)
	if err != nil {
		return true, err
	}
	actualRight, err := decodeMetadataRecord(kind, merged, right)
	if err != nil {
		return true, err
	}
	// rebaseRow keeps an image the merge reproduced exactly; the framed
	// bodies are the writer's own when every canonical body loads equal.
	mergedBodies := make([]metadataLogicalNode, len(bodies))
	for index, body := range bodies {
		mergedBodies[index] = canonicalBodies[index]
		if body.changed {
			mergedBodies[index] = oursBodies[index]
		}
	}
	if !sameLoaded || !reflect.DeepEqual(left.Interface(), actualLeft.Interface()) {
		if row.before, err = p.stageLargeRow(actualLeft, bodies, canonicalBodies); err != nil {
			return true, err
		}
	}
	if !keptBodies || !reflect.DeepEqual(right.Interface(), actualRight.Interface()) {
		if row.next, err = p.stageLargeRow(actualRight, bodies, mergedBodies); err != nil {
			return true, err
		}
	}
	if id := actualRight.FieldByName("ID").String(); id != row.id {
		if uint64(len(id)) > (uint64(metadataWorkBytes())-8192)/64 {
			return true, ErrMetadataWorkBudget
		}
		if err := p.work.reserve(ctx, uint64(len(id))*64+8192); err != nil {
			return true, err
		}
		row.id = id
	}
	return true, nil
}
