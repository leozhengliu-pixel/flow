package store

import (
	"context"
	"database/sql"
	"errors"
)

const oauthAccessKeyShapeMigrationVersion = 1043

// Establish the collection before serving exchanges on databases whose old
// workspace roots have a null key collection.
func (s *SQLiteStore) migrateOAuthAccessKeyShape(ctx context.Context) error {
	for _, workspace := range s.WorkspaceKeys() {
		if err := s.prepareOAuthAccessKeyShape(ctx, workspace); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) prepareOAuthAccessKeyShape(ctx context.Context, workspace string) error {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ready, err := s.oauthAccessKeyShapeReady(ctx, tx, workspace)
	if err != nil || ready {
		return err
	}
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	if err := ensureOAuthMetadataShape(ctx, tx, workspace, "apiKeys", "array", lock); err != nil {
		// A historical inline key collection still needs the legacy writer.
		if errors.Is(err, ErrMetadataFieldInline) || errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) oauthAccessKeyShapeReady(ctx context.Context, tx *sqlTx, workspace string) (bool, error) {
	var shape sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT "+s.jsonText("data", metadataCollectionsKey+".apiKeys")+" FROM workspace_states WHERE workspace_key=?", workspace).Scan(&shape)
	return shape.String == "array", err
}
