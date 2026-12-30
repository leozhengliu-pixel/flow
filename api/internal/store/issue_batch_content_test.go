package store

import (
	"context"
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

type issueBatchSnapshot struct {
	issues, content, actors, cycles, versions, events [][]string
	signals                                           []notificationSignal
	change                                            CommittedChange
}

// Roll back both arms so every row starts at the same version. The journal
// transaction ID is generated independently of the mutation.
func issueBatchSnapshotFor(t *testing.T, f scaleFixture, data domain.Bootstrap, grouped bool) issueBatchSnapshot {
	t.Helper()
	key := f.data.Workspace.URLKey
	ctx := context.WithValue(t.Context(), legacyContentWriteBudgetKey{}, f.SQLiteStore)
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.batchIssueJournal = grouped
	if grouped {
		_, err = f.writeIssueRecordBatch(ctx, tx, key, data.Issues, data, nil)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		for _, issue := range data.Issues {
			if err := f.writeIssueRecord(ctx, tx, key, issue, data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := syncContentRecords(ctx, tx, key, "activity", data.Activities, data); err != nil {
		t.Fatal(err)
	}
	tx.beginIssueInbox()
	if err := tx.writeIssueInbox(ctx, key, data); err != nil {
		t.Fatal(err)
	}
	journalScalePut(t, tx, key, "projects", "batch-project", domain.Project{ID: "batch-project", Name: "Assignment"})
	event := domainEventRow{ID: "evt_" + key, WorkspaceKey: key, WorkspaceID: f.data.Workspace.ID, Type: "issue.batch_updated", AggregateID: "issue_batch_test",
		CreatedAt: data.Issues[0].UpdatedAt.Format(time.RFC3339Nano)}
	ids := make([]string, len(data.Issues))
	for i, issue := range data.Issues {
		ids[i] = issue.ID
	}
	event.Payload, err = json.Marshal(domain.BatchIssueUpdateInput{IssueIDs: ids, Update: domain.IssueUpdateInput{AssigneeID: &data.Viewer.ID}})
	if err != nil {
		t.Fatal(err)
	}
	result := issueContentSnapshot(t, ctx, f, tx, event)
	if len(result.events) != 1 || len(result.signals) != len(data.Notifications) || len(result.cycles) != 2 || len(noticeResultRows(t, tx, tx.journalToken, "SELECT record_key FROM record_journal_dirty WHERE tx_id=?")) != 0 {
		t.Fatalf("events=%d signals=%d links=%d or dirty records left", len(result.events), len(result.signals), len(result.cycles))
	}
	return result
}

func issueContentSnapshot(t *testing.T, ctx context.Context, f scaleFixture, tx *sqlTx, event domainEventRow) issueBatchSnapshot {
	t.Helper()
	key := f.data.Workspace.URLKey
	if _, err := insertDomainEvent(ctx, tx, event); err != nil {
		t.Fatal(err)
	}
	if err := tx.flushRecordJournal(); err != nil {
		t.Fatal(err)
	}
	result := issueBatchSnapshot{
		issues:   noticeResultRows(t, tx, key, "SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id"),
		content:  noticeResultRows(t, tx, key, "SELECT kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id"),
		actors:   noticeResultRows(t, tx, key, "SELECT issue_id,user_id,last_at FROM issue_actor_records WHERE workspace_key=? ORDER BY issue_id,user_id"),
		cycles:   noticeResultRows(t, tx, key, "SELECT issue_id,activity_id,cycle_id FROM issue_activity_cycles WHERE workspace_key=? ORDER BY issue_id,activity_id,cycle_id"),
		versions: noticeResultRows(t, tx, key, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"),
		events:   noticeResultRows(t, tx, event.ID, "SELECT event_type,aggregate_id,payload,COALESCE(previous_values,''),created_at FROM domain_events WHERE id=?"),
		signals:  slices.Clone(tx.signals),
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT j.payload FROM domain_events d LEFT JOIN record_journal_events e ON e.event_id=d.id AND e.workspace_id=d.workspace_id JOIN record_journal j ON j.id=COALESCE(e.journal_id,`+singleJournalID(f.SQLiteStore, "d.id")+`) AND j.workspace_id=d.workspace_id WHERE d.id=?`, event.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &result.change); err != nil {
		t.Fatal(err)
	}
	result.change.TxID = ""
	return result
}

func TestIssueBatchContentDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	oldCycle, newCycle := "old", "new"
	issues := make([]domain.Issue, 100)
	for i := range issues {
		issues[i] = domain.Issue{ID: fmt.Sprintf("batch-%03d", i), Identifier: fmt.Sprintf("%s-%d", f.data.Teams[0].Key, i+1), Number: i + 1,
			Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer, Title: "Assign", Version: 1, CreatedAt: at, UpdatedAt: at}
	}
	issues[0].CycleID = &oldCycle
	if err := f.ImportIssues(t.Context(), f.data.Workspace.URLKey, issues); err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Hour)
	for _, count := range []int{1, 10, 100} {
		for _, notify := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/notify=%t", count, notify), func(t *testing.T) {
				data := f.data
				data.Issues = slices.Clone(issues[:count])
				data.Activities = map[string][]domain.ActivityEvent{}
				data.Notifications, data.NotificationDeliveries = nil, nil
				for i, issue := range slices.Backward(data.Issues) {
					issue.Assignee, issue.Version, issue.UpdatedAt = &data.Viewer, 2, at
					activity := domain.ActivityEvent{ID: "edit-" + issue.ID, Actor: data.Viewer, Type: "issue.updated", CreatedAt: at}
					if i == 0 {
						issue.CycleID = &newCycle
						activity.Metadata = map[string]string{"cycleBefore": oldCycle, "cycle": newCycle}
					}
					data.Issues[i] = issue
					data.Activities[issue.ID] = []domain.ActivityEvent{activity}
					if !notify {
						continue
					}
					n := domain.Notification{ID: "notice-" + issue.ID, IssueID: issue.ID, RecipientID: data.Viewer.ID, OccurrenceCount: 1, Type: "assignment", CreatedAt: at, UpdatedAt: at}
					data.Notifications = append(data.Notifications, n)
					for _, channel := range []string{"email", "desktop"} {
						data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: n.ID + "-" + channel, NotificationID: n.ID, RecipientID: n.RecipientID, Channel: channel, Status: "pending", CreatedAt: at, UpdatedAt: at})
					}
				}
				want, got := issueBatchSnapshotFor(t, f, data, false), issueBatchSnapshotFor(t, f, data, true)
				if !reflect.DeepEqual(want, got) {
					t.Fatalf("equal to scalar writes: issues=%t content=%t actors=%t cycles=%t versions=%t events=%t journal=%t signals=%t",
						reflect.DeepEqual(want.issues, got.issues), reflect.DeepEqual(want.content, got.content), reflect.DeepEqual(want.actors, got.actors), reflect.DeepEqual(want.cycles, got.cycles),
						reflect.DeepEqual(want.versions, got.versions), reflect.DeepEqual(want.events, got.events), reflect.DeepEqual(want.change, got.change), slices.Equal(want.signals, got.signals))
				}
			})
		}
	}
}

func TestIssueBatchNotificationRetry(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	at := time.Now().UTC()
	n := domain.Notification{ID: "notice", IssueID: "issue", RecipientID: f.data.Viewer.ID, Type: "assignment", CreatedAt: at, UpdatedAt: at}
	d := domain.NotificationDelivery{ID: "delivery", NotificationID: n.ID, RecipientID: n.RecipientID, Channel: "desktop", Status: "pending", CreatedAt: at, UpdatedAt: at}
	var published []notificationSignal
	sink := func(signals []notificationSignal) { published = append(published, signals...) }
	defer f.db.notified.Store(f.db.notified.Swap(&sink))
	calls := 0
	err := mutationAttempts(t.Context(), fullMutationAttempts, func(ctx context.Context) error {
		calls++
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		tx.batchIssueJournal = true
		tx.beginIssueInbox()
		data := domain.Bootstrap{Notifications: []domain.Notification{n}, NotificationDeliveries: []domain.NotificationDelivery{d}}
		if calls == 2 {
			if len(published) != 0 || len(noticeResultRows(t, tx, key, "SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind='delivery'")) != 0 {
				t.Fatal("first attempt published or left a delivery")
			}
			if f.dialect != "sqlite" {
				var raw []byte
				if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", key, n.IssueID, n.ID).Scan(&raw); err != nil {
					return err
				}
				tx.recordInboxRow("notification", n.IssueID, n.ID, raw)
				if err := json.Unmarshal(raw, &data.Notifications[0]); err != nil || data.Notifications[0].ReadAt == nil {
					t.Fatal("missing peer read")
				}
				if err := tx.issueInbox.fingerprintLoaded(data); err != nil {
					return err
				}
			}
		}
		observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if calls != 1 || !strings.HasPrefix(q, contentRecordUpsertPrefix) || args[1] != "notification" {
				return
			}
			// SQLite has one writer. Inject the same collision on its connection.
			peer := tx
			if f.dialect != "sqlite" {
				peer, err = f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Rollback()
			}
			other := n
			other.ReadAt = &at
			if err := writeContentRecord(ctx, peer, key, "notification", n.IssueID, other); err != nil {
				t.Fatal(err)
			}
			if peer != tx {
				if err := peer.Commit(); err != nil {
					t.Fatal(err)
				}
			}
		})
		err = tx.writeIssueInbox(context.WithValue(observed, legacyContentWriteBudgetKey{}, f.SQLiteStore), key, data)
		if calls == 1 && !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("expected retry, got %v", err)
		}
		if err != nil {
			return err
		}
		return tx.Commit()
	}, nil)
	if err != nil || calls != 2 {
		t.Fatalf("attempts=%d err=%v", calls, err)
	}
	wantSignals := 0
	if f.dialect == "sqlite" {
		wantSignals = 1
	}
	var rows int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind IN ('notification','delivery')", key).Scan(&rows); err != nil || rows != 2 || len(published) != wantSignals {
		t.Fatalf("rows=%d signals=%d err=%v", rows, len(published), err)
	}
}

// The same notification ID can occur under different issues. Mix removals,
// existing rows and inserts, including a value larger than a whole page.
func TestIssueBatchInboxPages(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	at := time.Now().UTC()
	compare := func(grouped bool) ([][]string, []notificationSignal) {
		tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		tx.beginIssueInbox()
		var data domain.Bootstrap
		var seed []contentRecordRow
		for i := range 12 {
			n := domain.Notification{IssueID: fmt.Sprintf("issue-%02d", i), ID: "shared", RecipientID: f.data.Viewer.ID, CreatedAt: at, UpdatedAt: at, OccurrenceCount: 1}
			row, err := contentRecordRowFor(ws, "notification", n.IssueID, n)
			if err != nil {
				t.Fatal(err)
			}
			seed = append(seed, row)
			tx.recordInboxRow(row.kind, row.resource, row.id, row.raw)
			data.Notifications = append(data.Notifications, n)
		}
		if err := writeContentRecordRows(t.Context(), tx, seed); err != nil {
			t.Fatal(err)
		}
		if err := tx.issueInbox.fingerprintLoaded(data); err != nil {
			t.Fatal(err)
		}
		data.Notifications = data.Notifications[4:]
		for i := range data.Notifications {
			data.Notifications[i].OccurrenceCount++
		}
		for i := range 203 {
			n := domain.Notification{IssueID: fmt.Sprintf("other-%03d", i), ID: fmt.Sprintf("new-%03d", i), RecipientID: f.data.Viewer.ID, CreatedAt: at, UpdatedAt: at}
			switch i {
			case 0, 1:
				n.Text = strings.Repeat("a", 550<<10)
			case 2:
				n.Text = strings.Repeat("b", 1<<20)
			}
			data.Notifications = append(data.Notifications, n)
		}
		slices.Reverse(data.Notifications)
		var written []string
		var locks, deletes, updates int
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			switch {
			case strings.HasPrefix(q, "SELECT id,data,record_version"):
				if grouped && tx.dialect != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE") {
					t.Fatal("expected locking read")
				}
				locks++
			case strings.HasPrefix(q, "DELETE FROM workspace_content_records"):
				if strings.Contains(q, "FOR UPDATE") {
					t.Fatal("unexpected locking delete")
				}
				deletes++
			case strings.HasPrefix(q, contentRecordUpsertPrefix):
				if strings.Contains(q, "ON CONFLICT") {
					updates++
				}
				size := len(q)
				for _, arg := range args {
					switch v := arg.(type) {
					case []byte:
						size += len(v)
					case string:
						size += len(v)
					}
				}
				if len(args) > 2000 || tx.dialect == "sqlite" && len(args) > 999 || size > 1<<20 && len(args) > 10 {
					t.Fatalf("binds=%d bytes=%d", len(args), size)
				}
				for i := 0; i < len(args); i += 10 {
					written = append(written, args[i+2].(string)+"/"+args[i+3].(string))
				}
			}
		})
		tx.batchIssueJournal = grouped
		used := f.MetadataWorkUsedForTesting()
		if err := tx.writeIssueInbox(context.WithValue(ctx, legacyContentWriteBudgetKey{}, f.SQLiteStore), ws, data); err != nil {
			t.Fatal(err)
		}
		if used != f.MetadataWorkUsedForTesting() || !slices.IsSorted(written) || len(written) != 211 || len(tx.signals) != 211 {
			t.Fatal("unexpected page ownership, write order or signals")
		}
		if grouped && (locks > 3 || deletes != 1 || updates != 1) {
			t.Fatalf("locks=%d deletes=%d updates=%d", locks, deletes, updates)
		}
		return noticeResultRows(t, tx, ws, "SELECT resource_id,id,data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' ORDER BY resource_id,id"), tx.signals
	}
	before, oldSignals := compare(false)
	after, newSignals := compare(true)
	if !reflect.DeepEqual(before, after) || !slices.Equal(oldSignals, newSignals) {
		t.Fatal("inbox rows or signals differ")
	}
}

func TestIssueBatchInboxBudget(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	ctx := withIssueRecordWriteAdmission(t.Context(), f.SQLiteStore)
	ctx = context.WithValue(ctx, legacyContentWriteBudgetKey{}, f.SQLiteStore)
	used := f.MetadataWorkUsedForTesting()
	// The lock reader holds 64 KiB. Leave 5,600 KiB for the page and row encoding.
	defer f.SetMetadataWorkLimitForTesting(used + (64+5600)<<10)()
	at := time.Now().UTC()
	data := domain.Bootstrap{}
	for _, id := range []string{"first", "second"} {
		data.Notifications = append(data.Notifications, domain.Notification{ID: id, IssueID: "issue", RecipientID: f.data.Viewer.ID, CreatedAt: at, UpdatedAt: at})
	}
	write := func(grouped bool) [][]string {
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		tx.beginIssueInbox()
		tx.batchIssueJournal = grouped
		if err := tx.writeIssueInbox(ctx, ws, data); err != nil {
			t.Fatalf("grouped=%v: %v", grouped, err)
		}
		if f.MetadataWorkUsedForTesting() != used || len(tx.signals) != 2 {
			t.Fatal("unexpected retained work or notification signals")
		}
		return noticeResultRows(t, tx, ws, "SELECT id,data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' ORDER BY id")
	}
	if want, got := write(false), write(true); len(want) != 2 || !reflect.DeepEqual(want, got) {
		t.Fatal("expected both notifications to match single writes")
	}
}

func TestIssueBatchInboxBudgetDemand(t *testing.T) {
	f, view, first, second := issueBatchTargetFixture(t)
	ws, priority := f.data.Workspace.URLKey, 2
	input := domain.BatchIssueUpdateInput{IssueIDs: []string{first.ID, second.ID}, Update: domain.IssueUpdateInput{Priority: &priority}}
	ctx, write := WithInteractiveWrite(scaleResourceOutputContext(t), time.Time{}, view)
	ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, input.IssueIDs...), input.Update)

	// Other work leaves 5,600 KiB at the inbox lock. The page fits, then
	// the first row needs more than the remaining 80 KiB.
	budget := view.metadataResidency.work
	var demand *metadataWorkDemand
	observe := func(ctx context.Context, bytes int, refused bool) {
		if WriteAdmissionFrom(ctx) == write && refused && bytes >= 128<<10 && budget.limit-budget.used == 80<<10 {
			demand = metadataWorkDemandFrom(ctx)
		}
	}
	budget.mu.Lock()
	budget.observeAdmission = &observe
	budget.mu.Unlock()
	defer func() {
		budget.mu.Lock()
		budget.observeAdmission = nil
		budget.mu.Unlock()
	}()
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	callbacks, inserts := 0, 0
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if len(args) < 2 || args[1] != "notification" {
			return
		}
		switch {
		case strings.HasPrefix(q, "SELECT id,data,record_version") && release == nil:
			var err error
			release, err = view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting() - (5600 << 10))
			if err != nil {
				t.Fatal(err)
			}
		case strings.HasPrefix(q, contentRecordUpsertPrefix):
			inserts++
			if release != nil {
				release()
				release = nil
			}
		}
	})
	err := view.MutateWorkspace(ctx, ws, "issue.batch_updated", "batch-budget", input, func(data *domain.Bootstrap) error {
		callbacks++
		at := time.Now().UTC()
		for i := range data.Issues {
			issue := &data.Issues[i]
			issue.Priority, issue.UpdatedAt = priority, at
			issue.Version++
			data.Notifications = append(data.Notifications, domain.Notification{ID: "notice-" + issue.ID, IssueID: issue.ID, RecipientID: f.data.Viewer.ID, CreatedAt: at, UpdatedAt: at})
		}
		return nil
	})
	if err != nil || callbacks != 1 || inserts != 2 || demand == nil {
		t.Fatalf("callbacks=%d inserts=%d demand=%t err=%v", callbacks, inserts, demand != nil, err)
	}
	demand.mu.Lock()
	need, readNeed := demand.need, demand.readNeed
	demand.mu.Unlock()
	stage, cause := write.Refusal()
	_, waits := write.WorkWait()
	if need != 0 || readNeed != 0 || cause != "" || waits != 0 {
		t.Fatalf("need=%d readNeed=%d refusal=%s/%s waits=%d", need, readNeed, stage, cause, waits)
	}
}

func TestIssueBatchInboxLockBorders(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.beginIssueInbox()
	tx.batchIssueJournal = true
	at := time.Now().UTC()
	notice := func(resource, id string) domain.Notification {
		return domain.Notification{IssueID: resource, ID: id, RecipientID: f.data.Viewer.ID, CreatedAt: at, UpdatedAt: at, OccurrenceCount: 1}
	}
	data := domain.Bootstrap{Notifications: []domain.Notification{notice("b", "Z"), notice("b", "a")}}
	var seed []contentRecordRow
	for _, n := range data.Notifications {
		row, err := contentRecordRowFor(ws, "notification", n.IssueID, n)
		if err != nil {
			t.Fatal(err)
		}
		seed = append(seed, row)
		tx.recordInboxRow(row.kind, row.resource, row.id, row.raw)
	}
	if err := writeContentRecordRows(t.Context(), tx, seed); err != nil {
		t.Fatal(err)
	}
	if err := tx.issueInbox.fingerprintLoaded(data); err != nil {
		t.Fatal(err)
	}
	// Updating Z and removing a must use the same ordered lock query.
	data.Notifications = data.Notifications[:1]
	data.Notifications[0].OccurrenceCount++
	for i := range recordFenceBatch + 1 {
		id := fmt.Sprintf("id-%03d", i)
		if i < recordFenceBatch-1 {
			data.Notifications = append(data.Notifications, notice("a", id))
		}
		data.Notifications = append(data.Notifications, notice("c", id))
	}
	var pages []string
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT id,data,record_version") {
			if strings.Contains(q, "record_version,resource_id") || !strings.Contains(q, "ORDER BY id") {
				t.Fatalf("unexpected lock query %s", q)
			}
			pages = append(pages, fmt.Sprintf("%s/%d", args[2], len(args)-3))
		}
	})
	if err := tx.writeIssueInbox(context.WithValue(ctx, legacyContentWriteBudgetKey{}, f.SQLiteStore), ws, data); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pages, []string{"a/199", "b/2", "c/200", "c/1"}) {
		t.Fatalf("lock pages %v", pages)
	}
	rows := noticeResultRows(t, tx, ws, "SELECT id,data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id='b'")
	var got domain.Notification
	if len(rows) != 1 || rows[0][0] != "Z" || json.Unmarshal([]byte(rows[0][1]), &got) != nil || got.OccurrenceCount != 2 {
		t.Fatal("expected only the updated notification")
	}
}

func TestIssueBatchInboxLockBudget(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0]
	at := time.Now().UTC().Add(-time.Hour)
	priority := 2
	input := domain.BatchIssueUpdateInput{Update: domain.IssueUpdateInput{Priority: &priority}}
	issues := make([]domain.Issue, 100)
	var seed []contentRecordRow
	for i := range issues {
		id := fmt.Sprintf("issue-%03d", i)
		input.IssueIDs = append(input.IssueIDs, id)
		issues[i] = domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Number: i + 1, Version: 1,
			Title: "Update", Team: team, State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
		for j := range 2 {
			n := domain.Notification{ID: fmt.Sprintf("notice-%s-%d", id, j), IssueID: id, RecipientID: f.data.Viewer.ID,
				OccurrenceCount: 1, CreatedAt: at, UpdatedAt: at, Text: "x"}
			raw, err := marshalMetadataJSON(n)
			if err != nil || len(raw) > 1024 {
				t.Fatalf("notification bytes=%d err=%v", len(raw), err)
			}
			n.Text += strings.Repeat("x", 1024-len(raw))
			row, err := contentRecordRowFor(ws, "notification", id, n)
			if err != nil || len(row.raw) != 1024 {
				t.Fatalf("stored bytes=%d err=%v", len(row.raw), err)
			}
			seed = append(seed, row)
		}
	}
	if err := f.ImportIssues(t.Context(), ws, issues); err != nil {
		t.Fatal(err)
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	for rows := range slices.Chunk(seed, 90) {
		if err := writeContentRecordRows(t.Context(), tx, rows); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := scaleIssuePersistenceView(t, f, true, false)
	ctx, write := WithInteractiveWrite(scaleResourceOutputContext(t), time.Time{}, view)
	ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, input.IssueIDs...), input.Update)
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	var resources []string
	var callbacks, groups, updates int
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if len(args) < 2 || args[1] != "notification" {
			return
		}
		switch {
		case strings.HasPrefix(q, "SELECT id,data,record_version,resource_id"):
			groups++
			if groups != 1 || len(args) != 402 {
				t.Fatalf("lock groups=%d binds=%d", groups, len(args))
			}
			// Of the 768 KiB available to the reader, 64 KiB is already held.
			var err error
			release, err = view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting() - (768-64)<<10)
			if err != nil {
				t.Fatal(err)
			}
		case strings.HasPrefix(q, "SELECT id,data,record_version"):
			if len(args) != 5 || view.MetadataWorkLimitForTesting()-view.MetadataWorkUsedForTesting() != (768-64)<<10 {
				t.Fatal("expected two keys with the previous lock reader released")
			}
			resources = append(resources, args[2].(string))
		case strings.HasPrefix(q, contentRecordUpsertPrefix):
			updates += len(args) / 10
			if updates == len(seed) && release != nil {
				release()
				release = nil
			}
		}
	})
	err := view.MutateWorkspace(ctx, ws, "issue.batch_updated", "batch-lock-budget", input, func(data *domain.Bootstrap) error {
		callbacks++
		if len(data.Issues) != 100 || len(data.Notifications) != 200 {
			return fmt.Errorf("issues=%d notifications=%d", len(data.Issues), len(data.Notifications))
		}
		for i := range data.Issues {
			data.Issues[i].Priority = priority
			data.Issues[i].Version++
		}
		for i := range data.Notifications {
			data.Notifications[i].OccurrenceCount++
		}
		return nil
	})
	stage, cause := write.Refusal()
	_, waits := write.WorkWait()
	if err != nil || callbacks != 1 || groups != 1 || !slices.Equal(resources, input.IssueIDs) || updates != 200 || cause != "" || waits != 0 {
		t.Fatalf("callbacks=%d groups=%d resources=%v updates=%d refusal=%s/%s waits=%d err=%v", callbacks, groups, resources, updates, stage, cause, waits, err)
	}
}

func TestIssueBatchInboxPartialPage(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	at := time.Now().UTC()
	var data domain.Bootstrap
	for _, id := range []string{"a", "b", "c", "d"} {
		n := domain.Notification{ID: id, IssueID: "issue", RecipientID: f.data.Viewer.ID, CreatedAt: at, UpdatedAt: at}
		if id == "c" {
			n.Text = strings.Repeat("x", 64<<10)
		}
		data.Notifications = append(data.Notifications, n)
	}
	run := func(tight bool) ([][]string, []notificationSignal) {
		used := f.MetadataWorkUsedForTesting()
		want := []int{4}
		if tight {
			// Leave 256 KiB after the reader and page. Only the third row needs more.
			defer f.SetMetadataWorkLimitForTesting(used + (64+5520+256)<<10)()
			want = []int{2, 1, 1}
		}
		tx := beginFenceTx(t, f.SQLiteStore)
		defer tx.Rollback()
		tx.beginIssueInbox()
		tx.batchIssueJournal = true
		ctx := withIssueRecordWriteAdmission(t.Context(), f.SQLiteStore)
		ctx = context.WithValue(ctx, legacyContentWriteBudgetKey{}, f.SQLiteStore)
		var writes []int
		ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) && args[1] == "notification" {
				writes = append(writes, len(args)/10)
			}
		})
		if err := tx.writeIssueInbox(ctx, ws, data); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(writes, want) || f.MetadataWorkUsedForTesting() != used || len(tx.signals) != 4 {
			t.Fatalf("writes=%v want=%v signals=%d retained=%d", writes, want, len(tx.signals), f.MetadataWorkUsedForTesting()-used)
		}
		return noticeResultRows(t, tx, ws, "SELECT id,data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' ORDER BY id"), tx.signals
	}
	want, signals := run(false)
	got, flushed := run(true)
	if len(want) != 4 || !reflect.DeepEqual(got, want) || !slices.Equal(flushed, signals) {
		t.Fatal("partial page changed stored notifications or signals")
	}
}
