package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

const noticeDocument = "document_point_00"

// Reverse callback order makes publication order observable independently of SQL order.
func addDocumentNotices(data *domain.Bootstrap, count int, channels ...string) {
	data.Documents[0].Title = "Revised"
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := count; i > 0; i-- {
		id := fmt.Sprintf("notice-%05d", i)
		n := domain.Notification{ID: id, SourceID: noticeDocument, SourceType: "document", RecipientID: data.Viewer.ID,
			Type: "documentChanges", Text: "Edit\x00 received", OccurrenceCount: 1, CreatedAt: at, UpdatedAt: at}
		data.Notifications = append(data.Notifications, n)
		for _, channel := range channels {
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{
				ID: "delivery_" + id + "_" + channel, NotificationID: id, RecipientID: n.RecipientID, Channel: channel,
				Status: "pending", CreatedAt: at, UpdatedAt: at, NextAttemptAt: &at})
		}
	}
}

func prepareNoticeEdit(t *testing.T, f scaleFixture, view *SQLiteStore, change func(*domain.Bootstrap)) *residentDocumentEdit {
	t.Helper()
	ctx := withMutationAggregateID(t.Context(), noticeDocument)
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
	e := &residentDocumentEdit{store: view, workspace: f.data.Workspace.URLKey, eventType: "document.updated", optimistic: true,
		profile: &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: noticeDocument, EditorSave: true}, scope: MutationScope{Resources: []string{noticeDocument}}}}
	t.Cleanup(e.release)
	if err := e.prepare(ctx, map[string]string{"title": "Revised"}, func(data *domain.Bootstrap) (string, error) {
		change(data)
		return noticeDocument, nil
	}, false); err != nil {
		t.Fatal(err)
	}
	return e
}

func noticeTestView(t *testing.T, f scaleFixture) *SQLiteStore {
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	return view
}

type documentNoticeResult struct {
	Document, Content, Versions [][]string
	Signals                     []notificationSignal
	Change                      CommittedChange
	Event, Aggregate, Payload   string
	Previous                    sql.NullString
	Unread                      int
}

