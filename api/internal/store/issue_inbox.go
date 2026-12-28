package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"maps"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

type sqlitePromotionRetryKey struct{}
type issueContentPageKey struct{}
type documentCommentInboxKey struct{}
type inboxGroupLockKey struct{}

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
	keys := slices.SortedFunc(maps.Keys(changes), func(a, b contentRecordKey) int {
		return cmp.Or(cmp.Compare(a.resource, b.resource), cmp.Compare(a.id, b.id))
	})
	for groupAt := len(keys); len(keys) > 0; {
		end := 1
		for end < min(len(keys), recordFenceBatch) && (keys[end].resource == keys[end-1].resource ||
			tx.batchIssueJournal && len(keys) <= groupAt && (changes[keys[end]] < 0) == (changes[keys[0]] < 0)) {
			end++
		}
		// Keep each resource in one SQL lock order unless it fills a page alone.
		for end < len(keys) && keys[end].resource != keys[0].resource && keys[end].resource == keys[end-1].resource {
			end--
		}
		writes, signals := tx.metadataWrites, len(tx.signals)
		if err := writeInboxPart(ctx, tx, workspace, kind, keys[:end], base, changes, items); err != nil {
			if keys[0].resource != keys[end-1].resource && tx.metadataWrites == writes && len(tx.signals) == signals && (err == ErrMetadataWorkBudget || MetadataWorkContended(err)) {
				groupAt = len(keys) - end
				continue
			}
			return err
		}
		keys = keys[end:]
	}
	return nil
}

func writeInboxPart[T any](ctx context.Context, tx *sqlTx, workspace, kind string, part []contentRecordKey, base map[contentRecordKey]recordFingerprint, changes map[contentRecordKey]int, items map[string][]T) error {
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
	locked := make(map[contentRecordKey]lockedContentRow, len(part))
	args := []any{workspace, kind}
	const pair = "(resource_id=? AND id=?)"
	where := "(" + strings.Repeat(pair+" OR ", len(part)-1) + pair + ")"
	var resource *string
	if part[0].resource == part[len(part)-1].resource {
		resource = &part[0].resource
		where = "resource_id=? AND id IN (" + placeholders(len(part)) + ")"
		args = append(args, *resource)
	}
	for _, key := range part {
		if resource == nil {
			args = append(args, key.resource)
		}
		args = append(args, key.id)
	}
	keep := func(key contentRecordKey, row lockedContentRow) { locked[key] = row }
	if err := readInboxLocks(context.WithValue(ctx, inboxGroupLockKey{}, resource == nil), tx, where, args, resource, base, owner, keep); err != nil {
		return err
	}
	deletePage := tx.batchIssueJournal && !slices.ContainsFunc(part, func(k contentRecordKey) bool { return changes[k] >= 0 })
	batch, release := issueContentPage(ctx, tx.batchIssueJournal && !deletePage)
	defer func() { release() }()
	baseCtx := ctx
	ctx = context.WithValue(ctx, issueContentPageKey{}, batch)
	documentStore, _ := ctx.Value(documentCommentInboxKey{}).(*SQLiteStore)
	for _, key := range part {
		resource, id := key.resource, key.id
		before := locked[key]
		// Scope the optional page to a run of new keys. Flush in lock
		// order and give the space back before an update or removal.
		if documentStore != nil {
			fresh := !before.exists && changes[key] >= 0
			if fresh && batch == nil {
				pageCtx := context.WithValue(baseCtx, legacyContentWriteBudgetKey{}, documentStore)
				batch, release = issueContentPage(pageCtx, true)
				batch.commentInbox = true
				ctx = context.WithValue(baseCtx, issueContentPageKey{}, batch)
			} else if !fresh && batch != nil {
				if err := batch.flush(ctx, tx); err != nil {
					return err
				}
				release()
				batch, release, ctx = nil, func() {}, baseCtx
			}
		}
		before.batch = batch
		if _, conflict := base[key]; conflict {
			index := changes[key]
			if kind != "notification" || index < 0 || !before.exists {
				return ErrConcurrentWrite
			}
			n, ok := any(&items[resource][index]).(*domain.Notification)
			if !ok || !resolveIssueRead(ctx, key, tx.inboxReads[key], before.raw, n) {
				return ErrConcurrentWrite
			}
		}
		if index := changes[key]; index >= 0 {
			item := items[resource][index]
			write := func() error { return writeContentRecord(ctx, tx, workspace, kind, resource, item, before) }
			if err := batch.writeRow(ctx, tx, release, write); err != nil {
				return err
			}
		} else if !deletePage {
			if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, kind, resource, id); err != nil {
				return err
			}
		}
	}
	if deletePage {
		_, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND `+where, args...)
		return err
	}
	return batch.flush(ctx, tx)
}

func lockChanged(ctx context.Context, tx *sqlTx, workspace, kind, resource string, ids []string, base map[contentRecordKey]recordFingerprint, locked map[string]lockedContentRow, owner *ResourceRead) error {
	where, args := bindList("id", ids)
	return readInboxLocks(ctx, tx, "resource_id=? AND "+where, append([]any{workspace, kind, resource}, args...), &resource, base, owner, func(key contentRecordKey, row lockedContentRow) { locked[key.id] = row })
}

func readInboxLocks(ctx context.Context, tx *sqlTx, where string, args []any, resource *string, base map[contentRecordKey]recordFingerprint, owner *ResourceRead, keep func(contentRecordKey, lockedContentRow)) error {
	table, order := "workspace_content_records", "id"
	if tx.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	columns := "id,data,record_version"
	if resource == nil {
		columns += ",resource_id"
		order = "resource_id,id"
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+columns+" FROM "+table+" WHERE workspace_key=? AND kind=? AND "+where+" ORDER BY "+rowLockOrder(tx.dialect, order)+fenceLock(tx, true), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key contentRecordKey
		var raw []byte
		var version int
		dest := []any{&key.id, &raw, &version}
		if resource != nil {
			key.resource = *resource
		} else {
			dest = append(dest, &key.resource)
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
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
		keep(key, lockedContentRow{raw: raw, version: version, exists: true})
	}
	return rows.Err()
}
