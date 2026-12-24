package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// RealtimeNotificationPayload projects an ephemeral creation signal for a
// browser session. Only the notification ID comes from the signal. Never mix
// an installed policy or a previous stream snapshot with current inbox rows.
// The caller retains the encoded payload through Flush and then releases it.
func (s *SQLiteStore) RealtimeNotificationPayload(ctx context.Context, workspace, workspaceID, token, userID, notificationID string, readable func(context.Context, string, string, string) (bool, error)) (json.RawMessage, func(), error) {
	if workspace == "" || workspaceID == "" || token == "" || userID == "" || strings.HasPrefix(userID, "app_") || notificationID == "" {
		return nil, nil, ErrAuthForbidden
	}
	if !s.RecordJournalReady() {
		return nil, nil, ErrRecordJournalUnavailable
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return nil, nil, err
	}

	// Most subscribers are not recipients. Only this small point check
	// may use the session pool. A miss is conclusive at this statement.
	const records = `
		FROM auth_sessions s
		JOIN auth_users u ON u.id=s.user_id
		JOIN workspace_states w ON w.workspace_key=?
		JOIN workspace_memberships m ON m.workspace_id=w.workspace_id AND m.user_id=u.id
		JOIN record_journal_mode j ON j.id=1 AND j.enabled=1
		LEFT JOIN workspace_content_records n ON n.workspace_key=? AND n.kind='notification' AND n.id=? AND n.owner_id=?`
	const active = `
		WHERE s.token_hash=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL`
	const columns = `SELECT s.user_id,s.expires_at,w.workspace_id,CASE WHEN n.id IS NULL THEN 0 ELSE 1 END,`
	var owner, expiry, current string
	var found int
	var size int64
	check := func(row *sql.Row, body ...any) error {
		dest := []any{&owner, &expiry, &current, &found, &size}
		err := row.Scan(append(dest, body...)...)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAuthForbidden
		}
		if err != nil {
			return err
		}
		until, err := time.Parse(time.RFC3339Nano, expiry)
		if err != nil || !time.Now().Before(until) || owner != userID || current != workspaceID {
			return ErrAuthForbidden
		}
		return ctx.Err()
	}
	args := []any{workspace, workspace, notificationID, userID, tokenHash(token)}
	query := columns + s.visibilityLength("n.data") + records + active
	if err := check(s.db.QueryRowContext(s.db.withCriticalReads(ctx), query, args...)); err != nil || found == 0 {
		return nil, nil, err
	}
	// Only the recipient checks source access, before reading the body.
	if ok, err := readable(ctx, workspace, userID, notificationID); err != nil || !ok {
		return nil, nil, err
	}

	// Session, membership, notification and current actor are all selected
	// again by one statement. The first size is only a reservation estimate.
	// A concurrent edit can increase it, so cap the transfer in SQL.
	actor := recordJournalIdentitySQL(s.dialect, s.jsonText("n.data", "actor.id"))
	length := s.visibilityLength("n.data", "p.data")
	query = columns + length + ",CASE WHEN " + length + "<=? THEN n.data END,CASE WHEN " + length + "<=? THEN p.data END" + records +
		` LEFT JOIN workspace_metadata_records p ON p.workspace_key=? AND p.field='users' AND p.record_key=` + actor + active
	ctx = context.WithValue(ctx, criticalReadKey{}, (*sqlDatabase)(nil))
	for attempt := 0; attempt < 2; attempt++ {
		limit := int64(metadataWorkBytes()-4096) / 32
		if size <= 0 || size > limit {
			return nil, nil, ErrMetadataWorkBudget
		}
		capacity := min(limit, size+4096)
		work, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(capacity)*32+4096)
		if err != nil {
			return nil, nil, err
		}
		var notification, profile []byte
		row := s.db.QueryRowContext(ctx, query, capacity, capacity, workspace, workspace, notificationID, userID, workspace, args[4])
		if err := check(row, &notification, &profile); err != nil || found == 0 {
			release()
			return nil, nil, err
		}
		if size > capacity {
			release()
			continue
		}
		defer release()
		if size != int64(len(notification)+len(profile)) {
			return nil, nil, ErrMetadataWorkBudget
		}
		return s.encodeSessionNotification(work, userID, notificationID, notification, profile)
	}
	return nil, nil, ErrMetadataWorkBudget
}

func (s *SQLiteStore) encodeSessionNotification(ctx context.Context, userID, id string, raw, profile []byte) (json.RawMessage, func(), error) {
	scratch := &ResourceRead{store: s}
	defer scratch.Close()
	for _, record := range [][]byte{raw, profile} {
		if len(record) == 0 {
			continue
		}
		work, err := metadataAggregatePayloadJSONWork(ctx, record)
		if err != nil {
			return nil, nil, err
		}
		if err := scratch.reserve(ctx, work); err != nil {
			return nil, nil, err
		}
	}
	var item domain.Notification
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, nil, err
	}
	if item.ID != id || item.RecipientID != userID {
		return nil, nil, ErrAuthForbidden
	}
	if len(profile) != 0 && item.Actor.ID != "" {
		var actor domain.User
		if err := json.Unmarshal(profile, &actor); err != nil {
			return nil, nil, err
		}
		if actor.ID != item.Actor.ID {
			return nil, nil, ErrEventAccessStale
		}
		item.Actor = actor
	}
	payload := struct {
		Entity      domain.Notification `json:"entity"`
		ID          string              `json:"id"`
		RecipientID string              `json:"recipientId"`
	}{item, id, userID}
	return s.encodeMetadataMutationPayload(ctx, payload)
}
