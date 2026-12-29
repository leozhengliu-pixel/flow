package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Compare the exact predicate used by the point writer with the writer's
// current locking read, including the last row of a second page.
func TestDiscussionNoticeLocks(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	const issue = "issue_lock_plan"
	data := &domain.Bootstrap{}
	var raw [][]byte
	var values []any
	for i := 200; i >= 0; i-- {
		id := fmt.Sprintf("key_%04d", 2*i)
		n := domain.Notification{ID: id, IssueID: issue, OccurrenceCount: i + 1}
		body, err := json.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		data.Notifications = append(data.Notifications, n)
		raw = append(raw, body)
		values = append(values, ws, "notification", issue, id, body)
		values = append(values, ws, "notification", issue, fmt.Sprintf("key_%04d", 2*i+1), body)
	}
	for i := range 2 {
		id := fmt.Sprintf("channel_%d", i)
		d := domain.NotificationDelivery{ID: id, NotificationID: "key_0000", Status: "pending"}
		body, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		data.NotificationDeliveries = append(data.NotificationDeliveries, d)
		raw = append(raw, body)
		values = append(values, ws, "delivery", "", id, body)
	}
	// A row with the same ID in another issue cannot satisfy the comparison.
	values = append(values, ws, "notification", "other", "key_0400", raw[0])
	const tuple = "(?,?,?,?,'',?)"
	if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES `+strings.Repeat(tuple+",", len(values)/5-1)+tuple, values...); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "postgres" {
		if _, err := f.db.ExecContext(ctx, "ANALYZE workspace_content_records"); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []string{"unchanged", "changed", "deleted", "read", "archived", "delivery", "cancel"} {
		t.Run(change, func(t *testing.T) {
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			r := discussionWriteInputs{boundedDiscussionAttempt: &boundedDiscussionAttempt{owner: owner, data: data},
				small: newSmallRecordAttempt(f.SQLiteStore, tx, owner, ws, copyStamp{}, nil), write: &DiscussionWrite{IssueID: issue},
				notificationRows: raw, notifications: 201, deliveries: 2}
			kind, resource, id, body := "notification", issue, "key_0400", raw[0]
			if change == "delivery" {
				kind, resource, id, body = "delivery", "", "channel_1", raw[202]
			}
			where := " WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?"
			key := []any{ws, kind, resource, id}
			switch change {
			case "deleted":
				_, err = tx.ExecContext(ctx, "DELETE FROM workspace_content_records"+where, key...)
			case "changed", "read", "archived", "delivery":
				n := data.Notifications[0]
				at := time.Now().UTC()
				n.OccurrenceCount++
				if change == "read" {
					n.ReadAt = &at
				}
				if change == "archived" {
					n.ArchivedAt = &at
				}
				next, e := json.Marshal(n)
				if e != nil {
					t.Fatal(e)
				}
				if change == "delivery" {
					next = raw[201]
				}
				_, err = tx.ExecContext(ctx, "UPDATE workspace_content_records SET data=?,status=?"+where, append([]any{next, change}, key...)...)
			}
			if err != nil {
				t.Fatal(err)
			}
			probe, cancel := context.WithCancel(ctx)
			defer cancel()
			if change == "cancel" {
				cancel()
			}
			var one int
			want := tx.QueryRowContext(probe, "SELECT 1 FROM workspace_content_records"+where+" AND data=?"+r.small.lock, append(key, body)...).Scan(&one)
			if errors.Is(want, sql.ErrNoRows) {
				want = ErrConcurrentWrite
			}
			var statement string
			var args []any
			got := r.lockNotifications(WithSQLStatementArgsObserverForTesting(probe, func(q string, a []any) {
				if strings.Contains(q, "CASE id WHEN") && len(a) > len(args) {
					statement, args = q, slices.Clone(a)
				}
			}))
			if !errors.Is(got, want) || (got == nil) != (change == "unchanged") {
				t.Fatalf("point=%v grouped=%v", want, got)
			}
			if change != "unchanged" {
				return
			}
			if statement == "" {
				t.Fatal("missing grouped notification lock")
			}
			if len(args) != 603 {
				t.Fatalf("expected a 200-key page, got %d parameters", len(args))
			}
			switch f.dialect {
			case "mysql":
				checkNativeCommentPlan(t, ctx, tx, statement, args, "PRIMARY", "resource_id", 1)
				var plan string
				if err := tx.QueryRowContext(ctx, "EXPLAIN FORMAT=JSON "+statement, args...).Scan(&plan); err != nil {
					t.Fatal(err)
				}
				compact := strings.Join(strings.Fields(plan), "")
				if !strings.Contains(compact, `"used_key_parts":["workspace_key","kind","resource_id","id"]`) || !strings.Contains(compact, `"access_type":"range"`) {
					t.Fatal("expected a complete primary-key range")
				}
				t.Log("EXPLAIN range on PRIMARY(workspace_key,kind,resource_id,id), no filesort")
			case "postgres":
				var plan string
				if err := tx.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+statement, args...).Scan(&plan); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(plan, `"Node Type": "LockRows"`) || !strings.Contains(statement, `ORDER BY id COLLATE "C" FOR UPDATE`) {
					t.Fatal("expected ordered row locks")
				}
				for line := range strings.SplitSeq(plan, "\n") {
					if strings.Contains(line, "Node Type") || strings.Contains(line, "Sort Key") || strings.Contains(line, "Index Name") {
						t.Log(strings.TrimSpace(line))
					}
				}
			}
			if f.dialect != "sqlite" {
				var other string
				if err := f.db.QueryRowContext(ctx, "SELECT id FROM workspace_content_records"+where+" FOR UPDATE NOWAIT", ws, "notification", issue, "key_0001").Scan(&other); err != nil || other != "key_0001" {
					t.Fatalf("unselected neighbor: %v", err)
				}
			}
		})
	}
	t.Run("overlapping chunks", func(t *testing.T) {
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		at := time.Now().UTC()
		n := domain.Notification{ID: "recent", IssueID: issue, RecipientID: "u", CreatedAt: at, UpdatedAt: at}
		d := domain.NotificationDelivery{ID: "recent_delivery", NotificationID: n.ID, RecipientID: n.RecipientID, Status: "pending", CreatedAt: at}
		if err := writeContentRecord(ctx, tx, ws, "notification", issue, n); err != nil {
			t.Fatal(err)
		}
		if err := writeContentRecord(ctx, tx, ws, "delivery", "", d); err != nil {
			t.Fatal(err)
		}
		rows := f.newIssueMutationRows(tx, ws)
		defer rows.Close()
		audience := map[string]bool{"U": true, "u": true}
		parents := []domain.Notification{n}
		for i := range 499 {
			id := fmt.Sprintf("m%03d", i)
			audience[id] = true
			parents = append(parents, domain.Notification{ID: id})
		}
		selected, err := rows.activeDiscussionNotifications(ctx, issue, audience)
		if err != nil {
			t.Fatal(err)
		}
		notices := selected[issue]
		// On case-sensitive columns repeat the last recipient explicitly.
		if f.dialect != "mysql" {
			again, err := rows.activeDiscussionNotifications(ctx, issue, map[string]bool{"u": true})
			if err != nil {
				t.Fatal(err)
			}
			notices = append(notices, again[issue]...)
		}
		deliveries, err := rows.issueNotificationDeliveries(ctx, append(parents, n))
		if err != nil || len(notices) != 2 || len(deliveries) != 2 || len(rows.discussion.raw) != 4 {
			t.Fatalf("overlap: notices=%d deliveries=%d bodies=%d err=%v", len(notices), len(deliveries), len(rows.discussion.raw), err)
		}
		data := &domain.Bootstrap{Notifications: notices, NotificationDeliveries: deliveries}
		r := discussionWriteInputs{boundedDiscussionAttempt: &boundedDiscussionAttempt{owner: rows.owner, data: data},
			small: newSmallRecordAttempt(f.SQLiteStore, tx, rows.owner, ws, copyStamp{}, nil), write: &DiscussionWrite{IssueID: issue},
			notificationRows: slices.Clone(rows.discussion.raw), notifications: 2, deliveries: 2}
		var locked []string
		err = r.lockNotifications(WithSQLStatementArgsObserverForTesting(ctx, func(q string, a []any) {
			if strings.Contains(q, "CASE id WHEN") {
				for _, id := range a[3 : 3+(len(a)-3)/3] {
					locked = append(locked, id.(string))
				}
			}
		}))
		if err != nil || !slices.Equal(locked, []string{d.ID, n.ID}) || len(data.Notifications) != 2 || len(data.NotificationDeliveries) != 2 {
			t.Fatalf("locked=%v notices=%d deliveries=%d err=%v", locked, len(data.Notifications), len(data.NotificationDeliveries), err)
		}
		for _, i := range []int{1, 3} {
			r.notificationRows[i] = append(slices.Clone(rows.discussion.raw[i]), ' ')
			if err := r.lockNotifications(ctx); !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("different preimage at %d: %v", i, err)
			}
			r.notificationRows[i] = rows.discussion.raw[i]
		}
	})
}

// The ordinary writer sees the peer's committed edit before it starts.
// On locking engines the admitted writer sees it after loading its inputs.
// SQLite grants one writer turn, so both observe the serial ordering there.
func TestDiscussionNoticeDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, scenario := range []string{"changed", "deleted", "read", "archived", "cancel", "rollback", "thread-delete"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := journalScaleDatabaseConfig(t)
			f := seedDiscussionThread(t, openJournalScaleDatabase(t, cfg), true)
			ctx := t.Context()
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			for _, issue := range f.issues {
				root := issue.ID + "-root"
				for i := range 3 {
					id := fmt.Sprintf("%s-child-%d", issue.ID, i)
					if err := writeContentRecord(ctx, tx, f.ws, "comment", issue.ID, domain.Comment{ID: id, ParentID: &root, Body: id, Version: 1, User: f.actor, CreatedAt: f.at}); err != nil {
						t.Fatal(err)
					}
					n := domain.Notification{ID: id + "-notice", IssueID: issue.ID, RecipientID: f.watcher, Actor: f.actor, GroupKey: id, Type: "comment", Category: "comments", OccurrenceCount: 1, CreatedAt: f.at, UpdatedAt: f.at}
					if i == 1 {
						n.GroupKey = f.watcher + ":" + issue.ID + ":comments"
					}
					if err := writeContentRecord(ctx, tx, f.ws, "notification", issue.ID, n); err != nil {
						t.Fatal(err)
					}
					d := domain.NotificationDelivery{ID: id + "-delivery", NotificationID: n.ID, RecipientID: f.watcher, Channel: "chat", Status: "pending", CreatedAt: f.at, UpdatedAt: f.at}
					if err := writeContentRecord(ctx, tx, f.ws, "delivery", "", d); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if p, err := f.PrepareBoundedMetadata(ctx); err != nil || !p.Ready {
				t.Fatalf("prepare ready=%t: %v", p.Ready, err)
			}
			if err := f.view.RefreshInstalledMetadataSource(ctx, f.ws); err != nil {
				t.Fatal(err)
			}
			peer, err := OpenDatabaseContext(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			failure := errors.New("discussion rollback")
			if scenario == "rollback" {
				f.view.SetWriteCommitForTesting(t, false, func() error { return failure }, nil, false)
			}
			var results [2]string
			for index, issue := range f.issues {
				admitted := index == 1
				seen, head := eventIDs(t, f.view, f.ws), scaleHead(t, f.scaleFixture)
				before := businessRows(t, f.view, f.ws, issue.ID)
				notice := issue.ID + "-child-1-notice"
				editPeer := func() error {
					if scenario == "deleted" {
						_, err := peer.db.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", f.ws, issue.ID, notice)
						return err
					}
					_, err := peer.UpdateNotificationRecord(ctx, f.ws, f.watcher, notice, "notification.updated", nil, func(n *domain.Notification) {
						switch scenario {
						case "changed":
							n.Favorite = true
						case "read":
							n.ReadAt = &f.at
						case "archived":
							n.ArchivedAt = &f.at
						}
					})
					return err
				}
				modified := scenario == "changed" || scenario == "deleted" || scenario == "read" || scenario == "archived"
				during := modified && admitted && f.dialect != "sqlite"
				if modified && !during {
					if err := editPeer(); err != nil {
						t.Fatal(err)
					}
				}
				op := f.operations(issue)[2]
				if scenario == "thread-delete" {
					op = f.operations(issue)[7]
				}
				request, cancel := context.WithCancel(scaleResourceOutputContext(t))
				edit, calls := op.edit, 0
				var answer domain.Comment
				op.edit = func(d *domain.Bootstrap, target domain.Issue) error {
					calls++
					if err := edit(d, target); err != nil {
						return err
					}
					if scenario != "thread-delete" {
						answer = d.Comments[issue.ID][0]
					}
					if scenario == "cancel" {
						cancel()
					}
					if during && calls == 1 {
						return editPeer()
					}
					return nil
				}
				err := f.run(t, request, issue, op, admitted)
				cancel()
				var want error
				if scenario == "cancel" {
					want = context.Canceled
				}
				if scenario == "rollback" {
					want = failure
				}
				if !errors.Is(err, want) || calls != 1 && !during || during && calls != 2 {
					t.Fatalf("admitted=%t callbacks=%d: %v", admitted, calls, err)
				}
				rows := businessRows(t, f.view, f.ws, issue.ID)
				events := newEvents(t, f.view, f.ws, seen)
				page, e := f.view.ReadCommittedChanges(ctx, f.data.Workspace.ID, head, 100, 0)
				if e != nil || page.HasMore || page.ResyncRequired {
					t.Fatalf("journal: %v", e)
				}
				if want != nil && (!reflect.DeepEqual(before, rows) || len(events) != 0 || len(page.Transactions) != 0) {
					t.Fatal("refused operation changed committed state")
				}
				if want == nil && (len(events) == 0 || len(page.Transactions) == 0) {
					t.Fatal("missing event or journal entry")
				}
				for i := range page.Transactions {
					page.Transactions[i].TxID, page.Transactions[i].Seq = "", ""
				}
				rows.Content = slices.DeleteFunc(rows.Content, func(row any) bool {
					raw, _ := json.Marshal(row)
					return !strings.Contains(string(raw), issue.ID)
				})
				threads, e := f.view.subscriptionsOf(ctx, f.ws, issue.ID)
				if e != nil {
					t.Fatal(e)
				}
				raw, e := json.Marshal([]any{answer, rows.IssueVersion, rows.Issue, rows.Content, threads, events, page.Transactions})
				if e != nil {
					t.Fatal(e)
				}
				results[index] = strings.NewReplacer(issue.ID, "issue", issue.Identifier, "identifier", fmt.Sprintf(`"number":%d`, issue.Number), `"number":0`).Replace(string(raw))
			}
			if results[0] != results[1] {
				t.Errorf("ordinary and admitted answers, rows, events or journal differ: %s / %s", results[0], results[1])
			}
		})
	}
}

func TestDiscussionNoticeMySQLPrimaryOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip("MySQL PRIMARY collation lock order")
	}
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	for _, extra := range []int{0, 5300} {
		issue := fmt.Sprintf("mixed_order_%d", extra)
		t.Run(issue, func(t *testing.T) {
			data := &domain.Bootstrap{}
			var raw [][]byte
			ids := []string{"notif_a", "notif_B"}
			for i := range extra {
				ids = append(ids, fmt.Sprintf("z%0189d", i))
			}
			// Include a matching-scope neighbor outside the expected key set.
			all := append(slices.Clone(ids), "notif_aa")
			for batch := range slices.Chunk(all, 100) {
				var args []any
				for _, id := range batch {
					n := domain.Notification{ID: id, IssueID: issue, RecipientID: "u"}
					if extra == 0 {
						n.Text = strings.Repeat("a", 140<<10)
					}
					body, err := json.Marshal(n)
					if err != nil {
						t.Fatal(err)
					}
					args = append(args, ws, issue, id, body)
					if id != "notif_aa" {
						data.Notifications = append(data.Notifications, n)
						raw = append(raw, body)
					}
				}
				const tuple = "(?,'notification',?,?,'','u','unread',?)"
				if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,owner_id,status,data) VALUES "+strings.Repeat(tuple+",", len(batch)-1)+tuple, args...); err != nil {
					t.Fatal(err)
				}
			}
			wait := fixtureLockWait(t, ctx, f.SQLiteStore)
			holder := holdFirstDiscussionNotice(t, f, issue)
			defer holder.Rollback()
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			r := discussionWriteInputs{boundedDiscussionAttempt: &boundedDiscussionAttempt{owner: owner, data: data},
				small: newSmallRecordAttempt(f.SQLiteStore, tx, owner, ws, copyStamp{}, nil), write: &DiscussionWrite{IssueID: issue},
				notificationRows: raw, notifications: len(raw)}
			var locked []string
			var scans int
			probe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, a []any) {
				if strings.Contains(q, "CASE id WHEN") {
					for _, id := range a[3 : 3+(len(a)-3)/3] {
						locked = append(locked, id.(string))
					}
				} else if strings.Contains(q, "ORDER BY id LIMIT") && !strings.Contains(q, "FOR UPDATE") {
					scans++
				}
			})
			done := make(chan struct{})
			var writeErr error
			go func() {
				defer close(done)
				writeErr = r.lockNotifications(probe)
			}()
			defer func() { holder.Rollback(); <-done }()
			waiting := wait(done)
			var held string
			holderErr := holder.QueryRowContext(ctx, discussionNoticePointLock+" NOWAIT", ws, issue, "notif_B").Scan(&held)
			holder.Rollback()
			<-done
			if err := f.db.QueryRowContext(ctx, discussionNoticePointLock+" NOWAIT", ws, issue, "notif_aa").Scan(&held); err != nil {
				t.Fatalf("unselected neighbor: %v", err)
			}
			if !waiting || holderErr != nil || writeErr != nil || !slices.Equal(locked, ids) || extra > 0 && scans < 2 {
				t.Fatalf("waiting=%v holder=%v writer=%v locked=%d first=%v scans=%d", waiting, holderErr, writeErr, len(locked), locked[:min(2, len(locked))], scans)
			}
		})
	}
}

// An equal stored body still needs its storage version checked after normalization.
func TestDiscussionCreateStoredVersion(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	for version, issue := range f.issues {
		ops := f.operations(issue)
		if err := f.run(t, scaleResourceOutputContext(t), issue, ops[0], true); err != nil {
			t.Fatal(err)
		}
		const where = " WHERE workspace_key=? AND kind='notification' AND resource_id=?"
		if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_content_records SET record_version=?"+where, version, f.ws, issue.ID); err != nil {
			t.Fatal(err)
		}
		var before, after []byte
		if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_content_records"+where, f.ws, issue.ID).Scan(&before); err != nil {
			t.Fatal(err)
		}
		op, edit := ops[1], ops[1].edit
		op.edit = func(d *domain.Bootstrap, target domain.Issue) error {
			if err := edit(d, target); err != nil {
				return err
			}
			var notice domain.Notification
			if err := json.Unmarshal(before, &notice); err != nil {
				return err
			}
			notice.GroupKey += "\x00"
			d.Notifications[0] = notice
			return nil
		}
		var reads, writes, stored int
		ctx := WithSQLStatementArgsObserverForTesting(scaleResourceOutputContext(t), func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) && args[1] == "notification" {
				writes++
			}
			if strings.HasSuffix(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") && args[len(args)-3] == "notification" {
				reads++
			}
		})
		if err := f.run(t, ctx, issue, op, true); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRowContext(t.Context(), "SELECT data,record_version FROM workspace_content_records"+where, f.ws, issue.ID).Scan(&after, &stored); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(before, after) || stored != 1 || writes != 1-version || reads != 2 {
			t.Fatalf("version=%d stored=%d reads=%d writes=%d", version, stored, reads, writes)
		}
	}
}
