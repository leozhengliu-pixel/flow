package store

import (
	"context"
	"database/sql"
	"errors"

	"flow/api/internal/domain"
)

// The two offsets must describe the same bytes at preparation and execution.
// Read length, live version and generation in one statement, including on
// READ COMMITTED. A same-length edit still advances the version.
type projectResourceImage struct {
	size, version int64
	generation    string
}

func (a *smallRecordAttempt) projectResourceImage(ctx context.Context, id, lock string) (projectResourceImage, error) {
	var image projectResourceImage
	var workspace, field, key string
	err := a.tx.QueryRowContext(ctx, "SELECT "+metadataByteLength(a.tx.dialect, "p.data")+`,v.version,m.generation,p.workspace_key,p.field,p.record_key
 FROM workspace_metadata_records p
 JOIN record_versions v ON v.workspace_key=p.workspace_key AND v.field=p.field AND v.record_key=p.record_key
 JOIN record_journal_mode m ON m.id=1 AND m.enabled=1 AND m.capturing=1
 WHERE p.workspace_key=? AND p.field='projects' AND p.record_key=? AND v.deleted=0`+lock, a.workspace, id).Scan(&image.size, &image.version, &image.generation, &workspace, &field, &key)
	if errors.Is(err, sql.ErrNoRows) || databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" {
		return image, errors.Join(ErrConcurrentWrite, err)
	}
	if err == nil && (image.size <= 0 || image.version <= 0 || image.generation == "" || workspace != a.workspace || field != "projects" || key != id) {
		return image, ErrRecordJournalCoverage
	}
	return image, err
}

// Preparation runs before locking the member and project. Pin the phase
// only after both locks are held, as in the progress writer. Never use a
// whole-row JSON conversion once an independent history can exist.
func (a *smallRecordAttempt) prepareProjectResourcePatch(ctx context.Context, f *projectResourceFence, updated domain.Project) (func() error, error) {
	return a.prepareResourceUpdate(ctx, f, updated, nil)
}

func (a *smallRecordAttempt) prepareResourceUpdate(ctx context.Context, f *projectResourceFence, updated domain.Project, association *projectResourceAssociation) (func() error, error) {
	state, err := readProjectSplitState(ctx, a.tx, a.base.workspaceID)
	if err != nil {
		return nil, err
	}
	dual := state.phase >= projectSplitDualWrite
	var patch func() error
	if dual {
		if f.blob {
			return nil, errProjectChildRows
		}
		if association != nil && state.phase >= projectSplitCompact {
			return association.prepare(ctx, a, f, updated, state.phase)
		}
		patch, err = a.prepareSplitResourcePatch(ctx, f.project.ID, updated, state.phase)
	} else {
		patch, err = a.prepareRecordJSONPatch(ctx, "projects", f.physicalKey(), []string{"resources", "updatedAt"}, []any{updated.Resources, updated.UpdatedAt})
	}
	if err != nil {
		return nil, err
	}
	if state.phase >= projectSplitCompact {
		// Only this narrow patch can preserve a compact parent. It pins
		// its own phase without authorizing any embedded write in the tx.
		return patch, nil
	}
	return func() error {
		current, err := a.tx.projectSplitDualWrite(ctx, a.workspace)
		if err != nil {
			return err
		}
		if current != dual || a.tx.projectSplit.id != a.base.workspaceID {
			return ErrConcurrentWrite
		}
		return patch()
	}, nil
}

func (a *smallRecordAttempt) prepareSplitResourcePatch(ctx context.Context, id string, updated domain.Project, phase int) (func() error, error) {
	return a.splitResourcePatch(ctx, id, updated, phase, nil)
}

