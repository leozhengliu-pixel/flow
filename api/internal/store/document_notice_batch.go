package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// Keep indices into the callback's owned slices. A page owns the only
// serialized copies, and the locks survive closing that page.
type documentNoticeRow struct {
	index, size             int
	delivery, existed, skip bool
}

func (e *residentDocumentEdit) noticeKey(r documentNoticeRow) (kind, resource, id string) {
	if r.delivery {
		return "delivery", "", e.data.NotificationDeliveries[r.index].ID
	}
	n := &e.data.Notifications[r.index]
	return "notification", n.SourceID, n.ID
}

// Compare the refreshed callback inputs, leaving the stored baseline for
// checkContent. Ambiguous identities keep the scalar writer's semantics.
func changedDocumentRows[T any](before, after []T, delivery bool, key func(*T) (string, string)) ([]documentNoticeRow, bool) {
	prior := make(map[string]int, max(len(before), len(after)))
	for i := range before {
		id, _ := key(&before[i])
		if prior[id] != 0 {
			return nil, false
		}
		prior[id] = i + 1
	}
	changes := make([]documentNoticeRow, 0, len(after))
	remaining := len(before)
	for i := range after {
		id, resource := key(&after[i])
		pos := prior[id]
		if pos < 0 || id == "" || !utf8.ValidString(id) || !utf8.ValidString(resource) || strings.ContainsRune(id, 0) || strings.ContainsRune(resource, 0) {
			return nil, false
		}
		prior[id] = -1
		if pos > 0 {
			remaining--
			_, old := key(&before[pos-1])
			if old != resource {
				return nil, false
			}
			if reflect.DeepEqual(&before[pos-1], &after[i]) {
				continue
			}
		}
		changes = append(changes, documentNoticeRow{index: i, delivery: delivery, existed: pos > 0})
	}
	return changes, remaining == 0
}

func (e *residentDocumentEdit) prepareNoticeBatch(ctx context.Context) error {
	if !e.optimistic || len(e.data.Notifications) <= 5 || reflect.DeepEqual(e.before.Notifications, e.data.Notifications) {
		return nil
	}
	scratch := &ResourceRead{store: e.store}
	defer scratch.Close()
	// The temporary ID indices cover the larger of the input and output
	// slices. Output indices and signal slots live through the attempt.
	total := len(e.data.Notifications) + len(e.data.NotificationDeliveries)
	if err := scratch.reserve(ctx, 4096+96*uint64(total+len(e.before.Notifications)+len(e.before.NotificationDeliveries))); err != nil {
		return err
	}
	notices, ok := changedDocumentRows(e.before.Notifications, e.data.Notifications, false, func(n *domain.Notification) (string, string) { return n.ID, n.SourceID })
	if !ok || len(notices) <= 5 {
		return nil
	}
	deliveries, ok := changedDocumentRows(e.before.NotificationDeliveries, e.data.NotificationDeliveries, true, func(d *domain.NotificationDelivery) (string, string) { return d.ID, "" })
	if !ok {
		return nil
	}
	if err := e.owner.reserve(ctx, 32*uint64(len(notices)+len(deliveries))+192*uint64(len(e.data.Notifications))); err != nil {
		return err
	}
	e.noticeBatch = make([]documentNoticeRow, 0, len(deliveries)+len(notices))
	less := func(a, b documentNoticeRow) int {
		_, ar, ai := e.noticeKey(a)
		_, br, bi := e.noticeKey(b)
		if order := cmp.Compare(ar, br); order != 0 {
			return order
		}
		return cmp.Compare(ai, bi)
	}
	for _, part := range [][]documentNoticeRow{deliveries, notices} {
		slices.SortFunc(part, less)
		e.noticeBatch = append(e.noticeBatch, part...)
	}
	return nil
}

func lockDocumentJournalMode(ctx context.Context, tx *sqlTx) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE"
	}
	var generation string
	err := tx.QueryRowContext(ctx, `SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1`+lock).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRecordJournalCoverage
	}
	return err
}

func (e *residentDocumentEdit) encodeNoticeRow(ctx context.Context, owner *ResourceRead, r documentNoticeRow) (contentRecordRow, error) {
	kind, resource, id := e.noticeKey(r)
	var item any
	if r.delivery {
		item = &e.data.NotificationDeliveries[r.index]
	} else {
		item = &e.data.Notifications[r.index]
	}
	raw, err := encodeOwnedMetadataValue(ctx, owner, item)
	if err != nil {
		return contentRecordRow{}, err
	}
	// Derived columns, tuple arguments and driver copies.
	if err := owner.reserve(ctx, 4096+uint64(len(raw))*5); err != nil {
		return contentRecordRow{}, err
	}
	row, err := buildContentRecordRow(e.workspace, kind, resource, raw)
	if err == nil && row.id != id {
		return contentRecordRow{}, residentFallback("content rows changed")
	}
	return row, err
}

