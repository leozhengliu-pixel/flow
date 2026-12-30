package store

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"time"

	"flow/api/internal/domain"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
)

// Bound every history scan and every locking read independently. Only the
// original writer handles a larger issue. The extra row is an overflow probe.
const commentHistoryLimit = 2 * issueMutationRowsBatchSize

type nativeCommentNotifyKey struct{}
type nativeCommentNotify func(*domain.Bootstrap)

// WithNativeCommentNotifications declares a replayable merge on the native
// comment route. The boolean tells the caller to omit its inline merge. The
// store still performs the merge on every fallback through the original writer.
func (r *IssueWriteAuthorizationRead) WithNativeCommentNotifications(ctx context.Context, token, issue string, input domain.CommentCreateInput, merge func(*domain.Bootstrap)) (context.Context, bool) {
	if merge == nil {
		return ctx, false
	}
	ctx = r.nativeCommentContext(ctx, token, issue, input, true)
	if token == "" || ctx.Value(nativeCommentSessionKey{}) != token {
		return ctx, false
	}
	return context.WithValue(ctx, nativeCommentNotifyKey{}, nativeCommentNotify(merge)), true
}

// No notification status or recipient predicate here: read and archived rows
// can be reopened without an issue edit. Bind only a single primary-key range.
func selectCommentHistory(ctx context.Context, tx *sqlTx, workspace, issue string, known map[string]bool, owner *ResourceRead) error {
	table := "workspace_content_records"
	if tx.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	projection := "1"
	if known != nil {
		projection = "CASE WHEN " + owner.byteLength("id") + "<=764 THEN id ELSE NULL END"
	}
	const where = "workspace_key=? AND kind='notification' AND resource_id=?"
	page := " ORDER BY id LIMIT " + strconv.Itoa(commentHistoryLimit+1)
	args := []any{workspace, issue}
	from := " FROM " + table + " WHERE " + where + page
	if known != nil {
		if tx.dialect == "postgres" {
			from, args = postgresPageLock(table, where, "id", page, args)
		} else {
			from += fenceLock(tx, true)
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+projection+from, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if known != nil {
			var id []byte
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if len(id) == 0 || known[string(id)] {
				return errCommentAudienceChanged
			}
			known[string(id)] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count > commentHistoryLimit {
		return errCommentAudienceChanged
	}
	return nil
}

// A locking lookup by parent can filesort and lock every matching
// delivery before LIMIT. Discover keys without locks, then lock only
// those primary keys in order.
// Recheck membership after waiting, before reading any worker state.
func mysqlCommentDeliveryLocks(ctx context.Context, rows *issueMutationRows, parents []string, limit int) (map[string]bool, error) {
	byParent, args := bindList("parent_id", parents)
	args = append([]any{rows.workspace}, args...)
	const selectID = "SELECT CASE WHEN OCTET_LENGTH(id)<=764 AND resource_id='' THEN id ELSE NULL END FROM workspace_content_records FORCE INDEX "
	const where = " WHERE workspace_key=? AND kind='delivery' AND "
	discover := selectID + "(content_parent_idx)" + where + byParent + " LIMIT " + strconv.Itoa(limit)
	keys, err := readCommentDeliveryKeys(ctx, rows.tx, discover, args, limit)
	if err != nil || len(keys) == 0 {
		return keys, err
	}
	byID, ids := bindList("id", sortedKeys(keys))
	lock := selectID + "(PRIMARY)" + where + "resource_id='' AND " + byID + " AND " + byParent + " ORDER BY id FOR UPDATE"
	bindings := append([]any{rows.workspace}, ids...)
	bindings = append(bindings, args[1:]...)
	locked, err := readCommentDeliveryKeys(ctx, rows.tx, lock, bindings, limit)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(locked, keys) {
		return nil, errCommentAudienceChanged
	}
	current, err := readCommentDeliveryKeys(ctx, rows.tx, discover, args, limit)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(current, keys) {
		return nil, errCommentAudienceChanged
	}
	return locked, nil
}

// Lock the exact delivery candidates before the payload reader runs. Keep
// the key set: a missing delivery must use INSERT, never overwrite a worker.
// The caller checks the selection again after locking the notifications.
func lockNativeDeliveries(ctx context.Context, rows *issueMutationRows, items []domain.Notification) (map[string]bool, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) > commentHistoryLimit {
		return nil, errCommentAudienceChanged
	}
	limit := 4*len(items) + 1
	if err := rows.owner.reserve(ctx, uint64(limit)*4096); err != nil {
		return nil, err
	}
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	slices.Sort(ids)
	if rows.tx.dialect == "mysql" {
		return mysqlCommentDeliveryLocks(ctx, rows, slices.Compact(ids), limit)
	}
	parents, values := bindList("parent_id", ids)
	where := "workspace_key=? AND kind='delivery' AND " + parents
	args := append([]any{rows.workspace}, values...)
	page := " LIMIT " + strconv.Itoa(limit)
	from := " FROM workspace_content_records WHERE " + where + " ORDER BY resource_id,id" + page
	if rows.tx.dialect == "postgres" {
		// Any full page means overflow. Discovery needs no ordering.
		from, args = postgresPageLock("workspace_content_records", where, "resource_id,id", page, args)
	}
	query := "SELECT CASE WHEN " + rows.owner.byteLength("id") + "<=764 THEN id ELSE NULL END" + from
	return readCommentDeliveryKeys(ctx, rows.tx, query, args, limit)
}

func readCommentDeliveryKeys(ctx context.Context, tx *sqlTx, query string, args []any, limit int) (map[string]bool, error) {
	selected, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer selected.Close()
	known := make(map[string]bool)
	for selected.Next() {
		var id []byte
		if err := selected.Scan(&id); err != nil {
			return nil, err
		}
		if len(id) == 0 || known[string(id)] || len(known)+1 >= limit {
			return nil, errCommentAudienceChanged
		}
		known[string(id)] = true
	}
	return known, selected.Err()
}

// Insert only. A competing writer that filled an absent key requires a
// fresh selection, including the delivery keys of the winning group.
func insertInboxRow(ctx context.Context, tx *sqlTx, workspace, kind, resource, id string, item any, store *SQLiteStore, batch *issueContentBatch) error {
	owner := &ResourceRead{store: store}
	defer owner.Close()
	raw, err := encodeOwnedMetadataValue(ctx, owner, item)
	if err != nil {
		return err
	}
	work, err := metadataOffloadAssemblyWork(ctx, raw, 4)
	if err != nil {
		return err
	}
	if err := owner.reserve(ctx, work); err != nil {
		return err
	}
	row, err := buildContentRecordRow(workspace, kind, resource, raw)
	if err != nil {
		return err
	}
	if row.id == "" || row.id != id || StripNUL(resource) != resource {
		return ErrBoundedMetadataCoverage
	}
	if batch != nil && batch.limit > 1 {
		// Each page has one resource and kind. The shared upsert writer
		// coalesces repeated keys, but inserts require a fresh selection.
		for i := range batch.rows {
			if batch.rows[i].id == id {
				return ErrConcurrentWrite
			}
		}
		row.insertOnly = true
		return batch.add(ctx, tx, row)
	}
	if _, err := tx.ExecContext(ctx, contentRecordUpsertPrefix+contentRecordTuple, row.args()...); err != nil {
		var my *mysql.MySQLError
		var pg *pgconn.PgError
		var sq *sqlite.Error
		if errors.As(err, &my) && my.Number == 1062 || errors.As(err, &pg) && pg.Code == "23505" ||
			errors.As(err, &sq) && (sq.Code() == 1555 || sq.Code() == 2067) {
			return ErrConcurrentWrite
		}
		return err
	}
	tx.noteNotificationRow(row, nil, false)
	return nil
}

// Discover only the active groups. The issue lock serializes comment writers,
// but inbox actions can still change which groups are active.
func discoverCommentGroups(ctx context.Context, rows *issueMutationRows, issue, cutoff string, audience map[string]bool) (map[string]bool, error) {
	store := rows.owner.store
	where := "workspace_key=? AND kind='notification' AND resource_id=? AND status='unread' AND " + store.timestampTextKey(store.jsonText("data", "updatedAt")) + ">=?"
	var groups map[string]bool
	err := visitDiscussionAudience(where, []any{rows.workspace, issue, cutoff}, audience, func(filter string, args []any) error {
		query := "SELECT CASE WHEN " + rows.owner.byteLength("id") + "<=764 THEN id ELSE NULL END FROM workspace_content_records WHERE " + filter + " LIMIT " + strconv.Itoa(commentHistoryLimit+1)
		var err error
		groups, err = readCommentDeliveryKeys(ctx, rows.tx, query, args, commentHistoryLimit+1)
		return err
	})
	return groups, err
}

func (r *boundedDiscussionAttempt) mergeNativeNotifications(ctx context.Context, tx *sqlTx, workspace, issue string, audience map[string]bool, merge nativeCommentNotify) error {
	data, store := r.data, r.owner.store
	rows := store.newIssueMutationRows(tx, workspace)
	r.owner.release = append(r.owner.release, rows.Close)
	cutoff := formatStoredTime(time.Now().Add(-6 * time.Hour))
	// Own both the discovered and the locked group keys.
	if err := rows.owner.reserve(ctx, 2*(commentHistoryLimit+1)*4096); err != nil {
		return err
	}
	tx.beginIssueInbox()
	groups, err := discoverCommentGroups(ctx, rows, issue, cutoff, audience)
	if err != nil {
		return err
	}
	parents := make([]domain.Notification, 0, len(groups))
	for id := range groups {
		parents = append(parents, domain.Notification{ID: id})
	}
	known, err := lockNativeDeliveries(ctx, rows, parents)
	if err != nil {
		return err
	}
	locked := make(map[string]bool)
	if err := selectCommentHistory(ctx, tx, workspace, issue, locked, rows.owner); err != nil {
		return err
	}
	if err := rows.beginDiscussion(ctx, workspace, issue); err != nil {
		return err
	}
	// Restrict payload reads to physical keys returned by the locking reads.
	// A newly inserted unrelated group must never be read and written back.
	if len(locked) > 0 {
		where, args := bindBootstrapRecordKeys("id", sortedKeys(locked), tx.dialect == "sqlite")
		where = "workspace_key=? AND kind='notification' AND resource_id=? AND status='unread' AND " + store.timestampTextKey(store.jsonText("data", "updatedAt")) + ">=? AND " + where
		args = append([]any{workspace, issue, cutoff}, args...)
		err := visitDiscussionAudience(where, args, audience, func(filter string, args []any) error {
			return discussionSelectedRows(ctx, rows, "notification", filter, args, " ORDER BY created_at,id", commentHistoryLimit, func(n domain.Notification) error {
				if !locked[n.ID] {
					return errCommentAudienceChanged
				}
				data.Notifications = append(data.Notifications, n)
				return nil
			})
		})
		if err != nil {
			return err
		}
	}
	for _, n := range data.Notifications {
		if !groups[n.ID] || n.IssueID != issue || !audience[n.RecipientID] {
			return errCommentAudienceChanged
		}
	}
	if len(data.Notifications) != len(groups) {
		return errCommentAudienceChanged
	}
	if len(groups) > 0 {
		// A channel can appear while waiting for its group. Restart with
		// the complete selection instead of acquiring a late delivery lock.
		byParent, args := bindList("parent_id", sortedKeys(groups))
		limit := 4*len(groups) + 1
		query := "SELECT CASE WHEN " + rows.owner.byteLength("id") + "<=764 AND resource_id='' THEN id ELSE NULL END FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND " + byParent + " LIMIT " + strconv.Itoa(limit)
		current, err := readCommentDeliveryKeys(ctx, tx, query, append([]any{workspace}, args...), limit)
		if err != nil {
			return err
		}
		if !maps.Equal(current, known) {
			return errCommentAudienceChanged
		}
	}
	if len(known) > 0 {
		where, args := bindBootstrapRecordKeys("id", sortedKeys(known), tx.dialect == "sqlite")
		where = "workspace_key=? AND kind='delivery' AND resource_id='' AND " + where
		err = discussionSelectedRows(ctx, rows, "delivery", where, append([]any{workspace}, args...), " ORDER BY id", len(known), func(d domain.NotificationDelivery) error {
			if !known[d.ID] {
				return errCommentAudienceChanged
			}
			data.NotificationDeliveries = append(data.NotificationDeliveries, d)
			return nil
		})
		if err != nil {
			return err
		}
		if len(data.NotificationDeliveries) != len(known) {
			return errCommentAudienceChanged
		}
	}
	// Match the original display refresh on the notification preimage only.
	refreshDisplayReferences(&domain.Bootstrap{Users: data.Users, Notifications: data.Notifications})
	base, deliveries := len(data.Notifications), len(data.NotificationDeliveries)
	if err := r.reserveValue(ctx, data.Notifications); err != nil {
		return err
	}
	if err := r.reserveValue(ctx, data.NotificationDeliveries); err != nil {
		return err
	}
	stamp := time.Now().UTC()
	data.Comments[issue][0].CreatedAt = stamp
	data.Activities[issue][0].CreatedAt = stamp
	// The snapshot that selected the audience has closed. Check readers
	// against the transaction holding the issue and delivery rows.
	lookup, err := newIssueEditorLookups(ctx, r.inputs, tx, workspace, data.Workspace.ID, data.Issues[0])
	if err != nil {
		return err
	}
	defer lookup.close()
	lookup.former = map[string]bool{}
	if err := lookup.loadFormer(); err != nil {
		return err
	}
	data.FormerMembers = func() map[string]bool { return lookup.former }
	data.IssueReaders = lookup.issueReaders
	if err := tx.issueInbox.fingerprintLoaded(*data); err != nil {
		return err
	}
	merge(data)
	data.FormerMembers, data.IssueReaders = nil, nil
	if err := lookup.check(); err != nil {
		return err
	}
	if err := r.reserveValue(ctx, data.Notifications); err != nil {
		return err
	}
	if err := r.reserveValue(ctx, data.NotificationDeliveries); err != nil {
		return err
	}
	return r.persistNativeNotifications(ctx, tx, workspace, issue, base, deliveries, nil, true)
}

// The fallback owns its issue row, but not notification state or worker
// progress. Every successful discussion read retains one raw value per
// decoded row, in order. A single issue contributes one notification bucket
// followed by its delivery rows. Validate the exact bytes before merging.
func (r *boundedDiscussionAttempt) lockFallbackPreimages(ctx context.Context, tx *sqlTx, workspace, issue string, raw [][]byte, groups, channels int) error {
	if len(raw) != groups+channels || len(r.data.Notifications) != groups || len(r.data.NotificationDeliveries) != channels {
		return ErrBoundedMetadataCoverage
	}
	if len(raw) == 0 {
		return nil
	}
	table, order := "workspace_content_records", "id"
	switch tx.dialect {
	case "mysql":
		table += " FORCE INDEX (PRIMARY)"
		order += " FOR UPDATE"
	case "postgres":
		order += ` COLLATE "C" FOR UPDATE`
	}
	var conflict error
	lockKind := func(kind, resource string, start, count int) error {
		if count == 0 {
			return nil
		}
		ids := make([]string, 0, count)
		expected := make(map[string][]byte, count)
		var retainCost uint64 = 64 << 10
		for i := range count {
			var id string
			if kind == "notification" {
				n := r.data.Notifications[i]
				if n.IssueID != issue {
					return ErrBoundedMetadataCoverage
				}
				id = n.ID
			} else {
				id = r.data.NotificationDeliveries[i].ID
			}
			if id == "" || StripNUL(id) != id {
				return ErrBoundedMetadataCoverage
			}
			if _, duplicate := expected[id]; duplicate {
				return ErrBoundedMetadataCoverage
			}
			body := raw[start+i]
			ids = append(ids, id)
			expected[id] = body
			retainCost += uint64(len(id))*8 + 64
		}
		slices.Sort(ids)
		release, err := r.owner.retain(ctx, retainCost)
		if err != nil {
			return err
		}
		defer release()
		where, args := bindList("id", ids)
		rows, err := tx.QueryContext(ctx, "SELECT id,data FROM "+table+" WHERE workspace_key=? AND kind=? AND resource_id=? AND "+where+" ORDER BY "+order,
			append([]any{workspace, kind, resource}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var stored []byte
			if err := rows.Scan(&id, &stored); err != nil {
				return err
			}
			rowRelease, err := r.owner.retain(ctx, uint64(len(stored))*4+64)
			if err != nil {
				return err
			}
			body, ok := expected[id]
			if ok && bytes.Equal(stored, body) {
				delete(expected, id)
			} else {
				conflict = ErrConcurrentWrite
			}
			rowRelease()
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(expected) != 0 {
			conflict = ErrConcurrentWrite
		}
		return nil
	}
	if err := lockKind("delivery", "", groups, channels); err != nil {
		return err
	}
	if err := lockKind("notification", issue, 0, groups); err != nil {
		return err
	}
	return conflict
}

func (r *boundedDiscussionAttempt) persistNativeNotifications(ctx context.Context, tx *sqlTx, workspace, issue string, base, deliveries int, verified [][]byte, groupInserts bool) error {
	data, store := r.data, r.owner.store
	if len(data.Notifications) < base || len(data.NotificationDeliveries) < deliveries {
		return ErrBoundedMetadataCoverage
	}
	// The native merge only updates or appends. Persist comment and activity
	// first as before. No callback observes this temporary restricted copy.
	content := domain.Bootstrap{Comments: data.Comments, Activities: data.Activities}
	if err := persistDiscussion(ctx, tx, workspace, issue, "", content); err != nil {
		return err
	}
	// The optional page owns one existing prefix only. Flush and release
	// it before an insert or a change of kind.
	update := func(kind, resource string, offset, count int, at func(int) (string, any)) error {
		writeCtx := ctx
		if verified != nil {
			writeCtx = context.WithValue(ctx, legacyContentWriteBudgetKey{}, store)
		}
		batch, release := issueContentPage(writeCtx, verified != nil && count > 1)
		defer release()
		if batch != nil {
			batch.commentInbox = true
			writeCtx = context.WithValue(writeCtx, issueContentPageKey{}, batch)
		}
		for i := range count {
			id, item := at(i)
			_, hash, err := contentRecordHash(item)
			if err != nil {
				return err
			}
			if tx.issueInbox.content[kind][contentRecordKey{resource, id}].loaded == hash {
				continue
			}
			if verified == nil {
				if err := writeContentRecord(ctx, tx, workspace, kind, resource, item); err != nil {
					return err
				}
				continue
			}
			before := lockedContentRow{exists: true, raw: verified[offset+i], versionUnknown: true, batch: batch}
			write := func() error { return writeContentRecord(writeCtx, tx, workspace, kind, resource, item, before) }
			if err := batch.writeRow(writeCtx, tx, release, write); err != nil {
				return err
			}
		}
		return batch.flush(writeCtx, tx)
	}
	insert := func(kind, resource string, count int, at func(int) (string, any)) error {
		writeCtx := context.WithValue(ctx, legacyContentWriteBudgetKey{}, store)
		batch, release := issueContentPage(writeCtx, groupInserts && count > 1)
		defer release()
		if batch != nil {
			batch.commentInbox = true
			writeCtx = context.WithValue(writeCtx, issueContentPageKey{}, batch)
		}
		for i := range count {
			id, item := at(i)
			write := func() error { return insertInboxRow(writeCtx, tx, workspace, kind, resource, id, item, store, batch) }
			if err := batch.writeRow(writeCtx, tx, release, write); err != nil {
				return err
			}
		}
		return batch.flush(writeCtx, tx)
	}
	if err := update("notification", issue, 0, base, func(i int) (string, any) {
		n := data.Notifications[i]
		return n.ID, n
	}); err != nil {
		return err
	}
	if err := insert("notification", issue, len(data.Notifications)-base, func(i int) (string, any) {
		n := data.Notifications[base+i]
		return n.ID, n
	}); err != nil {
		return err
	}
	if err := update("delivery", "", base, deliveries, func(i int) (string, any) {
		d := data.NotificationDeliveries[i]
		return d.ID, d
	}); err != nil {
		return err
	}
	return insert("delivery", "", len(data.NotificationDeliveries)-deliveries, func(i int) (string, any) {
		d := data.NotificationDeliveries[deliveries+i]
		return d.ID, d
	})
}