func noticeResultRows(t *testing.T, tx *sqlTx, workspace, query string) [][]string {
	t.Helper()
	rows, err := tx.QueryContext(t.Context(), query, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var result [][]string
	for rows.Next() {
		row := make([]string, len(cols))
		args := make([]any, len(row))
		for i := range row {
			args[i] = &row[i]
		}
		if err := rows.Scan(args...); err != nil {
			t.Fatal(err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

// Roll back each arm so the next one starts at exactly the same versions.
// Only the generated event and journal IDs and wall clock are outside the comparison.
func noticeResult(t *testing.T, e *residentDocumentEdit, scalar bool) documentNoticeResult {
	t.Helper()
	ctx := t.Context()
	tx, err := e.store.db.BeginTx(ctx, e.store.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := e.writeRows(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if scalar {
		err = e.writeNotificationDelta(ctx, tx)
	} else {
		err = e.writeNotifications(ctx, tx)
	}
	if err != nil {
		t.Fatal(err)
	}
	var outcome residentWriteOutcome
	if err := e.writeEvent(ctx, tx, e.saveStamp(), &outcome); err != nil {
		t.Fatal(err)
	}
	if err := tx.flushRecordJournal(); err != nil {
		t.Fatal(err)
	}
	var result documentNoticeResult
	result.Document = noticeResultRows(t, tx, e.workspace, `SELECT record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' ORDER BY record_key`)
	result.Content = noticeResultRows(t, tx, e.workspace, `SELECT kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id`)
	result.Versions = noticeResultRows(t, tx, e.workspace, `SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key`)
	result.Signals = slices.Clone(tx.signals)
	var journal []byte
	if err := tx.QueryRowContext(ctx, `SELECT j.payload,d.event_type,d.aggregate_id,d.payload,d.previous_values
 FROM domain_events d JOIN record_journal_events l ON l.event_id=d.id AND l.workspace_id=d.workspace_id
 JOIN record_journal j ON j.id=l.journal_id AND j.workspace_id=l.workspace_id WHERE d.id=?`, outcome.event.ID).Scan(&journal, &result.Event, &result.Aggregate, &result.Payload, &result.Previous); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(journal, &result.Change); err != nil {
		t.Fatal(err)
	}
	result.Change.TxID = ""
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND owner_id=? AND status='unread' AND (next_attempt_at='' OR next_attempt_at<=?)`, e.workspace, e.data.Viewer.ID, time.Now().UTC().Format(issueRecordTimestamp)).Scan(&result.Unread); err != nil {
		t.Fatal(err)
	}
	var dirty int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal_dirty WHERE tx_id=?`, tx.journalToken).Scan(&dirty); err != nil || dirty != 0 {
		t.Fatalf("dirty=%d err=%v", dirty, err)
	}
	return result
}

func compareNoticeResults(t *testing.T, e *residentDocumentEdit) {
	t.Helper()
	want, got := noticeResult(t, e, true), noticeResult(t, e, false)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scalar comparison: rows=%t versions=%t signals=%t journal=%t event=%t unread=%d/%d",
			reflect.DeepEqual(got.Document, want.Document) && reflect.DeepEqual(got.Content, want.Content), reflect.DeepEqual(got.Versions, want.Versions), slices.Equal(got.Signals, want.Signals), reflect.DeepEqual(got.Change, want.Change),
			got.Event == want.Event && got.Payload == want.Payload && got.Aggregate == want.Aggregate && got.Previous == want.Previous, got.Unread, want.Unread)
	}
}

func TestDocumentNoticeGolden(t *testing.T) {
	f := journalScaleDatabase(t)
	view := noticeTestView(t, f)
	for _, count := range []int{0, 1, 5, 6, 200, 254, 255, 256} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			compareNoticeResults(t, prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) {
				if count > 200 {
					addDocumentNotices(data, count)
				} else {
					addDocumentNotices(data, count, "desktop", "email")
				}
			}))
		})
	}
	t.Run("duplicate", func(t *testing.T) {
		compareNoticeResults(t, prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) {
			addDocumentNotices(data, 8, "desktop")
			addDocumentNotices(data, 1, "desktop")
			data.Notifications[8].OccurrenceCount++
		}))
	})
	t.Run("hook", func(t *testing.T) {
		calls := 0
		view.setRecordJournalCommitHook(func(_ context.Context, _ *sqlTx, _ string, d []RecordDelta) error { calls += len(d); return nil })
		defer view.setRecordJournalCommitHook(nil)
		compareNoticeResults(t, prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) { addDocumentNotices(data, 8, "desktop") }))
		if calls != 34 {
			t.Fatalf("hook saw %d records, want 17 in each arm", calls)
		}
	})
	checkCoalescedNotices(t, f, view)
}

func checkCoalescedNotices(t *testing.T, f scaleFixture, view *SQLiteStore) {
	seed := prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) { addDocumentNotices(data, 12, "email", "desktop") })
	tx, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := seed.writeNotificationDelta(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	compareNoticeResults(t, prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) {
		data.Documents[0].Title = "Revised"
		future := time.Now().UTC().Add(time.Hour)
		for i := range data.Notifications {
			n := &data.Notifications[i]
			if i < 9 {
				n.OccurrenceCount++
			}
			switch i {
			case 0:
				n.ReadAt = &future
			case 1:
				n.SnoozedUntil = &future
			case 2:
				n.ArchivedAt = &future
			case 9:
				n.Text = "Same activity"
			}
		}
		for i := range data.NotificationDeliveries {
			if i%2 == 0 {
				data.NotificationDeliveries[i].Status = "delivered"
			}
		}
		data.Notifications = append(data.Notifications, domain.Notification{ID: "extra", SourceID: noticeDocument, RecipientID: data.Viewer.ID, OccurrenceCount: 1, CreatedAt: future})
	}))
}

