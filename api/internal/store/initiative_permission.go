package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// InitiativePermission returns the workspace setting that limits who may edit
// initiatives.
func (s *SQLiteStore) InitiativePermission(ctx context.Context, access AccessContext) (permission string, err error) {
	err = s.readAtAccessEpoch(ctx, access, func(tx *sqlTx) error {
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings' AND record_key='initiativePermission'`, access.policy.workspace).Scan(&raw)
		if err == nil {
			return json.Unmarshal(raw, &permission)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Settings that were never split into records are part of the root.
		var root sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT `+s.jsonText("data", "workspaceSettings.initiativePermission")+` FROM workspace_states WHERE workspace_key=?`, access.policy.workspace).Scan(&root)
		permission = root.String
		return err
	})
	return permission, err
}

// ProjectTemplateInitiatives returns the initiatives that a project template
// names, none when there is no such template.
func (s *SQLiteStore) ProjectTemplateInitiatives(ctx context.Context, access AccessContext, id string) (initiatives []string, err error) {
	err = s.readAtAccessEpoch(ctx, access, func(tx *sqlTx) error {
		var raw sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT `+s.jsonText("data", "initiativeIds")+` FROM workspace_metadata_records WHERE workspace_key=? AND field='projectTemplates' AND `+s.metadataRecordKeyEquals("record_key", "?"), access.policy.workspace, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !raw.Valid {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal([]byte(raw.String), &initiatives)
	})
	return initiatives, err
}

// readAtAccessEpoch runs read in one snapshot with the policy epoch. It fails
// with ErrResourceAccessChanged when the epoch is no longer the one of access.
func (s *SQLiteStore) readAtAccessEpoch(ctx context.Context, access AccessContext, read func(*sqlTx) error) error {
	if err := access.checkBinding(s); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	epoch, err := readAuthzEpoch(ctx, tx, access.WorkspaceID)
	if err != nil {
		return err
	}
	if epoch != access.AuthzEpoch {
		return ErrResourceAccessChanged
	}
	return read(tx)
}
