package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"flow/api/internal/domain"
)

// A v2 marker alone cannot certify a projection. Check the actual physical
// ID spans, independent of their relative positions in the parent.
func parseProjectSplitDisplayRefs(m projectSplitCompactMarker, leadID, creatorID []byte) (projectSplitDisplayRefs, error) {
	var d projectSplitDisplayRefs
	read := func(raw []byte, id *string) bool {
		if raw == nil {
			return true
		}
		if len(raw) > 191*6+2 || json.Unmarshal(raw, id) != nil || !validProjectChildID(*id) {
			return false
		}
		encoded, err := json.Marshal(*id)
		return err == nil && bytes.Equal(raw, encoded)
	}
	if !m.v2 || m.flags&^displayFlags != 0 || leadID == nil && creatorID == nil ||
		(m.flags != 0) != (creatorID != nil) || !read(leadID, &d.leadID) || !read(creatorID, &d.creatorID) {
		return projectSplitDisplayRefs{}, errProjectSplitMismatch
	}
	d.creator, d.explicitID = m.flags&displayCreatorPointer != 0, m.flags&displayCreatorScalar != 0
	return d, nil
}

func (index *projectSplitCompactIndex) parseDisplay() error {
	if index.fields["lead"].input != nil || index.fields["creator"].input != nil {
		return errProjectSplitMismatch
	}
	var ids [2][]byte
	for i, key := range []string{"leadId", "creatorId"} {
		p, ok := index.fields[key]
		if !ok {
			continue
		}
		if p.size < 3 || p.size > 191*6+2 {
			return errProjectSplitMismatch
		}
		ids[i] = make([]byte, p.size)
		if _, err := p.input.ReadAt(ids[i], p.start); err != nil {
			return err
		}
	}
	d, err := parseProjectSplitDisplayRefs(index.marker, ids[0], ids[1])
	if err != nil {
		return err
	}
	index.display = &d
	return nil
}

// The caller owns the unredacted project and has already checked its
// visibility. Decode each role separately even when the two IDs match.
func (d *projectSplitDisplayRefs) restore(ctx context.Context, owner *ResourceRead, tx *sqlTx, workspace string, project *domain.Project) error {
	if d == nil {
		return ctx.Err()
	}
	if owner == nil || owner.closed || project == nil {
		return ErrMetadataRecordQuery
	}
	// Inline directory extraction installs a temporary source. Do not
	// overwrite an existing source or retain frames on the result owner.
	scratch := &ResourceRead{store: owner.store, allowance: owner.allowance}
	defer scratch.Close()
	users, err := d.resolve(ctx, scratch, tx, workspace)
	if err != nil {
		return err
	}
	var lead, creator *domain.User
	decode := func(id string, dst **domain.User) error {
		raw := users[id]
		cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, cost); err != nil {
			return err
		}
		return json.Unmarshal(raw, dst)
	}
	if d.leadID != "" {
		if err := decode(d.leadID, &lead); err != nil {
			return err
		}
	}
	if d.creator {
		if err := decode(d.creatorID, &creator); err != nil {
			return err
		}
	}
	project.Lead, project.Creator, project.CreatorID = lead, creator, ""
	if d.explicitID {
		project.CreatorID = d.creatorID
	}
	return nil
}

func (w *projectSplitCompactWriter) expandDisplay(d *projectSplitDisplayRefs, owner *ResourceRead, tx *sqlTx, workspace string) error {
	if d == nil {
		return w.ctx.Err()
	}
	users, err := d.resolve(w.ctx, owner, tx, workspace)
	if err != nil {
		return err
	}
	if d.leadID != "" {
		if err := w.text(`,"lead":`); err != nil {
			return err
		}
		if _, err := w.Write(users[d.leadID]); err != nil {
			return err
		}
	}
	if d.creator {
		if err := w.text(`,"creator":`); err != nil {
			return err
		}
		if _, err := w.Write(users[d.creatorID]); err != nil {
			return err
		}
	}
	if d.explicitID {
		if err := w.text(`,"creatorId":`); err != nil {
			return err
		}
		raw, err := json.Marshal(d.creatorID)
		if err != nil {
			return err
		}
		_, err = w.Write(raw)
		return err
	}
	return nil
}

