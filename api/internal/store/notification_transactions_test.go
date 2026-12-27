package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestNotificationBatchJournalDeletes(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	const total = 5000
	ws, owner := f.data.Workspace.URLKey, "batch-"+f.data.Viewer.ID
	now := time.Now().UTC()
	rows := make([]contentRecordRow, total)
	for i := range rows {
		n := domain.Notification{ID: fmt.Sprintf("notice-%04d", i), RecipientID: owner, CreatedAt: now, UpdatedAt: now}
		row, err := contentRecordRowFor(ws, "notification", "", n)
		if err != nil {
			t.Fatal(err)
		}
		rows[i] = row
	}
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.batchIssueJournal = true
	if err := writeContentRecordRows(ctx, tx, rows); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	deletes, singles := 0, 0
	watch := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "DELETE") && strings.Contains(q, "FROM record_journal_dirty") {
			deletes++
			if strings.Contains(q, "record_key=?") {
				singles++
			}
			if !strings.Contains(q, "tx_id=?") || strings.Contains(q, "FOR UPDATE") {
				t.Fatalf("unexpected journal delete: %s", q)
			}
		}
	})
	count, err := f.BatchNotificationRecords(watch, ws, owner, domain.NotificationBatchInput{Action: "markAllRead"}, nil)
	if err != nil || count != total || deletes == 0 || deletes > 20 || singles != 0 {
		t.Fatalf("matched %d, journal deletes %d (%d single): %v", count, deletes, singles, err)
	}
	var dirty int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?", ws).Scan(&dirty); err != nil || dirty != 0 {
		t.Fatalf("remaining journal keys %d: %v", dirty, err)
	}
	state, err := f.NotificationState(ctx, ws, owner)
	if err != nil || state.UnreadCount != 0 {
		t.Fatalf("remaining unread %d: %v", state.UnreadCount, err)
	}
}

func requireNotificationLocksFree(t *testing.T, s *SQLiteStore) {
	t.Helper()
	if !s.writeMu.TryLock() {
		t.Fatal("notification transaction held writeMu")
	}
	s.writeMu.Unlock()
	if !s.mu.TryLock() {
		t.Fatal("notification transaction held the workspace image lock")
	}
	s.mu.Unlock()
}

func TestNotificationWriteLocksAndCommit(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
	for _, shape := range []string{"batch", "single"} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lost=%t", shape, lost), func(t *testing.T) {
				id := scaleNotifications(t, f.SQLiteStore, f.data)[0].ID
				var events []any
				commits, published := 0, 0
				ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					requireNotificationLocksFree(t, f.SQLiteStore)
					if q == insertDomainEventSQL {
						events = append(events, args[0])
					}
				})
				old := f.db.commitHooks.Swap(&commitHooks{commitAnswer: func(*sqlTx) error {
					requireNotificationLocksFree(t, f.SQLiteStore)
					commits++
					if lost {
						return errors.New("lost notification commit reply")
					}
					return nil
				}})
				defer f.db.commitHooks.Store(old)
				f.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
				defer f.SetRealtimeSink(nil)
				var err error
				if shape == "batch" {
					_, err = f.BatchNotificationRecords(ctx, ws, owner, domain.NotificationBatchInput{Action: "markRead", IDs: []string{id}}, nil)
				} else {
					now := time.Now().UTC()
					_, err = f.UpdateNotificationRecord(ctx, ws, owner, id, "notification.updated", nil, func(n *domain.Notification) { n.ReadAt = &now })
				}
				if lost && !errors.Is(err, ErrCommitOutcomeUnknown) || !lost && err != nil {
					t.Fatalf("lost=%t: %v", lost, err)
				}
				if len(events) != 1 || commits != 1 || lost && published != 0 || !lost && published != 1 {
					t.Fatalf("events=%d commits=%d published=%d err=%v", len(events), commits, published, err)
				}
				var count int
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND id=?", f.data.Workspace.ID, events[0]).Scan(&count); err != nil || count != 1 {
					t.Fatalf("stored events=%d: %v", count, err)
				}
				got, err := f.NotificationRecord(t.Context(), ws, owner, id)
				if err != nil || got.ReadAt == nil {
					t.Fatalf("stored read=%v: %v", got.ReadAt, err)
				}
			})
		}
	}
}

