package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

const projectMilestoneField = "projectMilestones"

var errProjectMilestoneRow = errors.New("invalid project milestone row")

// ParentID is storage-only. Old imports can have an empty ProjectID, which
// must stay empty on the wire. Keep the two identities first in the encoding
// so the long-key collision check never transfers a description or history.
type projectMilestoneRow struct {
	ParentID string `json:"milestoneProjectId"`
	domain.ProjectMilestone
}

func validMilestoneRowID(id string) bool {
	return id != "" && len(id) <= 191 && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

// Both formats support a point lookup and an indexed range per parent.
// A digest locates a candidate only. Check its identity before using it.
func projectMilestoneKey(project, id string) RecordKey {
	key := strconv.Itoa(len(project)) + ":" + project + ":" + id
	if len(key) > 191 {
		key = fmt.Sprintf("h%x:%x", sha256.Sum256([]byte(project)), sha256.Sum256([]byte(id)))
	}
	return RecordKey{Kind: projectMilestoneField, ID: key}
}

// writeProjectMilestoneRows mirrors the caller's complete, independently
// owned images of one project. The caller fences the project, its permissions
// and the split phase in this transaction. nil denotes creation or deletion.
func (s *SQLiteStore) writeProjectMilestoneRows(ctx context.Context, tx *sqlTx, workspace string, before, after *domain.Project) (err error) {
	if tx.writeErr != nil {
		return tx.writeErr
	}
	defer func() {
		if err != nil {
			tx.writeErr = err
		}
	}()
	if tx.database != s.db || !validMilestoneRowID(workspace) || before == nil && after == nil {
		return errProjectMilestoneRow
	}
	if before == nil {
		before = &domain.Project{ID: after.ID}
	}
	if after == nil {
		after = &domain.Project{ID: before.ID}
	}
	project := before.ID
	if !validMilestoneRowID(project) || project != after.ID {
		return errProjectMilestoneRow
	}
	old, next := before.Milestones, after.Milestones
	if len(old) == 0 && len(next) == 0 {
		return ctx.Err()
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 16384+128*(uint64(len(old))+uint64(len(next)))); err != nil {
		return err
	}
	valid := func(m *domain.ProjectMilestone) bool {
		return validMilestoneRowID(m.ID) && (m.ProjectID == "" || m.ProjectID == project)
	}
	positions := make(map[string]int, max(len(old), len(next)))
	for i := range old {
		m := &old[i]
		if _, found := positions[m.ID]; found || !valid(m) {
			return errProjectMilestoneRow
		}
		positions[m.ID] = i
	}
	for i := range next {
		if err := ctx.Err(); err != nil {
			return err
		}
		m := &next[i]
		previous, found := positions[m.ID]
		if !valid(m) || found && previous < 0 {
			return errProjectMilestoneRow
		}
		positions[m.ID] = -1
		if found && previous == i && metadataValueEqual(reflect.ValueOf(&old[i]).Elem(), reflect.ValueOf(m).Elem()) {
			continue
		}
		if err := s.writeProjectMilestoneRow(ctx, tx, workspace, project, m, i); err != nil {
			return err
		}
	}
	for i := range old {
		if positions[old[i].ID] >= 0 {
			if err := s.writeProjectMilestoneRow(ctx, tx, workspace, project, &old[i], -1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SQLiteStore) writeProjectMilestoneRow(ctx context.Context, tx *sqlTx, workspace, project string, m *domain.ProjectMilestone, order int) error {
	key := metadataRecordKey{projectMilestoneField, projectMilestoneKey(project, m.ID).ID}
	insert := false
	if key.key[0] == 'h' {
		found, err := tx.lockLongMilestoneRow(ctx, workspace, key, project, m.ID)
		if err != nil {
			return err
		}
		insert = !found
	}
	if order < 0 {
		if insert {
			return nil // Not yet backfilled. Do not delete a concurrent insert.
		}
		return deleteMetadataRecordRow(ctx, tx, workspace, key)
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	raw, err := encodeOwnedMetadataValue(ctx, owner, projectMilestoneRow{project, *m})
	if err != nil {
		return err
	}
	if insert {
		return tx.insertProjectMilestoneRow(ctx, workspace, key, order, raw)
	}
	return writeOwnedMetadataRecordRow(ctx, s, tx, workspace, key, metadataRecord{data: raw, order: order}, nil)
}

// Compare the exact escaped identity prefix. The trailing comma prevents a
// proper prefix of an ID matching a longer ID. The writer uses the same JSON
// escaping and rejects NULs in both IDs.
func (tx *sqlTx) lockLongMilestoneRow(ctx context.Context, workspace string, key metadataRecordKey, project, id string) (bool, error) {
	prefix, err := json.Marshal(struct {
		ParentID string `json:"milestoneProjectId"`
		ID       string `json:"id"`
	}{project, id})
	if err != nil {
		return false, err
	}
	prefix[len(prefix)-1] = ','
	query := `SELECT SUBSTR(data,1,?) FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`
	if tx.dialect != "sqlite" {
		query += " FOR UPDATE"
	}
	var stored []byte
	err = tx.QueryRowContext(ctx, query, len(prefix), workspace, key.field, key.key).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bytes.Equal(stored, prefix) {
		return false, errProjectMilestoneRow
	}
	return true, nil
}

// A missing long key is not locked on every database. A plain INSERT lets
// the unique index reject a concurrent collision instead of overwriting it.
func (tx *sqlTx) insertProjectMilestoneRow(ctx context.Context, workspace string, key metadataRecordKey, order int, data []byte) error {
	tx.metadataWritten = true
	_, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`,
		workspace, key.field, key.key, order, StripJSONNUL(data))
	return err
}