func TestDocumentNoticeApplicationCapture(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		t.Skip("MySQL application capture")
	}
	repo := openCaptureStore(t, config, RecordJournalCaptureApplication)
	if repo.db.captureTriggers.Load() {
		t.Cleanup(func() { openCaptureStore(t, config, RecordJournalCaptureTriggers).Close() })
	}
	f := seedJournalScaleDatabase(t, repo)
	checkCoalescedNotices(t, f, noticeTestView(t, f))
}

func TestDocumentNoticePages(t *testing.T) {
	f := journalScaleDatabase(t)
	view := noticeTestView(t, f)
	for _, count := range []int{1, 5, 6, 199, 200, 201, 5000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			e := prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) { addDocumentNotices(data, count, "desktop", "email") })
			used := view.MetadataWorkUsedForTesting()
			tx, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var locked, written []string
			pages := 0
			limit := 200
			if view.dialect == "sqlite" {
				limit = 90
			}
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				switch {
				case strings.HasPrefix(q, "SELECT id,data,record_version FROM workspace_content_records"):
					if len(args) > 203 || len(written) > 0 {
						t.Fatal("expected bounded locks before all writes")
					}
					for _, id := range args[3:] {
						locked = append(locked, args[1].(string)+"/"+id.(string))
					}
				case strings.HasPrefix(q, contentRecordUpsertPrefix):
					pages++
					if len(args) > limit*10 || strings.Contains(q, "ON CONFLICT") != (count <= 5) {
						t.Fatalf("unexpected insert page %d (%d binds)", pages, len(args))
					}
					for i := 0; i < len(args); i += 10 {
						written = append(written, args[i+1].(string)+"/"+args[i+3].(string))
					}
				}
			})
			if err := e.writeNotifications(ctx, tx); err != nil {
				t.Fatal(err)
			}
			if len(written) != count*3 || len(tx.signals) != count {
				t.Fatalf("written=%d signals=%d", len(written), len(tx.signals))
			}
			if count <= 5 {
				if pages != count*3 || len(locked) != 0 || tx.batchIssueJournal {
					t.Fatal("small edit changed path")
				}
			} else if !slices.Equal(locked, written) || !slices.IsSorted(locked) || !tx.batchIssueJournal || pages != (count+limit-1)/limit+(2*count+limit-1)/limit {
				t.Fatalf("locks=%d pages=%d joined=%v", len(locked), pages, tx.batchIssueJournal)
			}
			if after := view.MetadataWorkUsedForTesting(); after != used {
				t.Fatalf("page reservations: before=%d after=%d", used, after)
			}
		})
	}
}

