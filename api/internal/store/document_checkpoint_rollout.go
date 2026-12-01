package store

import (
	"context"
	"errors"
	"fmt"
)

const documentCheckpointRolloutSchemaVersion = 39

func (config DatabaseConfig) documentCheckpointsRequested() bool {
	if config.DocumentCheckpoints != nil {
		return *config.DocumentCheckpoints
	}
	switch normalizeDatabaseDriver(config.Driver) {
	case "mysql", "postgres":
		return true
	default:
		return false
	}
}

func (s *SQLiteStore) createDocumentCheckpointRollout(ctx context.Context, fresh, legacyPacking bool) error {
	options := ""
	if s.dialect == "mysql" {
		options = " ENGINE=InnoDB"
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS document_checkpoint_rollout (
		id INTEGER PRIMARY KEY, confirmed INTEGER NOT NULL, legacy_packing INTEGER NOT NULL
	)`+options); err != nil {
		return err
	}
	// A running older writer has already installed the base schema. On an
	// upgrade, adding the new schema does not establish writer compatibility.
	_, err := s.db.ExecContext(ctx, `INSERT INTO document_checkpoint_rollout(id,confirmed,legacy_packing) VALUES(1,?,?) ON CONFLICT(id) DO NOTHING`, boolInt(fresh), boolInt(legacyPacking))
	return err
}

// RefreshDocumentCheckpointRollout lets a running server observe the operator's
// confirmation. A confirmed marker is cleared only by offline document unpack.
func (s *SQLiteStore) RefreshDocumentCheckpointRollout(ctx context.Context) error {
	if s.db.documentCheckpointRollout.Load() {
		return nil
	}
	var confirmed, legacyPacking int
	if err := s.db.QueryRowContext(ctx, `SELECT confirmed,legacy_packing FROM document_checkpoint_rollout WHERE id=1`).Scan(&confirmed, &legacyPacking); err != nil {
		return fmt.Errorf("read document checkpoint writer rollout: %w", err)
	}
	if legacyPacking == 1 {
		s.db.legacyDocumentPacking.Store(true)
	}
	if confirmed == 1 {
		s.db.documentCheckpointRollout.Store(true)
	}
	return nil
}

func (s *SQLiteStore) setDocumentCheckpointRollout(ctx context.Context, confirmed int) error {
	// Unpack must persist the reset before an older binary can start.
	tx, release, err := s.beginDocumentCheckpointWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	defer tx.Rollback()
	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, `SELECT `+documentCheckpointPostgresCommit); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_checkpoint_rollout(id,confirmed,legacy_packing) VALUES(1,?,0)
		ON CONFLICT(id) DO UPDATE SET confirmed=excluded.confirmed,legacy_packing=0`, confirmed); err != nil {
		return err
	}
	return tx.Commit()
}

// ConfirmDocumentCheckpointRollout records the operator's confirmation that
// every writer sharing the database has been upgraded. Pre-checkpoint servers
// do not register their presence, so the database cannot attest to this itself.
func ConfirmDocumentCheckpointRollout(ctx context.Context, config DatabaseConfig) error {
	return withDocumentMaintenanceDatabase(ctx, config, "document checkpoint rollout", func(s *SQLiteStore) error {
		applied, err := s.migrationApplied(ctx, documentCheckpointRolloutSchemaVersion)
		if err != nil {
			return err
		}
		if !applied {
			return errors.New("start the upgraded Flow release before confirming the document checkpoint rollout")
		}
		return s.setDocumentCheckpointRollout(ctx, 1)
	})
}
