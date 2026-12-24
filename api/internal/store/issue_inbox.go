package store

import (
	"context"
	"crypto/sha256"
	"slices"

	"flow/api/internal/domain"
)

type sqlitePromotionRetryKey struct{}

// After SQLite rejects a read snapshot's promotion, acquire the journal's
// writer reservation before reading on the next attempt.
func (tx *sqlTx) reserveInboxRetry(ctx context.Context) error {
	if tx.dialect == "sqlite" && ctx.Value(sqlitePromotionRetryKey{}) != nil {
		return tx.beginRecordJournal(ctx)
	}
	return nil
}

// Keep only hashes in this transaction. Readers record the SQL bytes before
// display refresh, then fingerprintLoaded records what the callback sees.
func (tx *sqlTx) beginIssueInbox() {
	if p := issueOccurrencePlan(tx.context()); p != nil {
		p.unread = make(map[contentRecordKey][32]byte)
	}
	tx.issueInbox = &recordBase{content: map[string]map[contentRecordKey]recordFingerprint{"delivery": {}, "notification": {}}}
}

func (tx *sqlTx) recordInboxRow(kind, resource, id string, raw []byte) {
	if records := tx.issueInbox.contentKind(kind); records != nil {
		if p := issueOccurrencePlan(tx.context()); kind == "notification" && p != nil && p.unread != nil {
			p.unread[contentRecordKey{resource, id}] = occurrenceFingerprint(raw, false)
		}
		records[contentRecordKey{resource, id}] = recordFingerprint{stored: sha256.Sum256(raw)}
	}
}

func (tx *sqlTx) mutateWithIssueInbox(data *domain.Bootstrap, mutate func(*domain.Bootstrap) (string, error)) (string, error) {
	if tx.issueInbox != nil {
		if err := tx.issueInbox.fingerprintLoaded(*data); err != nil {
			return "", err
		}
	}
	return mutate(data)
}

func (tx *sqlTx) writeIssueInbox(ctx context.Context, workspace string, data domain.Bootstrap) error {
	b := tx.issueInbox
	tx.issueInbox = nil
	if err := writeInboxKind(ctx, tx, workspace, "delivery", b.content["delivery"], map[string][]domain.NotificationDelivery{"": data.NotificationDeliveries}); err != nil {
		return err
	}
	return writeInboxKind(ctx, tx, workspace, "notification", b.content["notification"], notificationRecords(data.Notifications))
}

// Consume the attempt's fingerprints. Only a loaded row absent from the
// callback result is a removal. Never infer removals from a fresh SQL scan.
func writeInboxKind[T any](ctx context.Context, tx *sqlTx, workspace, kind string, base map[contentRecordKey]recordFingerprint, items map[string][]T) error {
	changes := map[contentRecordKey]int{}
	for resource, values := range items {
		// A merged activity can reuse an ID. Only the last value for
		// this resource and ID may consume the loaded fingerprint.
		seen := make(map[string]bool, len(values))
		for i, value := range slices.Backward(values) {
			id, hash, err := contentRecordHash(value)
			if err != nil {
				return err
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			key := contentRecordKey{resource, id}
			if base[key].loaded == hash {
				delete(base, key)
			} else {
				changes[key] = i
			}
		}
	}
	for key, before := range base {
		if _, present := changes[key]; !present && before.loaded != ([32]byte{}) {
			changes[key] = -1
		}
	}
	byResource := map[string][]string{}
	for key := range changes {
		byResource[key.resource] = append(byResource[key.resource], key.id)
	}
	for _, resource := range sortedKeys(byResource) {
		ids := byResource[resource]
		slices.Sort(ids)
		for part := range slices.Chunk(ids, recordFenceBatch) {
			if err := writeInboxPart(ctx, tx, workspace, kind, resource, part, base, changes, items); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeInboxPart[T any](ctx context.Context, tx *sqlTx, workspace, kind, resource string, part []string, base map[contentRecordKey]recordFingerprint, changes map[contentRecordKey]int, items map[string][]T) error {
	store, _ := ctx.Value(legacyContentWriteBudgetKey{}).(*SQLiteStore)
	if store == nil {
		store = issueRecordWriteAdmission(ctx)
	}
	var owner *ResourceRead
	if store != nil {
		owner = &ResourceRead{store: store}
		defer owner.Close()
		if err := owner.reserve(ctx, 64<<10); err != nil {
			return err
		}
	}
	locked := make(map[string]lockedContentRow, len(part))
	if err := lockChanged(ctx, tx, workspace, kind, resource, part, base, locked, owner); err != nil {
		return err
	}
	for _, id := range part {
		key := contentRecordKey{resource, id}
		if _, conflict := base[key]; conflict {
			index := changes[key]
			if kind != "notification" || index < 0 || !locked[id].exists {
				return ErrConcurrentWrite
			}
			n, ok := any(&items[resource][index]).(*domain.Notification)
			if !ok || !resolveIssueRead(ctx, key, locked[id].raw, n) {
				return ErrConcurrentWrite
			}
		}
		if index := changes[key]; index >= 0 {
			if err := writeContentRecord(ctx, tx, workspace, kind, resource, items[resource][index], locked[id]); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, kind, resource, id); err != nil {
			return err
		}
	}
	return nil
}

const recordFenceBatch = 200

func lockChanged(ctx context.Context, tx *sqlTx, workspace, kind, resource string, ids []string, base map[contentRecordKey]recordFingerprint, locked map[string]lockedContentRow, owner *ResourceRead) error {
	table, order := "workspace_content_records", "id"
	switch tx.dialect {
	case "mysql":
		table += " FORCE INDEX (PRIMARY)"
		order += " FOR UPDATE"
	case "postgres":
		order += ` COLLATE "C" FOR UPDATE`
	}
	where, args := bindList("id", ids)
	rows, err := tx.QueryContext(ctx, `SELECT id,data,record_version FROM `+table+` WHERE workspace_key=? AND kind=? AND resource_id=? AND `+where+` ORDER BY `+order, append([]any{workspace, kind, resource}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var raw []byte
		var version int
		if err := rows.Scan(&id, &raw, &version); err != nil {
			return err
		}
		key := contentRecordKey{resource, id}
		// The callback can write outside the loaded window, including
		// notices for a parent. Only loaded rows have a preimage to check.
		if before, ok := base[key]; ok && before.stored == sha256.Sum256(raw) {
			delete(base, key)
		}
		if owner != nil {
			if len(raw) > metadataWorkBytes()/8 {
				return ErrMetadataWorkBudget
			}
			if err := owner.reserve(ctx, uint64(len(raw))*4); err != nil {
				return err
			}
		}
		locked[id] = lockedContentRow{raw: raw, version: version, exists: true}
	}
	return rows.Err()
}
