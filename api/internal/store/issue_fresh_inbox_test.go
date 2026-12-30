package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueFreshInboxDifferential(t *testing.T) {
	statusInboxCaptureModes(t, checkIssueFreshInbox)
}

func checkIssueFreshInbox(t *testing.T) {
	useProductionAggregateLookups(t)
	f := issueRows(t, true, 1)
	ctx := withIssueRecordWriteAdmission(f.context(t), f.edit)
	at := time.Now().UTC().Truncate(time.Second)
	used := f.edit.MetadataWorkUsedForTesting()
	type result struct {
		issueBatchSnapshot
		bytes int
	}
	run := func(mode string, scalar bool) result {
		t.Helper()
		tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
			t.Fatal(err)
		}
		var workspaceID string
		if err := tx.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?", f.workspace).Scan(&workspaceID); err != nil {
			t.Fatal(err)
		}
		b, err := loadIssueInbox(ctx, tx, f.workspace, f.issue.ID)
		if err != nil || len(b.notifications) != 1 || len(b.deliveries) != 2 {
			t.Fatal("initial inbox", err)
		}
		var ns []domain.Notification
		var ds []domain.NotificationDelivery
		for _, i := range []int{3, 2, 1, 4} {
			ns = append(ns, domain.Notification{ID: f.notice(i), IssueID: f.issue.ID, RecipientID: f.viewer.ID, CreatedAt: at, UpdatedAt: at, OccurrenceCount: 1})
			ds = append(ds, domain.NotificationDelivery{ID: f.delivery(i, "email"), NotificationID: f.notice(i), RecipientID: f.viewer.ID, Channel: "email", Status: "pending", CreatedAt: at, UpdatedAt: at})
		}
		restore := func() {}
		switch mode {
		case "stored":
			// A notice outside the loaded window and a claimed delivery.
			ns[1] = b.notifications[0]
			for _, d := range b.deliveries {
				if d.Status == "delivering" {
					ds[1] = d
				}
			}
			b.notifications, b.deliveries = nil, nil
		case "duplicate":
			ns[2] = ns[0]
			ns[2].OccurrenceCount++
			ds[2] = ds[0]
			ds[2].Attempts++
		case "packet":
			tx.importPacket = 2048
		case "large":
			ns[2].Text = strings.Repeat("x", 128<<10)
			tx.maxTransactionBytes = 64 << 10
		case "pressure":
			restore = f.edit.SetMetadataWorkLimitForTesting(f.edit.MetadataWorkUsedForTesting() + 4<<20)
			defer restore()
		}
		ns, ds, err = b.lockChanged(ctx, tx, f.workspace, ns, ds)
		if err != nil {
			t.Fatal(err)
		}
		writes, inserts := 0, 0
		writeCtx := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) {
				writes++
				if !strings.HasSuffix(q, contentRecordUpsertSuffix) {
					inserts++
				}
			}
		})
		if scalar {
			for _, n := range ns {
				if err = writeContentRecord(writeCtx, tx, f.workspace, "notification", n.IssueID, n); err != nil {
					break
				}
			}
			if err == nil {
				for _, d := range ds {
					if err = writeContentRecord(writeCtx, tx, f.workspace, "delivery", "", d); err != nil {
						break
					}
				}
			}
		} else {
			err = b.writeChanged(writeCtx, tx, f.workspace, ns, ds)
		}
		restore()
		if mode == "large" {
			if !errors.Is(err, ErrTransactionWriteBudget) || !errors.Is(tx.Commit(), ErrTransactionWriteBudget) {
				t.Fatal("large notification", err)
			}
			if f.row(t, "notification", ns[0].ID, &domain.Notification{}) {
				t.Fatal("partial page committed")
			}
			return result{}
		}
		if err != nil {
			t.Fatal(err)
		}
		if !scalar && mode == "fresh" && (writes != 2 || inserts != 2) {
			t.Errorf("expected two insert pages, writes=%d inserts=%d", writes, inserts)
		}
		if (mode == "packet" || mode == "pressure") && writes != len(ns)+len(ds) {
			t.Errorf("%s writes=%d", mode, writes)
		}
		got := result{bytes: tx.writtenBytes}
		id := "evt_" + f.workspace
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: id, WorkspaceKey: f.workspace, WorkspaceID: workspaceID, AggregateID: f.issue.ID, Type: "issue.updated", Payload: json.RawMessage(`{"title":"Next"}`), CreatedAt: at.Format(time.RFC3339Nano)}); err != nil {
			t.Fatal(err)
		}
		stop := errors.New("inspect inbox before commit")
		hooks := &commitHooks{beforeCommit: func(current *sqlTx) {
			if current != tx {
				return
			}
			got.content = noticeResultRows(t, tx, f.workspace, "SELECT kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id")
			got.versions = noticeResultRows(t, tx, f.workspace, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key")
			got.signals = slices.Clone(tx.signals)
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT j.payload FROM domain_events d LEFT JOIN record_journal_events e ON e.event_id=d.id AND e.workspace_id=d.workspace_id JOIN record_journal j ON j.id=COALESCE(e.journal_id,`+singleJournalID(f.edit, "d.id")+`) AND j.workspace_id=d.workspace_id WHERE d.id=?`, id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &got.change); err != nil {
				t.Fatal(err)
			}
			got.change.TxID = ""
			tx.writeErr = stop
		}}
		defer f.edit.db.commitHooks.Store(f.edit.db.commitHooks.Swap(hooks))
		if err := tx.Commit(); !errors.Is(err, stop) {
			t.Fatal(err)
		}
		return got
	}
	modes := []string{"fresh", "stored", "duplicate", "large", "pressure"}
	if f.edit.dialect == "mysql" {
		modes = append(modes, "packet")
	}
	for _, mode := range modes {
		want, got := run(mode, true), run(mode, false)
		if !reflect.DeepEqual(got, want) || f.edit.MetadataWorkUsedForTesting() != used {
			t.Fatalf("%s: rows=%t versions=%t journal=%t signals=%t bytes=%d/%d work=%d/%d", mode, reflect.DeepEqual(got.content, want.content), reflect.DeepEqual(got.versions, want.versions), reflect.DeepEqual(got.change, want.change), slices.Equal(got.signals, want.signals), got.bytes, want.bytes, f.edit.MetadataWorkUsedForTesting(), used)
		}
	}

	checkIssueFreshCollision(t, f, 2, false)
	checkIssueFreshCollision(t, f, 3, true)
}

func checkIssueFreshCollision(t *testing.T, f issueRowsFixture, key int, mixed bool) {
	ctx := withIssueRecordWriteAdmission(f.context(t), f.edit)
	at := time.Now().UTC().Truncate(time.Second)
	tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
		t.Fatal(err)
	}
	first := domain.NotificationDelivery{ID: f.delivery(1, "email"), NotificationID: f.notice(1), RecipientID: f.viewer.ID, Channel: "email", Status: "pending", CreatedAt: at, UpdatedAt: at}
	second := first
	second.ID, second.NotificationID = f.delivery(key, "email"), f.notice(key)
	filled := false
	writeCtx := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if filled || !strings.HasPrefix(q, contentRecordUpsertPrefix) || args[1] != "delivery" {
			return
		}
		filled = true
		peer := tx
		if tx.dialect != "sqlite" {
			peer = beginFenceTx(t, f.other)
			defer peer.Rollback()
		}
		claim := second
		claim.Status, claim.Attempts = "delivering", 3
		if err := writeContentRecord(t.Context(), peer, f.workspace, "delivery", "", claim); err != nil {
			t.Fatal(err)
		}
		if peer != tx {
			if err := peer.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	})
	items := []domain.NotificationDelivery{first, second}
	if mixed {
		stored := first
		stored.ID, stored.NotificationID = f.delivery(0, "email"), f.notice(0)
		items = []domain.NotificationDelivery{second, first, stored}
	}
	err = (&issueInbox{}).writeChanged(writeCtx, tx, f.workspace, nil, items)
	if !filled || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("filled=%t conflict=%v", filled, err)
	}
	if err := tx.Rollback(); err != nil || f.status(t, 1, "email") != "" {
		t.Fatal("partial delivery page", err)
	}
	if tx.dialect != "sqlite" && f.status(t, key, "email") != "delivering" {
		t.Fatal("expected the peer's claim")
	}
}