func displayDirectoryVersion(ctx context.Context, tx *sqlTx, workspace, lock string) (int64, error) {
	var version int64
	err := tx.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'"+lock, workspace).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil && (databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572") {
		return 0, errors.Join(ErrConcurrentWrite, err)
	}
	return version, err
}

func checkDisplayVersion(ctx context.Context, tx *sqlTx, workspace string, expected int64) error {
	if expected == 0 {
		return nil
	}
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE NOWAIT"
	}
	got, err := displayDirectoryVersion(ctx, tx, workspace, lock)
	if err != nil {
		return err
	}
	if got != expected {
		return errFieldVersionConflict
	}
	return nil
}

// A locking parent read cannot establish that role objects in the
// transaction's consistent read still name the current users. Before a
// writer consumes a logical preimage, compare and pin that snapshot too.
func (d *projectSplitDisplayRefs) pinPreimage(ctx context.Context, tx *sqlTx, workspace string) error {
	if d == nil || d.leadID == "" && !d.creator {
		return ctx.Err()
	}
	version, err := displayDirectoryVersion(ctx, tx, workspace, "")
	if err != nil {
		return err
	}
	if version <= 0 {
		return ErrConcurrentWrite
	}
	return checkDisplayVersion(ctx, tx, workspace, version)
}

func (index *projectSplitCompactIndex) hasDisplayFields() bool {
	return index.fields["lead"].input != nil || index.fields["creator"].input != nil || index.fields["creatorId"].input != nil
}

// Prepare a physical encoding in the same snapshot as the input. A
// compaction pass returns the version to its separate write transaction.
// Ordinary writers verify it immediately and hold the lock until commit.
func (index *projectSplitCompactIndex) prepareDisplay(ctx context.Context, tx *sqlTx, workspace string, m projectSplitCompactMarker, pass *int64) error {
	if index.compact {
		return errProjectSplitMismatch
	}
	if !index.hasDisplayFields() {
		return ctx.Err()
	}
	strict := pass == nil && tx.projectSplit != nil && tx.projectSplit.phase == projectSplitComplete
	var version int64
	if index.fields["lead"].input != nil || index.fields["creator"].input != nil {
		var err error
		version, err = displayDirectoryVersion(ctx, tx, workspace, "")
		if err != nil {
			return err
		}
		if version <= 0 {
			if strict {
				return ErrRecordJournalCoverage
			}
			return ctx.Err()
		}
	}
	if err := checkProjectSplitDisplay(ctx, tx, workspace, index, m); err != nil {
		// Existing mixed workspaces can have a retired member whose historic
		// display is not reproducible. Preserve those exact v1 spans.
		if !strict && errors.Is(err, errProjectSplitMismatch) {
			return ctx.Err()
		}
		return err
	}
	if pass != nil {
		*pass = version
		return ctx.Err()
	}
	return checkDisplayVersion(ctx, tx, workspace, version)
}

// Each retained member has exactly one opening brace or comma. The
// projection's opening brace becomes a comma. Count the escaped ID bytes.
func (index *projectSplitCompactIndex) compactBytes(m projectSplitCompactMarker) (int, error) {
	n := int64(len(`,"_flowProjectSplit":}`) + 47)
	if index.display != nil {
		raw, err := index.display.encode(m)
		if err != nil {
			return 0, err
		}
		n = int64(len(raw))
	}
	for _, span := range index.ordinary {
		if index.display == nil || !span.role {
			n += span.size + 1
		}
	}
	if n > metadataLogicalFrameBytes {
		return 0, ErrMetadataWorkBudget
	}
	return int(n), nil
}