func (e *residentDocumentEdit) lockNoticePage(ctx context.Context, tx *sqlTx, part []documentNoticeRow, signals []notificationSignal) error {
	owner := &ResourceRead{store: e.store}
	defer owner.Close()
	if err := owner.reserve(ctx, 64<<10); err != nil {
		return err
	}
	kind, resource, _ := e.noticeKey(part[0])
	ids := make([]string, len(part))
	for i, r := range part {
		_, _, ids[i] = e.noticeKey(r)
	}
	locked := make(map[string]lockedContentRow, len(part))
	if err := lockChanged(ctx, tx, e.workspace, kind, resource, ids, nil, locked, owner); err != nil {
		return err
	}
	var pending sqlTx
	for i := range part {
		r := &part[i]
		previous := locked[ids[i]]
		if previous.exists != r.existed {
			return residentFallback("content rows changed")
		}
		scratch := &ResourceRead{store: e.store}
		row, err := e.encodeNoticeRow(ctx, scratch, *r)
		if err != nil {
			scratch.Close()
			return err
		}
		if previous.version == 1 && bytes.Equal(previous.raw, row.raw) {
			scratch.Close()
			r.skip = true
			continue
		}
		r.size = len(row.raw)
		if !r.delivery {
			// Stage only the signal in this callback slot. The transaction takes
			// ownership after the last successful page, in callback order.
			pending.noteNotificationRow(row, previous.raw, previous.exists)
			if len(pending.signals) > 0 {
				signals[r.index] = pending.signals[0]
				pending.signals = pending.signals[:0]
			}
		}
		scratch.Close()
	}
	return nil
}

func (e *residentDocumentEdit) writeNoticeBatch(ctx context.Context, tx *sqlTx) error {
	signals := make([]notificationSignal, len(e.data.Notifications))
	for rest := e.noticeBatch; len(rest) > 0; {
		kind, resource, _ := e.noticeKey(rest[0])
		end := 1
		for end < len(rest) && end < recordFenceBatch {
			k, r, _ := e.noticeKey(rest[end])
			if k != kind || r != resource {
				break
			}
			end++
		}
		if err := e.lockNoticePage(ctx, tx, rest[:end], signals); err != nil {
			return err
		}
		rest = rest[end:]
	}
	if err := e.checkContent(ctx, tx); err != nil {
		return err
	}
	tx.batchIssueJournal = true
	limit := contentRecordWriteBatchSize
	if tx.dialect == "sqlite" {
		limit = 90
	}
	rest := slices.DeleteFunc(e.noticeBatch, func(r documentNoticeRow) bool { return r.skip })
	for len(rest) > 0 {
		end, size := 1, rest[0].size
		for end < len(rest) && end < limit && rest[end].delivery == rest[0].delivery && rest[end].existed == rest[0].existed && size+rest[end].size <= 1<<20 {
			size += rest[end].size
			end++
		}
		if err := e.writeNoticePage(ctx, tx, rest[:end]); err != nil {
			return err
		}
		rest = rest[end:]
	}
	for _, signal := range signals {
		if signal.id != "" {
			tx.signals = append(tx.signals, signal)
		}
	}
	return nil
}

func (e *residentDocumentEdit) writeNoticePage(ctx context.Context, tx *sqlTx, part []documentNoticeRow) error {
	owner := &ResourceRead{store: e.store}
	defer owner.Close()
	if err := owner.reserve(ctx, 4096+uint64(len(part))*1024); err != nil {
		return err
	}
	rows := make([]contentRecordRow, len(part))
	for i, r := range part {
		row, err := e.encodeNoticeRow(ctx, owner, r)
		if err != nil {
			return err
		}
		rows[i] = row
	}
	if part[0].existed {
		return writeContentRecordRows(ctx, tx, rows)
	}
	return insertDocumentNotices(ctx, tx, rows)
}

// A missing key can be inserted by another writer after the locking read.
// Only a complete insert may proceed to the document and event writes.
func insertDocumentNotices(ctx context.Context, tx *sqlTx, rows []contentRecordRow) error {
	args := make([]any, 0, len(rows)*10)
	for _, row := range rows {
		args = append(args, row.args()...)
	}
	query := contentRecordUpsertPrefix + strings.TrimSuffix(strings.Repeat(contentRecordTuple+",", len(rows)), ",")
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		switch DatabaseErrorCode(err) {
		case "mysql_1062", "postgres_23505", "sqlite_1555":
			if tx.writeErr == nil {
				return residentFallback("content rows changed")
			}
		}
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != int64(len(rows)) {
		return residentFallback("content rows changed")
	}
	return err
}
