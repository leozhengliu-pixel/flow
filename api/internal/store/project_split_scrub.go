package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

var errScrubLockConflict = errors.New("personal scrub lock contention")

func scrubConflict(err error) error {
	if databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" || databaseDeadlock(err) || sqliteBusy(err) {
		return errors.Join(ErrConcurrentWrite, errScrubLockConflict, err)
	}
	return err
}

// Erasure must see even a partially filled project. Acquire locks in the
// backfill order and retain them through the last child and parent rewrite.
func lockProjectScrub(ctx context.Context, tx *sqlTx, workspace, id string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE NOWAIT"
	}
	var key, stable string
	err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?"+lock, workspace).Scan(&key, &stable)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConcurrentWrite
	}
	if err != nil {
		return err
	}
	if key != workspace || stable != id || !validProjectSplitWorkspace(id) {
		return ErrConcurrentWrite
	}
	_, err = queryProjectSplitState(ctx, tx, id, lock)
	if errors.Is(err, sql.ErrNoRows) {
		if err = tx.ensureProjectSplitState(ctx, id); err == nil {
			_, err = queryProjectSplitState(ctx, tx, id, lock)
		}
	}
	return err
}

// Generic erasure sorts object keys. A child instead has an identity prefix
// and a typed wire order. Re-encode only a canonical input and only when
// the complete scrubbed value round trips, including unknown fields and
// numbers in rich text. Never reconstruct a missing copy from another row.
func (s *SQLiteStore) scrubProjectEncoding(ctx context.Context, table string, keys []string, raw, scrubbed []byte) ([]byte, error) {
	var makeRow func() any
	switch {
	case table == "workspace_content_records" && len(keys) == 3 && keys[0] == projectCommentKind:
		makeRow = func() any { return new(projectCommentRow) }
	case table == "workspace_content_records" && len(keys) == 3 && keys[0] == projectRevisionKind:
		makeRow = func() any { return new(projectRevisionRow) }
	case table == "workspace_metadata_records" && len(keys) == 2 && keys[0] == projectMilestoneField:
		makeRow = func() any { return new(projectMilestoneRow) }
	default:
		return scrubbed, nil
	}
	// Charge both typed round trips and the generic equality check before
	// decoding. The caller still owns its input and anonymized output.
	cost, err := metadataAggregatePayloadJSONWork(ctx, scrubbed)
	if err != nil {
		return nil, err
	}
	prior, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return nil, err
	}
	_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(prior+2*cost+16384))
	if err != nil {
		return nil, err
	}
	defer release()
	encode := func(data []byte, dst any) []byte {
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		if err := d.Decode(dst); err != nil {
			return nil
		}
		encoded, err := marshalMetadataRecord(dst)
		if err != nil {
			return nil
		}
		return encoded
	}
	if !bytes.Equal(encode(raw, makeRow()), raw) {
		return scrubbed, nil
	}
	row := makeRow()
	next := encode(scrubbed, row)
	var generic any
	if next == nil || !bytes.Equal(encode(next, &generic), scrubbed) {
		return scrubbed, nil
	}
	switch value := row.(type) {
	case *projectCommentRow:
		if value.ID != keys[2] {
			return scrubbed, nil
		}
	case *projectRevisionRow:
		if value.ID != keys[2] || value.ProjectID != "" && value.ProjectID != keys[1] {
			return scrubbed, nil
		}
	case *projectMilestoneRow:
		if projectMilestoneKey(value.ParentID, value.ID).ID != keys[1] || value.ProjectID != "" && value.ProjectID != value.ParentID {
			return scrubbed, nil
		}
	}
	// Both encodings have identical fields. Keep only the output charged
	// to the outer scrub lease once this helper releases its scratch.
	if len(next) != len(scrubbed) {
		return scrubbed, nil
	}
	copy(scrubbed, next)
	return scrubbed, nil
}
