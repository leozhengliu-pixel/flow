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

// Keep the stored hashes and read state before display refresh.
// fingerprintLoaded records what the callback sees.
func (tx *sqlTx) beginIssueInbox() {
	tx.inboxReads = make(map[contentRecordKey]inboxRead)
	tx.issueInbox = &recordBase{content: map[string]map[contentRecordKey]recordFingerprint{"delivery": {}, "notification": {}}}
}

func (tx *sqlTx) recordInboxRow(kind, resource, id string, raw []byte) {
	if records := tx.issueInbox.contentKind(kind); records != nil {
		key := contentRecordKey{resource, id}
		if kind == "notification" {
			fields, readAt, _ := occurrenceFingerprint(raw)
			tx.inboxReads[key] = inboxRead{fields: fields, read: readAt != nil}
		}
		records[key] = recordFingerprint{stored: sha256.Sum256(raw)}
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
	defer func() { tx.inboxReads = nil }()
	if err := writeInboxKind(ctx, tx, workspace, "delivery", b.content["delivery"], map[string][]domain.NotificationDelivery{"": data.NotificationDeliveries}, nil); err != nil {
		return err
	}
	return writeInboxKind(ctx, tx, workspace, "notification", b.content["notification"], notificationRecords(data.Notifications), nil)
}

// Consume the attempt's fingerprints. Only a loaded row absent from the
// callback result is a removal. Never infer removals from a fresh SQL scan.
// With no base and a merge function, each value is an occurrence to apply
// to the locked row or insert under its own key.
func writeInboxKind[T any](ctx context.Context, tx *sqlTx, workspace, kind string, base map[contentRecordKey]recordFingerprint, items map[string][]T, merge func(*T, lockedContentRow) error) error {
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
			if err := writeInboxPart(ctx, tx, workspace, kind, resource, part, base, changes, items, merge); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeInboxPart[T any](ctx context.Context, tx *sqlTx, workspace, kind, resource string, part []string, base map[contentRecordKey]recordFingerprint, changes map[contentRecordKey]int, items map[string][]T, merge func(*T, lockedContentRow) error) error {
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
			if !ok || !resolveIssueRead(ctx, key, tx.inboxReads[key], locked[id].raw, n) {
				return ErrConcurrentWrite
			}
		}
		if index := changes[key]; index >= 0 {
			item := &items[resource][index]
			if merge != nil {
				if err := merge(item, locked[id]); err != nil {
					return err
				}
				if !locked[id].exists {
					if err := insertInboxRow(ctx, tx, workspace, kind, resource, id, *item, store); err != nil {
						return err
					}
					continue
				}
			}
			if err := writeContentRecord(ctx, tx, workspace, kind, resource, *item, locked[id]); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, kind, resource, id); err != nil {
			return err
		}
	}
	return nil
}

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
		// Only loaded rows have a preimage to check. Family occurrences
		// use the locked payload directly.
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
