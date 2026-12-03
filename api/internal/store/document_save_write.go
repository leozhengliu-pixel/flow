package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"time"

	"flow/api/internal/domain"
)

var (
	ErrDocumentSaveSourceBehind      = errors.New("document save source is behind")
	ErrDocumentSavePendingCheckpoint = errors.Join(ErrDocumentCheckpointConflict, errors.New("document has a pending checkpoint"))
	errDocumentSaveDeadline          = errors.Join(ErrDatabaseWriteBusy, errors.New("document transaction deadline exceeded"))
)

// DocumentPointSaveEnabled reports whether editor saves can authorize and
// commit in the record writer. Bounded test views also exercise the old writer.
func (s *SQLiteStore) DocumentPointSaveEnabled() bool {
	return s.metadataResidency != nil && s.metadataResidency.requireCoverage
}

func lockDocumentEditorSession(ctx context.Context, tx *sqlTx, token, userID string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE"
	}
	var expiresRaw string
	err := tx.QueryRowContext(ctx, `SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?`+lock,
		tokenHash(token), userID).Scan(&expiresRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthExpired
	}
	if err != nil {
		return err
	}
	if expires, err := time.Parse(time.RFC3339Nano, expiresRaw); err != nil || !expires.After(time.Now()) {
		return ErrAuthExpired
	}
	return nil
}

func (e *residentDocumentEdit) checkEditorCheckpoint(ctx context.Context, reader metadataRowReader) error {
	if e.base.best < 0 || !e.store.DocumentCheckpointRecoveryEnabled() {
		return nil
	}
	var present int
	err := reader.QueryRowContext(ctx, `SELECT 1 FROM document_checkpoints WHERE workspace_key=? AND document_id=? LIMIT 1`,
		e.workspace, e.base.selectedID).Scan(&present)
	if err == nil {
		return ErrDocumentSavePendingCheckpoint
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// A document save can append or coalesce notices. Keep independent comment,
// activity and delivery writes out of its SQL write set.
func (e *residentDocumentEdit) writeNotificationDelta(ctx context.Context, tx *sqlTx) error {
	previous := make(map[string]domain.Notification, len(e.before.Notifications))
	var notifications []domain.Notification
	for _, item := range e.before.Notifications {
		previous[item.ID] = item
	}
	for _, item := range e.data.Notifications {
		before, found := previous[item.ID]
		delete(previous, item.ID)
		if found && reflect.DeepEqual(before, item) {
			continue
		}
		if found {
			if err := e.lockNotificationRow(ctx, tx, "notification", before.SourceID, before.ID); err != nil {
				return err
			}
		}
		notifications = append(notifications, item)
	}
	previousDeliveries := make(map[string]domain.NotificationDelivery, len(e.before.NotificationDeliveries))
	var deliveries []domain.NotificationDelivery
	for _, item := range e.before.NotificationDeliveries {
		previousDeliveries[item.ID] = item
	}
	for _, item := range e.data.NotificationDeliveries {
		before, found := previousDeliveries[item.ID]
		delete(previousDeliveries, item.ID)
		if found && reflect.DeepEqual(before, item) {
			continue
		}
		if found {
			if err := e.lockNotificationRow(ctx, tx, "delivery", "", before.ID); err != nil {
				return err
			}
		}
		deliveries = append(deliveries, item)
	}
	if len(previous) != 0 || len(previousDeliveries) != 0 {
		return residentFallback("notification rows removed")
	}
	if err := e.checkContent(ctx, tx); err != nil {
		return err
	}
	for _, item := range notifications {
		if err := writeContentRecord(ctx, tx, e.workspace, "notification", item.SourceID, item); err != nil {
			return err
		}
	}
	for _, item := range deliveries {
		if err := writeContentRecord(ctx, tx, e.workspace, "delivery", "", item); err != nil {
			return err
		}
	}
	return nil
}

func (e *residentDocumentEdit) lockNotificationRow(ctx context.Context, tx *sqlTx, kind, resource, id string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var present int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`+lock,
		e.workspace, kind, resource, id).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return residentFallback("content rows changed")
	}
	return err
}
