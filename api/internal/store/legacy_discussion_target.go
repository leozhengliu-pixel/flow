package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"reflect"
)

// Return a conflict to the caller only after mutationAttempts exits. Retrying
// the callback against a newly created issue with the same ID is unsafe.
var errLegacyDiscussionTargetChanged = errors.New("legacy discussion target changed")

type legacyDiscussionTarget struct {
	generation string
	version    int64
}

// Capture the version in the very same read transaction as the streamed
// issue fingerprints. Preserve missing targets until after the callback so
// it can still return its own not-found error or ErrNoMutation.
func (r *legacyDiscussionAttempt) discussionTarget(ctx context.Context, tx *sqlTx, id string) (legacyDiscussionTarget, error) {
	var target legacyDiscussionTarget
	release, err := r.targetScratch(ctx, id, 0)
	if err != nil {
		return target, err
	}
	defer release()
	where, args := recordFencePredicate(r.workspace, []RecordKey{{Kind: "issues", ID: id}}, tx.dialect == "sqlite")
	query := "SELECT version,generation FROM record_versions CROSS JOIN record_journal_mode WHERE " + where +
		" AND deleted=0 AND id=1 AND enabled=1 AND capturing=1 AND " + r.Owner.byteLength("generation") + "<=64"
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return target, err
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&target.version, &target.generation); err != nil {
			return target, err
		}
		if rows.Next() {
			return target, ErrRecordJournalCoverage
		}
	}
	return target, rows.Err()
}

func (r *legacyDiscussionAttempt) targetScratch(ctx context.Context, id string, extra uint64) (func(), error) {
	keys := uint64(len(r.workspace)) + uint64(len(id))
	if keys > uint64(metadataWorkBytes())/8 {
		return nil, ErrMetadataWorkBudget
	}
	return r.Owner.retain(ctx, 64<<10+keys*8+extra)
}

// LockForPersistence locks existing rows only. Check the exact physical key
// and raw preimage before any content writes. Each chunk is a current read
// even on MySQL where a plain read may still see the earlier stamp snapshot.
func (r *legacyDiscussionAttempt) checkDiscussionTarget(ctx context.Context, tx *sqlTx, id string) error {
	if r.inputs.TargetIssueOrdinal < 0 || r.target.version <= 0 || r.target.generation == "" {
		return errLegacyDiscussionTargetChanged
	}
	release, err := r.targetScratch(ctx, id, 4*metadataRecordChunkBytes)
	if err != nil {
		return err
	}
	defer release()
	base, found, err := r.discussionTargetFingerprint(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		return errLegacyDiscussionTargetChanged
	}
	sqlite := tx.dialect == "sqlite"
	key, args := bindBootstrapRecordKeys("id", []string{id}, sqlite)
	body := "data"
	if sqlite {
		body = "CAST(data AS BLOB)"
	}
	length := r.Owner.byteLength
	query := "SELECT workspace_key,id," + length("data") + ",SUBSTR(" + body + ",?,?) FROM issue_records WHERE workspace_key=? AND " +
		length("workspace_key") + "=? AND " + length("id") + "=? AND " + key + fenceLock(tx, true)
	args = append([]any{int64(1), metadataRecordChunkBytes, r.workspace, len(r.workspace), len(id)}, args...)
	hash := sha256.New()
	var size int64
	for offset := int64(0); ; {
		args[0] = offset + 1
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return errLegacyDiscussionTargetChanged
		}
		var workspace, physical string
		var total int64
		var chunk []byte
		if err := rows.Scan(&workspace, &physical, &total, &chunk); err != nil {
			rows.Close()
			return err
		}
		if rows.Next() || workspace != r.workspace || physical != id {
			rows.Close()
			return errLegacyDiscussionTargetChanged
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if offset == 0 {
			size = total
			if size > metadataLogicalFrameBytes {
				return ErrMetadataWorkBudget
			}
		}
		if size != total || int64(len(chunk)) != min(int64(metadataRecordChunkBytes), size-offset) {
			return io.ErrUnexpectedEOF
		}
		hash.Write(chunk)
		offset += int64(len(chunk))
		if offset == size {
			break
		}
	}
	if [32]byte(hash.Sum(nil)) != base {
		return errLegacyDiscussionTargetChanged
	}
	return nil
}

func (r *legacyDiscussionAttempt) checkDiscussionVersion(ctx context.Context, tx *sqlTx, id string) error {
	if tx.dialect != "sqlite" {
		key := RecordKey{"issues", id}
		versions, err := tx.lockRecordVersions(r.workspace, []RecordKey{key}, true)
		if err != nil {
			return err
		}
		if versions[key].deleted || versions[key].version != r.target.version {
			return errLegacyDiscussionTargetChanged
		}
		return nil
	}
	current, err := r.discussionTarget(ctx, tx, id)
	if err != nil {
		return err
	}
	if current != r.target {
		return errLegacyDiscussionTargetChanged
	}
	return nil
}

// A native image already contains the selected issue. Compare the immutable
// pre-callback occurrence, before actor and display rewrites, using the same
// streamed normalization as the persistence writer. Never substitute a peer
// record read after the callback for this preimage.
func (r *legacyDiscussionAttempt) discussionTargetFingerprint(ctx context.Context, id string) ([32]byte, bool, error) {
	if r.base.loaded["issue"] {
		base, found, err := r.base.fingerprint(ctx, "issue", "", id)
		return base.stored, found, err
	}
	var result [32]byte
	index, _, _ := metadataLogicalField("issues")
	err := r.Stored.fields[index].Children(ctx, func(ordinal reflect.Value, node metadataLogicalNode) error {
		if int(ordinal.Int()) != r.inputs.TargetIssueOrdinal {
			return nil
		}
		work := &ResourceRead{store: r.Owner.store}
		defer work.Close()
		if err := work.reserve(ctx, logicalJSONStreamWork); err != nil {
			return err
		}
		frames, err := newMetadataLogicalBuilder(ctx)
		if err != nil {
			return err
		}
		defer frames.Close()
		spool, err := legacyIssueStoredJSON(ctx, work, frames, node)
		if err != nil {
			return err
		}
		defer spool.Close()
		hash := sha256.New()
		if _, err := io.CopyBuffer(hash, io.NewSectionReader(spool, 0, spool.bytes), make([]byte, metadataRecordChunkBytes)); err != nil {
			return err
		}
		copy(result[:], hash.Sum(nil))
		return errMetadataAggregateStop
	})
	if errors.Is(err, errMetadataAggregateStop) {
		return result, true, nil
	}
	return result, false, err
}
