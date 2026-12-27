package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"time"
)

// Waiting locks follow workspace root, metadata records, authorization
// epoch. A nested writer or a fallback discovered during rebase may only
// try an earlier lock. The caller rolls back on contention.
func (tx *sqlTx) metadataRootLock() string {
	if tx.dialect != "sqlite" && (tx.metadataRootNoWait || tx.metadataWrites != 0) {
		return " FOR UPDATE NOWAIT"
	}
	return fenceLock(tx, true)
}

// Do not update timestamps on identical metadata: under ROW/FULL binlogging
// even a timestamp-only update copies the entire JSON before/after image.
func writeWorkspaceMetadata(ctx context.Context, tx *sqlTx, key, id string, raw []byte) error {
	var previous []byte
	var previousID string
	readErr := tx.QueryRowContext(ctx, "SELECT workspace_id,data FROM workspace_states WHERE workspace_key=?"+tx.metadataRootLock(), key).Scan(&previousID, &previous)
	if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
		return deleteLockError(readErr)
	}
	var err error
	records := context.WithValue(ctx, projectWriteRootKey{}, projectWriteRoot{key, id})
	raw, err = writeWorkspaceMetadataRecords(records, tx, key, raw, previous)
	if err != nil {
		return err
	}
	// The workspace JSON is parsed in SQL, where PostgreSQL refuses \u0000.
	raw = StripJSONNUL(raw)
	if readErr == nil && previousID == id && bytes.Equal(previous, raw) {
		return nil
	}
	tx.metadataWritten = true
	if tx.createWorkspace {
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_states(workspace_key,workspace_id,data,updated_at) VALUES(?,?,?,?)`, key, id, raw, formatStoredTime(time.Now())); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO issue_activity_cycles_migrations(workspace_key,last_resource,last_id,complete) VALUES(?,'','',1)`, key)
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO workspace_states(workspace_key,workspace_id,data,updated_at) VALUES(?,?,?,?) ON CONFLICT(workspace_key) DO UPDATE SET workspace_id=excluded.workspace_id,data=excluded.data,updated_at=excluded.updated_at`, key, id, raw, formatStoredTime(time.Now()))
	return err
}

func writeAccountMetadata(ctx context.Context, tx *sqlTx, key string, viewer []byte) error {
	if handled, err := recordJournalWriteAccount(ctx, tx, key, viewer); handled {
		return err
	}
	var previous []byte
	var previousKey string
	err := tx.QueryRowContext(ctx, "SELECT last_workspace_key,viewer FROM account_state WHERE id=1").Scan(&previousKey, &previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && key == previousKey && bytes.Equal(viewer, previous) {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO account_state(id,last_workspace_key,viewer,updated_at) VALUES(1,?,?,?) ON CONFLICT(id) DO UPDATE SET last_workspace_key=excluded.last_workspace_key,viewer=excluded.viewer,updated_at=excluded.updated_at`, key, viewer, formatStoredTime(time.Now()))
	return err
}
