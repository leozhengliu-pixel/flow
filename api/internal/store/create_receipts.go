package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const (
	CreateReceiptTTL = 24 * time.Hour
	// This namespace shares agent_run_keys with run receipts without expiring
	// any actual run state. The key includes the authenticated caller's scope.
	createReceiptNamespace = "public-create"
	createReceiptBatch     = 500
)

// ClaimCreateReceipt reserves a create before any mutation. An empty result
// means the call is in progress or the server could not confirm its outcome.
// The returned claim time identifies the reservation until it expires.
func (s *SQLiteStore) ClaimCreateReceipt(ctx context.Context, workspace, key string, now time.Time) (claim int64, receipt []byte, err error) {
	cutoff := millis(now.Add(-CreateReceiptTTL))
	for {
		var created int64
		err = s.db.QueryRowContext(ctx, `SELECT result,created_at FROM agent_run_keys WHERE run_id=? AND idem_key=?`, createReceiptNamespace, key).Scan(&receipt, &created)
		switch {
		case err == nil && created > cutoff:
			return 0, receipt, nil
		case err == nil:
			if _, err = s.db.ExecContext(ctx, `DELETE FROM agent_run_keys WHERE run_id=? AND idem_key=? AND created_at<=?`, createReceiptNamespace, key, cutoff); err != nil {
				return 0, nil, err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return 0, nil, err
		}
		at := millis(now)
		row, err := s.db.ExecContext(ctx, `INSERT INTO agent_run_keys(run_id,idem_key,workspace_key,result,created_at) VALUES(?,?,?,?,?) ON CONFLICT(run_id,idem_key) DO NOTHING`, createReceiptNamespace, key, workspace, []byte{}, at)
		if err != nil {
			return 0, nil, err
		}
		count, err := row.RowsAffected()
		if err != nil || count == 1 {
			return at, nil, err
		}
	}
}

// FinishCreateReceipt saves a committed response, or releases a reservation
// after a definite refusal. An expired reservation cannot replace a newer one.
func (s *SQLiteStore) FinishCreateReceipt(ctx context.Context, key string, claim int64, receipt []byte) error {
	if len(receipt) == 0 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM agent_run_keys WHERE run_id=? AND idem_key=? AND created_at=?`, createReceiptNamespace, key, claim)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE agent_run_keys SET result=? WHERE run_id=? AND idem_key=? AND created_at=?`, receipt, createReceiptNamespace, key, claim)
	return err
}

// PruneCreateReceipts removes one batch of expired public receipts.
func (s *SQLiteStore) PruneCreateReceipts(ctx context.Context, now time.Time) (int, error) {
	cutoff := millis(now.Add(-CreateReceiptTTL))
	rows, err := s.db.QueryContext(ctx, `SELECT idem_key FROM agent_run_keys WHERE run_id=? AND created_at<=? ORDER BY created_at LIMIT ?`, createReceiptNamespace, cutoff, createReceiptBatch)
	if err != nil {
		return 0, err
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return 0, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(keys) == 0 {
		return 0, err
	}
	args := []any{createReceiptNamespace, cutoff}
	for _, key := range keys {
		args = append(args, key)
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM agent_run_keys WHERE run_id=? AND created_at<=? AND idem_key IN (`+placeholders(len(keys))+`)`, args...)
	return len(keys), err
}