// Commit the competing transaction after selection but before the batch
// locks the row. SQLite can revisit the page after a snapshot retry.
func TestNotificationBatchInterleavings(t *testing.T) {
	cfg := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, cfg)
	peer, err := OpenDatabaseContext(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
	for _, race := range []string{"batch", "single", "arrival", "peer"} {
		t.Run(race, func(t *testing.T) {
			ctx := t.Context()
			target := scaleNotifications(t, f.SQLiteStore, f.data)[0]
			input := domain.NotificationBatchInput{Action: "markRead", IDs: []string{target.ID}}
			if race == "arrival" {
				// This key sorts before the page's high water mark on retry.
				input.IDs = append(input.IDs, "arrival")
			}
			var firstRead *time.Time
			ran := false
			compete := func() {
				if ran {
					return
				}
				ran = true
				requireNotificationLocksFree(t, f.SQLiteStore)
				switch race {
				case "batch":
					count, err := f.BatchNotificationRecords(ctx, ws, owner, input, nil)
					if err != nil || count != 1 {
						t.Fatalf("inner batch matched %d: %v", count, err)
					}
					first, err := f.NotificationRecord(ctx, ws, owner, target.ID)
					if err != nil || first.ReadAt == nil {
						t.Fatalf("first read=%v: %v", first.ReadAt, err)
					}
					firstRead = first.ReadAt
				case "single", "peer":
					writer := f.SQLiteStore
					if race == "peer" {
						writer = peer
					}
					_, err := writer.UpdateNotificationRecord(ctx, ws, owner, target.ID, "notification.updated", nil, func(n *domain.Notification) {
						n.Favorite = true
						if race == "peer" {
							n.OccurrenceCount++
						}
					})
					if err != nil {
						t.Fatal(err)
					}
				case "arrival":
					tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					next := target
					next.ID = "arrival"
					if err := writeContentRecord(ctx, tx, ws, "notification", "", next); err != nil {
						t.Fatal(err)
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
			}
			watch := context.WithValue(ctx, notificationPageHookKey{}, compete)
			count, err := f.BatchNotificationRecords(watch, ws, owner, input, nil)
			want := 1
			if race == "peer" {
				want = 0
			}
			if err != nil || !ran || count != want {
				t.Fatalf("competed=%t matched=%d want=%d: %v", ran, count, want, err)
			}
			got, err := peer.NotificationRecord(ctx, ws, owner, target.ID)
			if err != nil || (got.ReadAt == nil) != (race == "peer") {
				t.Fatalf("stored read=%v: %v", got.ReadAt, err)
			}
			if firstRead != nil && !firstRead.Equal(*got.ReadAt) {
				t.Fatalf("first read moved from %v to %v", firstRead, got.ReadAt)
			}
			if got.Favorite != (race == "single" || race == "peer") || race == "peer" && got.OccurrenceCount != target.OccurrenceCount+1 {
				t.Fatalf("read=%v favorite=%t occurrences=%d: %v", got.ReadAt, got.Favorite, got.OccurrenceCount, err)
			}
			if race == "arrival" {
				next, err := peer.NotificationRecord(ctx, ws, owner, "arrival")
				if err != nil || next.ReadAt != nil {
					t.Fatalf("new arrival read=%v: %v", next.ReadAt, err)
				}
			}
		})
	}
}

func TestNotificationBatchOppositeEdits(t *testing.T) {
	f := issueRows(t, false, 2)
	ctx := t.Context()
	ids := []string{f.notice(0), f.notice(1)}
	batch := func(ctx context.Context, action string, ids []string) {
		t.Helper()
		count, err := f.edit.BatchNotificationRecords(ctx, f.workspace, f.viewer.ID, domain.NotificationBatchInput{Action: action, IDs: ids}, nil)
		if err != nil || count != len(ids) {
			t.Fatalf("%s matched %d of %d: %v", action, count, len(ids), err)
		}
	}
	for _, outer := range []string{"markRead", "markUnread"} {
		batch(ctx, "markUnread", ids)
		batch(ctx, "markRead", ids[1:])
		inner := "markRead"
		if outer == inner {
			inner = "markUnread"
		}
		ran := false
		batch(context.WithValue(ctx, notificationPageHookKey{}, func() {
			if !ran {
				ran = true
				batch(ctx, inner, ids)
			}
		}), outer, ids)
		var x, y domain.Notification
		if !ran || !f.row(t, "notification", ids[0], &x) || !f.row(t, "notification", ids[1], &y) || (x.ReadAt == nil) != (y.ReadAt == nil) {
			t.Fatalf("outer %s, inner ran=%t, reads %v and %v", outer, ran, x.ReadAt, y.ReadAt)
		}
	}
}

func TestNotificationWriteReserve(t *testing.T) {
	f := issueRows(t, true, 1)
	s := f.edit
	read, err := s.HoldMetadataReadWorkForTesting(s.MetadataWorkReadRoomForTesting())
	if err != nil {
		t.Fatal(err)
	}
	defer read()
	queued, _ := interactiveWriteContext(t, time.Minute)
	reserve := s.MetadataWriteReserveForTesting()
	_, release, err := s.tryAdmitAdditionalMetadataWork(queued, reserve-reserve/4)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, _ := interactiveWriteContext(t, time.Minute)
	if _, err := s.BatchNotificationRecords(ctx, f.workspace, f.viewer.ID, domain.NotificationBatchInput{Action: "markAllRead"}, nil); err != nil {
		t.Errorf("batch with writer reserve: %v", err)
	}
	got, err := s.UpdateNotificationRecord(ctx, f.workspace, f.viewer.ID, f.notice(0), "notification.updated", nil, func(n *domain.Notification) { n.Favorite = true })
	if err != nil || !got.Favorite || got.ReadAt == nil {
		t.Fatalf("single with writer reserve: favorite=%t read=%v err=%v", got.Favorite, got.ReadAt, err)
	}
}

func TestSQLiteNotificationBatchWriterAdmission(t *testing.T) {
	s, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "inbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	data := s.Bootstrap()
	ws, owner := data.Workspace.URLKey, data.Viewer.ID
	id := scaleNotifications(t, s, data)[0].ID
	ran := false
	ctx := context.WithValue(t.Context(), notificationPageHookKey{}, func() {
		ran = true
		edit, _ := WithInteractiveWrite(t.Context(), time.Now().Add(20*time.Millisecond))
		_, err := s.UpdateNotificationRecord(edit, ws, owner, id, "notification.updated", nil, func(n *domain.Notification) { n.Favorite = true })
		if !errors.Is(err, ErrWriteLockBusy) {
			t.Fatalf("waiting writer: %v", err)
		}
	})
	if _, err := s.BatchNotificationRecords(ctx, ws, owner, domain.NotificationBatchInput{Action: "markRead", IDs: []string{id}}, nil); err != nil || !ran {
		t.Fatalf("batch reached selection=%t: %v", ran, err)
	}
	got, err := s.UpdateNotificationRecord(t.Context(), ws, owner, id, "notification.updated", nil, func(n *domain.Notification) { n.Favorite = true })
	if err != nil || !got.Favorite || got.ReadAt == nil {
		t.Fatalf("writer after batch: favorite=%t read=%v err=%v", got.Favorite, got.ReadAt, err)
	}
}

// Change the stored row after the callback's read in the same transaction
// so SQLite reaches the same comparison as the server databases.
func TestNotificationDocumentNoticeConflict(t *testing.T) {
	f := issueRows(t, true, 1)
	for _, kind := range []string{"notification", "delivery"} {
		t.Run(kind, func(t *testing.T) {
			ctx := f.context(t)
			tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			tx.beginIssueInbox()
			rows := f.edit.newIssueChildContentRows(tx, f.workspace)
			defer rows.Close()
			before, err := rows.loadMutationScope(ctx, []string{f.issue.ID})
			if err != nil || len(before.Notifications) != 1 || len(before.NotificationDeliveries) != 2 {
				t.Fatalf("loaded %d notices and %d deliveries: %v", len(before.Notifications), len(before.NotificationDeliveries), err)
			}
			if err := tx.issueInbox.fingerprintLoaded(before); err != nil {
				t.Fatal(err)
			}
			after := cloneCallbackInput(before)
			if kind == "notification" {
				current := before.Notifications[0]
				current.Favorite = true
				err = writeContentRecord(ctx, tx, f.workspace, kind, f.issue.ID, current)
				after.Notifications[0].OccurrenceCount++
			} else {
				current := before.NotificationDeliveries[0]
				current.Attempts++
				err = writeContentRecord(ctx, tx, f.workspace, kind, "", current)
				after.NotificationDeliveries[0].Status = "sent"
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := persistPortfolioDocumentNotices(ctx, tx, f.workspace, before, after); !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("expected a fresh %s preimage, got %v", kind, err)
			}
		})
	}
}
