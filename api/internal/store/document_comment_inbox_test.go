package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func documentCommentRows(f scaleFixture) domain.Bootstrap {
	data := domain.Bootstrap{Viewer: f.data.Viewer, Documents: []domain.Document{{ID: noticeDocument}}}
	addDocumentNotices(&data, 5, "desktop", "email")
	for i := range data.Notifications {
		n := &data.Notifications[i]
		n.Type, n.CommentID, n.RecipientID = "documentNewComment", "posted", n.ID
		n.OccurrenceCount = 2
		for j := range data.NotificationDeliveries[2*i : 2*i+2] {
			data.NotificationDeliveries[2*i+j].RecipientID = n.RecipientID
		}
	}
	data.Comments = map[string][]domain.Comment{noticeDocument: {{ID: "posted", Version: 1, Body: "Review", User: data.Viewer, CreatedAt: data.Notifications[0].CreatedAt}}}
	return data
}

func TestDocumentCommentInboxDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := journalScaleDatabase(t)
	view := noticeTestView(t, f)
	writer := view.coldReceiver()
	ws, eventID := f.data.Workspace.URLKey, "evt_"+f.data.Workspace.URLKey
	ctx := t.Context()
	// Put one existing group between two runs of new keys in each kind.
	seed := beginFenceTx(t, view)
	data := documentCommentRows(f)
	n := data.Notifications[2]
	n.OccurrenceCount, n.CommentID = 1, "earlier"
	for _, d := range data.NotificationDeliveries[4:6] {
		d.Status, d.Attempts = "sent", 1
		if err := writeContentRecord(ctx, seed, ws, "delivery", "", d); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeContentRecord(ctx, seed, ws, "notification", noticeDocument, n); err != nil {
		t.Fatal(err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	snapshot := func(tx *sqlTx) issueBatchSnapshot {
		return issueBatchSnapshot{
			content:  noticeResultRows(t, tx, ws, "SELECT kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id"),
			versions: noticeResultRows(t, tx, ws, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"),
			events:   noticeResultRows(t, tx, eventID, "SELECT event_type,aggregate_id,payload,created_at FROM domain_events WHERE id=?"),
			signals:  slices.Clone(tx.signals),
		}
	}
	committed := func() issueBatchSnapshot {
		tx := beginFenceTx(t, view)
		defer tx.Rollback()
		return snapshot(tx)
	}
	initial, head := committed(), scaleHead(t, f)
	type result struct {
		issueBatchSnapshot
		contentBytes, totalBytes int
	}
	run := func(mode string) result {
		t.Helper()
		tx := beginFenceTx(t, view)
		defer tx.Rollback()
		tx.beginIssueInbox()
		keys := []string{noticeDocument}
		before, err := scopedContent[domain.Notification](ctx, tx, ws, "notification", keys)
		if err != nil {
			t.Fatal(err)
		}
		loaded := domain.Bootstrap{Notifications: before[noticeDocument]}
		loaded.NotificationDeliveries, err = issueNotificationDeliveries(ctx, tx, ws, loaded.Notifications)
		if err != nil || len(loaded.Notifications) != 1 || len(loaded.NotificationDeliveries) != 2 {
			t.Fatal("load existing group", err)
		}
		if err := tx.issueInbox.fingerprintLoaded(loaded); err != nil {
			t.Fatal(err)
		}
		eventType := "document.comment_created"
		used := view.MetadataWorkUsedForTesting()
		if mode == "scalar" {
			// The edit route uses the same scoped writer without insert pages.
			eventType = "document.comment_updated"
		}
		if mode == "packet" {
			tx.importPacket = 1024
		}
		if mode == "budget" {
			defer view.SetMetadataWorkLimitForTesting(used + (4 << 20))()
		}
		input := ctx
		if mode == "encoding" {
			// The locks and optional page fit together, but the first row
			// needs at least another 128 KiB for encoding.
			input = withIssueRecordWriteAdmission(withCriticalAdmission(ctx), view)
			defer view.SetMetadataWorkLimitForTesting(used + issueContentPageBytes + (128 << 10))()
		}
		var writes, admitted, denied, refusedRows int
		stop := view.ObserveMetadataWorkForTesting(func(_, bytes int, refused bool) {
			if bytes == issueContentPageBytes {
				if refused {
					denied++
				} else {
					admitted++
				}
			} else if refused {
				refusedRows++
			}
		})
		writeCtx := WithSQLStatementArgsObserverForTesting(input, func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) && (args[1] == "notification" || args[1] == "delivery") {
				writes++
			}
		})
		_, err = writer.persistScopedRecords(writeCtx, tx, ws, eventType, documentCommentRows(f), nil, nil, false, keys)
		stop()
		if err != nil || tx.batchIssueJournal || view.MetadataWorkUsedForTesting() != used {
			t.Fatalf("%s scoped write, journal flag or retained work: %v", mode, err)
		}
		want := 15
		if mode == "paged" {
			want = 7 // Four new runs, three existing rows.
		}
		if writes != want || mode == "budget" && denied == 0 || mode == "paged" && admitted == 0 || mode == "scalar" && admitted+denied != 0 {
			t.Fatalf("%s statements=%d want %d admitted=%d denied=%d", mode, writes, want, admitted, denied)
		}
		if mode == "encoding" && (admitted == 0 || refusedRows == 0) {
			t.Fatalf("page admissions=%d row refusals=%d", admitted, refusedRows)
		}
		got := result{contentBytes: tx.writtenBytes}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: eventID, WorkspaceKey: ws, WorkspaceID: f.data.Workspace.ID,
			Type: "document.comment_created", AggregateID: noticeDocument, Payload: json.RawMessage(`{"body":"Review"}`), CreatedAt: n.CreatedAt.Format(time.RFC3339Nano)}); err != nil {
			t.Fatal(err)
		}
		abort := errors.New("rollback after document comment journal")
		hooks := &commitHooks{beforeCommit: func(current *sqlTx) {
			if current != tx {
				return
			}
			got.issueBatchSnapshot, got.totalBytes = snapshot(tx), tx.writtenBytes
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT j.payload FROM domain_events d LEFT JOIN record_journal_events e ON e.event_id=d.id AND e.workspace_id=d.workspace_id JOIN record_journal j ON j.id=COALESCE(e.journal_id,`+singleJournalID(view, "d.id")+`) AND j.workspace_id=d.workspace_id WHERE d.id=?`, eventID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &got.change); err != nil {
				t.Fatal(err)
			}
			got.change.TxID = ""
			tx.writeErr = abort
		}}
		defer view.db.commitHooks.Store(view.db.commitHooks.Swap(hooks))
		if err := tx.Commit(); !errors.Is(err, abort) || len(got.events) != 1 || len(got.signals) != 5 ||
			!reflect.DeepEqual(initial, committed()) || scaleHead(t, f) != head {
			t.Fatalf("%s rollback: events=%d signals=%d err=%v", mode, len(got.events), len(got.signals), err)
		}
		return got
	}
	want := run("scalar")
	modes := []string{"paged", "budget", "encoding"}
	if view.dialect == "mysql" {
		modes = append(modes, "packet")
	}
	for _, mode := range modes {
		if got := run(mode); !reflect.DeepEqual(want, got) {
			t.Errorf("%s content=%t versions=%t journal=%t events=%t signals=%t bytes=%d/%d total=%d/%d", mode,
				reflect.DeepEqual(got.content, want.content), reflect.DeepEqual(got.versions, want.versions), reflect.DeepEqual(got.change, want.change),
				reflect.DeepEqual(got.events, want.events), slices.Equal(got.signals, want.signals), got.contentBytes, want.contentBytes, got.totalBytes, want.totalBytes)
		}
	}
}

func TestDocumentCommentInboxDuplicateKey(t *testing.T) {
	f := journalScaleDatabase(t)
	view := noticeTestView(t, f)
	writer := view.coldReceiver()
	ws, head := f.data.Workspace.URLKey, scaleHead(t, f)
	attempts := 0
	err := mutationAttempts(t.Context(), 2, func(ctx context.Context) error {
		attempts++
		tx := beginFenceTx(t, view)
		defer tx.Rollback()
		tx.beginIssueInbox()
		data := documentCommentRows(f)
		injected := false
		writeCtx := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if attempts != 1 || injected || !strings.HasPrefix(q, contentRecordUpsertPrefix) || args[1] != "notification" {
				return
			}
			// Fill the last key after the locking read, on the same connection
			// so the test also exercises the single-writer database.
			injected = true
			other := data.Notifications[0]
			other.ReadAt = &other.CreatedAt
			if err := writeContentRecord(ctx, tx, ws, "notification", noticeDocument, other); err != nil {
				t.Fatal(err)
			}
		})
		_, err := writer.persistScopedRecords(writeCtx, tx, ws, "document.comment_created", data, nil, nil, false, []string{noticeDocument})
		if attempts == 1 && (!injected || !errors.Is(err, ErrConcurrentWrite) || len(tx.signals) != 0) {
			t.Fatalf("collision=%t err=%v signals=%d", injected, err, len(tx.signals))
		}
		if attempts == 2 && len(tx.signals) != 5 {
			t.Fatalf("retry signals=%d", len(tx.signals))
		}
		return err
	}, nil)
	if err != nil || attempts != 2 || scaleHead(t, f) != head {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
}
