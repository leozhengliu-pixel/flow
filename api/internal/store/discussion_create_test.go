package store

import (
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

// Compare the same callback and storage versions. Refuse commit after
// the journal has been drained so the next attempt sees the same rows.
func TestDiscussionCreateDifferential(t *testing.T) {
	discussionCreateDifferential(t, false)
}

func TestDiscussionFreshInboxDifferential(t *testing.T) {
	discussionCreateDifferential(t, true)
}

func discussionCreateDifferential(t *testing.T, fresh bool) {
	useProductionAggregateLookups(t)
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0].ID
	at := f.at.Add(time.Minute)
	seed, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Rollback()
	var rows []contentRecordRow
	add := func(row contentRecordRow, err error) {
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	var recipients []string
	seeded := 799
	if fresh {
		seeded = 2
	}
	for i := range seeded {
		user := fmt.Sprintf("recipient_%03d", i)
		recipients = append(recipients, user)
		n := domain.Notification{ID: "notice_" + user, RecipientID: user, IssueID: issue, Actor: f.actor, Type: "comment", Category: "comments",
			GroupKey: user + ":" + issue + ":comments", OccurrenceCount: 2, Favorite: i%2 == 0, CreatedAt: f.at, UpdatedAt: f.at}
		add(contentRecordRowFor(f.ws, "notification", issue, n))
		for _, channel := range []string{"desktop", "chat"} {
			d := domain.NotificationDelivery{ID: n.ID + "_" + channel, NotificationID: n.ID, RecipientID: user, Channel: channel,
				Status: "pending", Attempts: i % 3, CreatedAt: f.at, UpdatedAt: f.at}
			add(contentRecordRowFor(f.ws, "delivery", "", d))
		}
	}
	for part := range slices.Chunk(rows, 90) {
		if err := writeContentRecordRows(t.Context(), seed, part); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	const content = "SELECT kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id"
	const versions = "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"
	state := func(t *testing.T, tx *sqlTx) issueBatchSnapshot {
		return issueBatchSnapshot{
			content:  noticeResultRows(t, tx, f.ws, content),
			versions: noticeResultRows(t, tx, f.ws, versions),
			actors:   noticeResultRows(t, tx, f.ws, "SELECT issue_id,user_id,last_at FROM issue_actor_records WHERE workspace_key=? ORDER BY issue_id,user_id"),
			events:   noticeResultRows(t, tx, "evt_"+f.ws, "SELECT event_type,aggregate_id,payload,COALESCE(previous_values,''),created_at FROM domain_events WHERE id=?"),
			signals:  slices.Clone(tx.signals),
		}
	}
	committed := func(t *testing.T) issueBatchSnapshot {
		tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return state(t, tx)
	}
	initial, head := committed(t), scaleHead(t, f.scaleFixture)
	type result struct {
		issueBatchSnapshot
		contentBytes, totalBytes int
	}
	run := func(t *testing.T, count int, mode string) result {
		t.Helper()
		var writes, probes, inserts, inserted int
		ctx := WithSQLStatementArgsObserverForTesting(withIssueRecordWriteAdmission(WithRetryableEpochRead(ContextWithActor(t.Context(), f.actor)), f.view), func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) && !strings.HasSuffix(q, contentRecordUpsertSuffix) && (args[1] == "notification" || args[1] == "delivery") {
				inserts++
				inserted += len(args) / 10
			}
			if strings.HasPrefix(q, contentRecordUpsertPrefix) && (args[1] == "notification" || args[1] == "delivery") && strings.HasSuffix(q, contentRecordUpsertSuffix) {
				writes++
			}
			if strings.HasSuffix(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") && (args[len(args)-3] == "notification" || args[len(args)-3] == "delivery") {
				probes++
			}
		})
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
			t.Fatal(err)
		}
		tx.beginIssueInbox()
		if mode == "packet" {
			tx.importPacket = 2048
		}
		data := &domain.Bootstrap{NotificationPreferences: map[string]domain.NotificationPreferences{}}
		owner := &ResourceRead{store: f.view}
		r := &discussionWriteInputs{boundedDiscussionAttempt: &boundedDiscussionAttempt{owner: owner, data: data, rows: f.view.newIssueMutationRows(tx, f.ws)},
			small: newSmallRecordAttempt(f.view, tx, owner, f.ws, copyStamp{workspaceID: f.data.Workspace.ID}, nil),
			write: &DiscussionWrite{IssueID: issue}, creation: &domain.CommentCreateInput{Body: "New"}, event: "comment.created"}
		defer r.Close()
		audience := map[string]bool{}
		existing := count
		if fresh {
			existing = 0
			if count == 7 {
				existing = seeded
			}
			for i := range count - existing {
				audience[fmt.Sprintf("new_%04d", count-i)] = true
			}
		}
		for _, user := range recipients[:existing] {
			audience[user] = true
		}
		if err := r.loadNotifications(ctx, audience); err != nil {
			t.Fatal(err)
		}
		if r.notifications != existing || r.deliveries != 2*existing {
			t.Fatalf("loaded %d notices and %d deliveries", r.notifications, r.deliveries)
		}
		if mode == "duplicate" {
			// Overlapping parent chunks can select the last delivery twice.
			data.NotificationDeliveries = append(data.NotificationDeliveries, data.NotificationDeliveries[r.deliveries-1])
			r.notificationRows = append(r.notificationRows, r.notificationRows[len(r.notificationRows)-1])
			r.deliveries++
		}
		if err := tx.issueInbox.fingerprintLoaded(*data); err != nil {
			t.Fatal(err)
		}
		data.Comments = map[string][]domain.Comment{issue: {{ID: "added", Body: "New", Version: 1, CreatedAt: at, User: f.actor}}}
		data.Activities = map[string][]domain.ActivityEvent{issue: {{ID: "added_activity", Type: r.event, Actor: f.actor, CreatedAt: at}}}
		for i := range data.Notifications {
			MergeIssueOccurrence(&data.Notifications[i], domain.Notification{Actor: f.actor, OccurrenceCount: 1, CommentID: "added", ActivityID: "added_activity", UpdatedAt: at})
		}
		for i := range data.NotificationDeliveries {
			RequeueIssueDelivery(&data.NotificationDeliveries[i], "pending", at)
		}
		if fresh {
			for i := range count - existing {
				id := fmt.Sprintf("new_%04d", count-i)
				data.Notifications = append(data.Notifications, domain.Notification{ID: id, IssueID: issue, RecipientID: id, Category: "comments", Actor: f.actor, OccurrenceCount: 1, CreatedAt: at, UpdatedAt: at})
				for _, channel := range []string{"desktop", "chat"} {
					data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: id + "_" + channel, NotificationID: id, RecipientID: id, Channel: channel, Status: "pending", CreatedAt: at, UpdatedAt: at})
				}
			}
		} else if count == 5 {
			data.Notifications = append(data.Notifications, domain.Notification{ID: "added_notice", IssueID: issue, RecipientID: "new", OccurrenceCount: 1, CreatedAt: at, UpdatedAt: at})
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "added_delivery", NotificationID: "added_notice", RecipientID: "new", Channel: "chat", Status: "pending", CreatedAt: at})
		}
		switch mode {
		case "scalar":
			r.reuseInbox = false
		case "repeated", "occupied":
			last := &data.Notifications[len(data.Notifications)-1]
			last.ID = data.Notifications[0].ID
			if mode == "occupied" {
				last.ID = "notice_" + recipients[0]
			}
			if err := r.persist(ctx, domain.Bootstrap{}); !errors.Is(err, ErrConcurrentWrite) || len(tx.signals) != 0 {
				t.Fatalf("%s: signals=%d err=%v", mode, len(tx.signals), err)
			}
			if err := tx.Rollback(); err != nil || !reflect.DeepEqual(initial, committed(t)) || scaleHead(t, f.scaleFixture) != head {
				t.Fatal("insert conflict changed committed rows", err)
			}
			return result{}
		case "budget":
			defer f.view.SetMetadataWorkLimitForTesting(f.view.MetadataWorkUsedForTesting() + (4 << 20))()
		case "peer":
			// SQLite already owns the writer turn. Apply the intervening
			// change on that connection to exercise the same comparison.
			peer := tx
			if f.dialect != "sqlite" {
				peer, err = f.db.BeginTx(t.Context(), f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Rollback()
			}
			d := data.NotificationDeliveries[r.deliveries-1]
			d.Status, d.Attempts = "sent", d.Attempts+1
			if err := writeContentRecord(t.Context(), peer, f.ws, "delivery", "", d); err != nil {
				t.Fatal(err)
			}
			if peer != tx {
				if err := peer.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.persist(ctx, domain.Bootstrap{}); !errors.Is(err, ErrConcurrentWrite) || writes != 0 || len(tx.signals) != 0 {
				t.Fatalf("stale create: writes=%d signals=%d err=%v", writes, len(tx.signals), err)
			}
			return result{}
		}
		if err := r.persist(ctx, domain.Bootstrap{}); err != nil {
			t.Fatal(err)
		}
		if mode == "scalar" {
			tx.commentCreateJournal = false
		}
		wantProbes := 0
		if mode == "scalar" || mode == "duplicate" {
			wantProbes = 2 * (r.notifications + r.deliveries)
		}
		if probes != wantProbes {
			t.Fatalf("%s: %d repeated reads", mode, probes)
		}
		wantWrites := 3 * existing
		pages := func(n, limit int) int { return (n+limit-1)/limit + (2*n+limit-1)/limit }
		wantInserts := 3 * (count - existing)
		if mode == "grouped" {
			limit := contentRecordWriteBatchSize
			if f.dialect == "sqlite" {
				limit = 90
			}
			wantWrites = pages(existing, limit)
			wantInserts = pages(count-existing, limit)
		}
		if fresh && (inserted != 3*(count-existing) || inserts != wantInserts) {
			t.Fatalf("%s: %d rows in %d inserts, want %d inserts", mode, inserted, inserts, wantInserts)
		}
		if writes != wantWrites {
			t.Fatalf("%s: %d upserts", mode, writes)
		}
		got := result{contentBytes: tx.writtenBytes}
		event := domain.DomainEvent{ID: "evt_" + f.ws, Type: r.event, AggregateID: issue, CreatedAt: at, Payload: json.RawMessage(`{"commentId":"added"}`)}
		if err := r.small.insertEvent(ctx, event, nil); err != nil {
			t.Fatal(err)
		}
		stop := errors.New("rollback after journal")
		hooks := &commitHooks{beforeCommit: func(current *sqlTx) {
			if current != tx {
				return
			}
			got.issueBatchSnapshot = state(t, tx)
			got.totalBytes = tx.writtenBytes
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT j.payload FROM domain_events d LEFT JOIN record_journal_events e ON e.event_id=d.id AND e.workspace_id=d.workspace_id JOIN record_journal j ON j.id=COALESCE(e.journal_id,`+singleJournalID(f.view, "d.id")+`) AND j.workspace_id=d.workspace_id WHERE d.id=?`, event.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &got.change); err != nil {
				t.Fatal(err)
			}
			got.change.TxID = ""
			if len(got.events) != 1 || len(got.signals) != len(data.Notifications) || len(noticeResultRows(t, tx, tx.journalToken, "SELECT record_key FROM record_journal_dirty WHERE tx_id=?")) != 0 {
				t.Fatal("missing event or signals, or dirty marks remain")
			}
			tx.writeErr = stop
		}}
		defer f.db.commitHooks.Store(f.db.commitHooks.Swap(hooks))
		if err := tx.Commit(); !errors.Is(err, stop) {
			t.Fatalf("commit: %v", err)
		}
		if !reflect.DeepEqual(initial, committed(t)) || scaleHead(t, f.scaleFixture) != head {
			t.Fatal("rolled back create changed content, versions, actors, event or journal")
		}
		return got
	}
	counts := []int{5, 50, 799}
	if fresh {
		counts = append(counts, 7) // Two active groups and five new ones.
	}
	for _, count := range counts {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			want := run(t, count, "scalar")
			modes := []string{"grouped"}
			if count == 5 {
				modes = append(modes, "budget")
				if !fresh {
					modes = append(modes, "duplicate")
				}
			}
			if f.dialect == "mysql" && count == 5 {
				modes = append(modes, "packet")
			}
			for _, mode := range modes {
				got := run(t, count, mode)
				if !reflect.DeepEqual(want, got) {
					t.Errorf("%s content=%t versions=%t journal=%t signals=%t events=%t bytes=%d/%d total=%d/%d", mode, reflect.DeepEqual(got.content, want.content), reflect.DeepEqual(got.versions, want.versions), reflect.DeepEqual(got.change, want.change), slices.Equal(got.signals, want.signals), reflect.DeepEqual(got.events, want.events), got.contentBytes, want.contentBytes, got.totalBytes, want.totalBytes)
				}
			}
		})
	}
	if fresh {
		for _, mode := range []string{"repeated", "occupied"} {
			t.Run(mode, func(t *testing.T) { run(t, 5, mode) })
		}
		return
	}
	t.Run("peer", func(t *testing.T) { run(t, 50, "peer") })
}
