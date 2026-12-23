package store

import (
	"context"
	"io"
	"time"
)

// The read snapshot also supplied the event preimage, project versions
// and generation. Keep just the offsets, never the input reader or index.
func (f *projectArchiveFence) prepareArchivePatch(ctx context.Context, a *smallRecordAttempt, key RecordKey, now time.Time) (func() error, error) {
	release, err := a.owner.retain(ctx, 4*MetadataRecordPageMaxBytes+128<<10)
	if err != nil {
		return nil, err
	}
	defer release()
	if a.tx.dialect == "sqlite" && f.split.phase >= projectSplitCompact {
		if err := rejectCompactProjectAliases(ctx, a.tx, a.workspace, key.ID); err != nil {
			return nil, err
		}
	}
	var ranges [2]projectSplitPatchRange
	err = a.owner.withProjectParentRecord(ctx, a.tx, a.workspace, key.ID, MetadataRecordPageMaxBytes, func(input io.ReaderAt, size int64) error {
		part := legacySessionJSONPart{input: input, size: size}
		var fields map[string]legacySessionJSONPart
		if f.split.phase >= projectSplitCompact {
			index, err := projectSplitCompactHeader(ctx, part, key.ID, f.split.phase)
			if err != nil {
				return err
			}
			if !index.compact {
				if key.ID <= f.split.checkpoint {
					return errProjectSplitMismatch
				}
				// Batch keys are sorted in the checkpoint's byte order.
				if f.firstEmbedded == "" {
					f.firstEmbedded = key.ID
				}
			}
			fields = index.fields
		} else {
			// Preserve unrecognized legacy fields. Reject a lost phase
			// row even if the compact parent is otherwise well-formed.
			selected, err := projectBackfillFields(ctx, part, "id", "archivedAt", "updatedAt", projectSplitCompactKey)
			if err != nil {
				return err
			}
			id, err := projectBackfillID(selected["id"])
			if err != nil {
				return err
			}
			if id != key.ID || selected[projectSplitCompactKey].input != nil {
				return errProjectSplitMismatch
			}
			fields = selected
		}
		// Insert absent timestamps just after the mandatory ID. They may
		// share an insertion point and either may come first on the wire.
		for i, name := range []string{"archivedAt", "updatedAt"} {
			if v, present := fields[name]; present {
				ranges[i] = projectSplitPatchRange{offset: v.start, size: v.size}
			} else {
				id := fields["id"]
				ranges[i] = projectSplitPatchRange{offset: id.start + id.size, prefix: ",\"" + name + "\":"}
			}
		}
		f.sizes[key] = size
		return nil
	})
	if err != nil {
		return nil, err
	}
	if ranges[1].offset < ranges[0].offset {
		ranges[0], ranges[1] = ranges[1], ranges[0]
	}
	raw, err := encodeOwnedMetadataValue(ctx, a.owner, now)
	if err != nil {
		return nil, err
	}
	first, second := ranges[0], ranges[1]
	if err := a.owner.reserve(ctx, uint64(2*len(raw)+len(first.prefix)+len(second.prefix))+512); err != nil {
		return nil, err
	}
	middle := first.offset + first.size
	args := []any{first.offset, append([]byte(first.prefix), raw...), middle + 1, second.offset - middle, append([]byte(second.prefix), raw...), second.offset + second.size + 1}
	expr := "CAST(SUBSTR(CAST(data AS BLOB),1,?) || ? || SUBSTR(CAST(data AS BLOB),?,?) || ? || SUBSTR(CAST(data AS BLOB),?) AS BLOB)"
	switch a.tx.dialect {
	case "mysql":
		expr = "CONCAT(SUBSTR(data,1,?),?,SUBSTR(data,?,?),?,SUBSTR(data,?))"
	case "postgres":
		expr = "SUBSTR(data,1,?) || ?::bytea || SUBSTR(data,?,?) || ?::bytea || SUBSTR(data,?)"
	}
	return a.recordPatch(ctx, "projects", key.ID, expr, args), nil
}

// The metadata stamp alone cannot rule out a new nested aggregate in a
// project child row. After the journal flush the only permitted unnumbered
// row is this transaction's own marker. SQLite has already numbered it.
func (f *projectArchiveFence) checkArchiveHead(ctx context.Context, a *smallRecordAttempt, extra int64) error {
	id := a.base.workspaceID
	want := f.head + extra
	if a.tx.journalToken == "" {
		return ErrRecordJournalCoverage
	}
	own, wantCount := "", 0
	if a.tx.dialect == "sqlite" {
		want++
	} else {
		// flushRecordJournalRows appends the journal marker after the
		// domain event. Both remain on the transaction until commit.
		queue := a.tx.sequencing
		if len(queue) < 2 || queue[len(queue)-1].workspaceID != id {
			return ErrRecordJournalCoverage
		}
		own, wantCount = queue[len(queue)-1].eventID, 1
	}
	var head int64
	var pending string
	var count int
	err := a.tx.QueryRowContext(ctx, `SELECT h.head, q.pending, q.n
		FROM workspace_record_journal_heads h CROSS JOIN
		(SELECT COALESCE(MAX(u.id),'') AS pending, COUNT(*) AS n
		 FROM (SELECT id FROM record_journal WHERE workspace_id=? AND seq IS NULL LIMIT 2) u) q
		WHERE h.workspace_id=?`, id, id).Scan(&head, &pending, &count)
	if err != nil {
		return err
	}
	// A non-SQLite archive always appends one journal marker, which
	// cannot be sequenced by a different transaction before commit.
	if head != want || pending != own || count != wantCount {
		return ErrConcurrentWrite
	}
	return nil
}