func (a *smallRecordAttempt) splitResourcePatch(ctx context.Context, id string, updated domain.Project, phase int, association *projectResourceAssociation) (func() error, error) {
	before, err := a.projectResourceImage(ctx, id, "")
	if err != nil {
		return nil, err
	}
	if before.size > metadataLogicalFrameBytes {
		return nil, ErrMetadataWorkBudget
	}
	if err := a.owner.reserve(ctx, 64<<10+6*uint64(min(before.size, MetadataRecordPageMaxBytes))); err != nil {
		return nil, err
	}
	reader := &canonicalMetadataReader{ctx: ctx, tx: a.tx, workspace: a.workspace, key: RecordKey{Kind: "projects", ID: id}, size: before.size, pageBytes: MetadataRecordPageMaxBytes}
	var ranges [2]projectSplitPatchRange
	var compact bool
	if phase >= projectSplitCompact {
		var marker projectSplitCompactMarker
		ranges, compact, err = a.compactResourceRanges(ctx, reader, phase, &marker, association)
		if err == nil && association != nil {
			association.image, association.marker, association.compact = before, marker, compact
		}
	} else {
		ranges, err = projectSplitPatchRanges(ctx, reader, before.size)
	}
	if err != nil {
		// A concurrent replacement can leave a mixed stream of two versions.
		if now, e := a.projectResourceImage(ctx, id, ""); e != nil {
			return nil, e
		} else if now != before {
			return nil, ErrConcurrentWrite
		}
		return nil, err
	}
	size := before.size
	var value [2][]byte
	for i, r := range ranges {
		var field any = updated.Resources
		if r.field == "updatedAt" {
			field = updated.UpdatedAt
		}
		raw, err := encodeOwnedMetadataValue(ctx, a.owner, field)
		if err != nil {
			return nil, err
		}
		if err := a.owner.reserve(ctx, uint64(2*len(raw)+len(r.prefix))); err != nil {
			return nil, err
		}
		value[i] = StripJSONNUL(raw)
		if r.prefix != "" {
			value[i] = append([]byte(r.prefix), value[i]...)
		}
		size += int64(len(value[i])) - r.size
	}
	if size > metadataLogicalFrameBytes {
		return nil, ErrMetadataWorkBudget
	}

	// Zero-based half-open ranges become one-based binary substrings. Keep
	// the unmodified bytes in SQL, including unknown fields and signed zero.
	first, second := ranges[0], ranges[1]
	middle := first.offset + first.size
	args := []any{first.offset, value[0], middle + 1, second.offset - middle, value[1], second.offset + second.size + 1, a.workspace, "projects", id}
	expr := "CAST(SUBSTR(CAST(data AS BLOB),1,?) || ? || SUBSTR(CAST(data AS BLOB),?,?) || ? || SUBSTR(CAST(data AS BLOB),?) AS BLOB)"
	switch a.tx.dialect {
	case "mysql":
		expr = "CONCAT(SUBSTR(data,1,?),?,SUBSTR(data,?,?),?,SUBSTR(data,?))"
	case "postgres":
		expr = "SUBSTR(data,1,?) || ?::bytea || SUBSTR(data,?,?) || ?::bytea || SUBSTR(data,?)"
	}
	return func() error {
		if phase >= projectSplitCompact {
			if err := a.lockResourceSplitPhase(ctx, id, phase, compact); err != nil {
				return err
			}
		}
		lock := ""
		if a.shareLock != "" {
			lock = a.shareLock + " NOWAIT"
		}
		current, err := a.projectResourceImage(ctx, id, lock)
		if err != nil {
			return err
		}
		if current != before {
			return ErrConcurrentWrite
		}
		stamp, err := readMetadataStampWithCoverage(ctx, a.tx, a.workspace)
		if err != nil {
			return err
		}
		if stamp != a.base {
			return errMutationCopyStale
		}
		if association != nil && association.usersVersion != 0 {
			if err := checkDisplayVersion(ctx, a.tx, a.workspace, association.usersVersion); err != nil {
				return err
			}
		}
		a.tx.metadataWritten = true
		_, err = a.tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data="+expr+" WHERE workspace_key=? AND field=? AND record_key=?", args...)
		return err
	}, nil
}