// Insert the last key on this connection just before its page executes. This
// reproduces a primary key collision even on databases with a single writer.
func TestDocumentNoticeCollision(t *testing.T) {
	f := journalScaleDatabase(t)
	view := noticeTestView(t, f)
	e := prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) { addDocumentNotices(data, 201, "email") })
	tx, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	inserted := false
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if !strings.HasPrefix(q, contentRecordUpsertPrefix) || args[1] != "notification" || args[len(args)-7] != "notice-00201" {
			return
		}
		inserted = true
		other := e.data.Notifications[0]
		other.ReadAt = &other.CreatedAt
		if err := writeContentRecord(t.Context(), tx, e.workspace, "notification", noticeDocument, other); err != nil {
			t.Fatal(err)
		}
	})
	err = e.writeNotifications(ctx, tx)
	if !inserted || err != residentFallback(residentNoticeKeyConflict) || len(tx.signals) != 0 {
		t.Fatalf("collision=%t error=%v signals=%d", inserted, err, len(tx.signals))
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := view.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind IN ('notification','delivery')`, e.workspace).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("remaining=%d err=%v", remaining, err)
	}
	if view.dialect != "sqlite" {
		t.Run("peer insert", func(t *testing.T) {
			edit := prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) { addDocumentNotices(data, 201, "email") })
			writer, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			// The peer commits after the locking read and the first insert pages.
			committed := false
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if !strings.HasPrefix(q, contentRecordUpsertPrefix) || args[1] != "notification" || args[len(args)-7] != "notice-00201" {
					return
				}
				peer, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Rollback()
				n := edit.data.Notifications[0]
				n.ReadAt = &n.CreatedAt
				if err := writeContentRecord(t.Context(), peer, edit.workspace, "notification", noticeDocument, n); err != nil {
					t.Fatal(err)
				}
				if err := peer.Commit(); err != nil {
					t.Fatal(err)
				}
				committed = true
			})
			if err := edit.writeNotifications(ctx, writer); !committed || err != residentFallback(residentNoticeKeyConflict) || len(writer.signals) != 0 {
				t.Fatalf("peer committed=%t err=%v signals=%d", committed, err, len(writer.signals))
			}
			if err := writer.Rollback(); err != nil {
				t.Fatal(err)
			}
			compareNoticeResults(t, prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) {
				if len(data.Notifications) != 1 || data.Notifications[0].ReadAt == nil || len(data.NotificationDeliveries) != 0 {
					t.Fatal("expected only the peer's read notice")
				}
				addDocumentNotices(data, 8, "email")
			}))
		})
	}

}

func TestDocumentNoticeRetry(t *testing.T) {
	f := journalScaleDatabase(t)
	view := noticeTestView(t, f)
	workspace := f.data.Workspace.URLKey
	ctx := WithMetadataOutputOwner(withMutationAggregateID(t.Context(), noticeDocument), func(close func()) bool { t.Cleanup(close); return true })
	calls := 0
	var published []notificationSignal
	sink := func(signals []notificationSignal) { published = append(published, signals...) }
	defer f.db.notified.Store(f.db.notified.Swap(&sink))
	defer SetResidentWriteBeforeCommitForTesting(func() {
		if calls != 1 {
			return
		}
		tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		at := time.Now().UTC().Add(time.Hour)
		n := domain.Notification{ID: "peer", RecipientID: f.data.Viewer.ID, SourceID: noticeDocument, ReadAt: &at, SnoozedUntil: &at, CreatedAt: at}
		if err := writeContentRecord(t.Context(), tx, workspace, "notification", noticeDocument, n); err != nil {
			t.Fatal(err)
		}
		d := domain.NotificationDelivery{ID: "delivery_peer_email", NotificationID: n.ID, RecipientID: n.RecipientID, Status: "delivered", CreatedAt: at}
		if err := writeContentRecord(t.Context(), tx, workspace, "delivery", "", d); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})()
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: noticeDocument, EditorSave: true}, scope: MutationScope{Resources: []string{noticeDocument}}}
	var outcome residentWriteOutcome
	handled, err := view.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
		calls++
		if calls > 1 && (len(data.Notifications) != 1 || data.Notifications[0].ReadAt == nil || data.Notifications[0].SnoozedUntil == nil || len(data.NotificationDeliveries) != 1 || data.NotificationDeliveries[0].Status != "delivered") {
			t.Fatal("retry did not reload inbox state")
		}
		addDocumentNotices(data, 8, "email")
		return noticeDocument, nil
	}, false, &outcome)
	if err != nil || !handled || !outcome.written || calls != 2 || len(published) != 8 {
		t.Fatalf("calls=%d written=%t signals=%d err=%v", calls, outcome.written, len(published), err)
	}
	state, err := view.NotificationState(t.Context(), workspace, f.data.Viewer.ID)
	if err != nil || state.UnreadCount != 8 {
		t.Fatalf("unread=%d err=%v", state.UnreadCount, err)
	}
}

func TestDocumentNoticeCommitChecks(t *testing.T) {
	f := journalScaleDatabase(t)
	view := noticeTestView(t, f)
	for _, enabled := range []int{0, 2} {
		t.Run(fmt.Sprintf("mode %d", enabled), func(t *testing.T) {
			e := prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) { addDocumentNotices(data, 8, "desktop") })
			tx, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(t.Context(), `UPDATE record_journal_mode SET enabled=? WHERE id=1`, enabled); err != nil {
				t.Fatal(err)
			}
			if _, err := e.commitStamp(t.Context(), tx); err != ErrRecordJournalCoverage {
				t.Fatalf("mode %d: %v", enabled, err)
			}
		})
	}
	t.Run("changed epoch", func(t *testing.T) {
		e := prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) { addDocumentNotices(data, 8, "desktop") })
		e.authzEpoch += ":stale"
		var order []string
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			switch {
			case strings.HasPrefix(q, "SELECT generation FROM record_journal_mode"):
				order = append(order, "mode")
			case strings.HasPrefix(q, "SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field=?"):
				order = append(order, "document")
			case strings.HasPrefix(q, "INSERT INTO workspace_metadata_records("):
				order = append(order, "document write")
			case strings.HasPrefix(q, "SELECT id,data,record_version FROM workspace_content_records"):
				order = append(order, "lock")
			case strings.HasPrefix(q, contentRecordUpsertPrefix):
				order = append(order, "write")
			case strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs"):
				order = append(order, "epoch")
			}
		})
		var outcome residentWriteOutcome
		if err := e.commitRows(ctx, &outcome, false); err != residentFallback("authorization changed") || outcome.written {
			t.Fatalf("stale epoch written=%t err=%v", outcome.written, err)
		}
		if !slices.Equal(order, []string{"mode", "document", "epoch"}) {
			t.Fatalf("lock order %v", order)
		}
		var rows int
		if err := view.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind IN ('delivery','notification')`, e.workspace).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("rolled back rows=%d err=%v", rows, err)
		}
	})
	t.Run("role under fences", func(t *testing.T) {
		e := prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) { addDocumentNotices(data, 8, "desktop") })
		var version, epoch, checked bool
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.HasPrefix(q, "SELECT field,record_key,version,deleted FROM record_versions") {
				version = true
			}
			if version && (strings.HasPrefix(q, "SELECT epoch,(SELECT generation") || strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs")) {
				epoch = true
			}
		})
		e.profile.request.CheckEditorRole = func(data domain.Bootstrap, doc domain.Document) bool {
			checked = epoch && doc.ID == noticeDocument && doc.Title != "Revised"
			return false
		}
		var outcome residentWriteOutcome
		if err := e.commitRows(ctx, &outcome, false); err != ErrAuthForbidden || !checked || outcome.written {
			t.Fatalf("checked=%t written=%t err=%v", checked, outcome.written, err)
		}
		var rows int
		if err := view.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind IN ('delivery','notification')", e.workspace).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("refused rows=%d err=%v", rows, err)
		}
	})
	t.Run("large payload", func(t *testing.T) {
		e := prepareNoticeEdit(t, f, view, func(data *domain.Bootstrap) {
			addDocumentNotices(data, 8)
			for i := range data.Notifications {
				data.Notifications[i].Text = strings.Repeat("x", 192<<10)
			}
		})
		tx, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		writes := 0
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if !strings.HasPrefix(q, contentRecordUpsertPrefix) {
				return
			}
			writes++
			size := 0
			for i := 5; i < len(args); i += 10 {
				size += len(args[i].([]byte))
			}
			if size > 1<<20 {
				t.Fatalf("page payload %d", size)
			}
		})
		if err := e.writeNotifications(ctx, tx); err != nil || writes != 2 {
			t.Fatalf("pages=%d err=%v", writes, err)
		}
	})
}
