package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Attempt the peer's edit while the comparison locks are held. Retry the
// same edit after rollback to check the key and the peer connection.
func statusInboxPeer(t *testing.T, f issueRowsFixture) func(string, string, string) error {
	t.Helper()
	ctx := t.Context()
	db := f.other.db.DB
	if f.edit.dialect == "sqlite" {
		var seq int
		var name, path string
		if err := db.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &path); err != nil || path == "" {
			t.Fatal("missing database path", err)
		}
		other, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { other.Close() })
		db = other
	}
	return func(kind, resource, id string) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		const where = " WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?"
		args := []any{f.workspace, kind, resource, id}
		if f.edit.dialect != "sqlite" {
			var found int
			if err := tx.QueryRowContext(ctx, rewriteSQL("SELECT 1 FROM workspace_content_records"+where+" FOR UPDATE NOWAIT", f.edit.dialect), args...).Scan(&found); err != nil {
				return deleteLockError(err)
			}
		}
		result, err := tx.ExecContext(ctx, rewriteSQL("UPDATE workspace_content_records SET record_version=record_version+1"+where, f.edit.dialect), args...)
		if sqliteBusy(err) {
			return ErrConcurrentWrite
		}
		if err == nil && rowsAffected(result) != 1 {
			return sql.ErrNoRows
		}
		return err
	}
}

func TestIssueStatusInboxDifferential(t *testing.T) {
	checkIssueStatusInbox(t, 5, false)
}

func TestIssueStatusInboxBudget(t *testing.T) {
	checkIssueStatusInbox(t, 50, true)
}

func checkIssueStatusInbox(t *testing.T, count int, pressure bool) {
	t.Helper()
	useProductionAggregateLookups(t)
	f := issueRows(t, true, count)
	peer := statusInboxPeer(t, f)
	at := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	const selectContent = "SELECT kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id"
	const selectVersions = "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"
	eventID := "evt_" + f.workspace
	snapshot := func(tx *sqlTx) issueBatchSnapshot {
		return issueBatchSnapshot{
			content:  noticeResultRows(t, tx, f.workspace, selectContent),
			versions: noticeResultRows(t, tx, f.workspace, selectVersions),
			events:   noticeResultRows(t, tx, eventID, "SELECT event_type,aggregate_id,payload,created_at FROM domain_events WHERE id=?"),
			signals:  slices.Clone(tx.signals),
		}
	}
	committed := func() issueBatchSnapshot {
		tx := beginFenceTx(t, f.edit)
		defer tx.Rollback()
		return snapshot(tx)
	}
	initial := committed()
	run := func(mode string) (issueBatchSnapshot, int) {
		t.Helper()
		ctx, plan := WithPostCommitPlan(withIssueRecordWriteAdmission(f.context(t), f.edit), "issue.updated")
		if pressure {
			ctx = withCriticalAdmission(ctx)
		}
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
		if err != nil || len(b.notifications) != count || len(b.deliveries) != 2*count {
			t.Fatal("missing inbox rows", err)
		}
		ns, ds := slices.Clone(b.notifications), slices.Clone(b.deliveries)
		slices.SortFunc(ns, func(a, b domain.Notification) int { return strings.Compare(a.ID, b.ID) })
		slices.SortFunc(ds, func(a, b domain.NotificationDelivery) int { return strings.Compare(a.ID, b.ID) })
		for i := range ns {
			ns[i].OccurrenceCount++
			ns[i].UpdatedAt = at
		}
		for i := range ds {
			RequeueIssueDelivery(&ds[i], "pending", at)
		}
		// A read before the lock starts a new occurrence. The comparison
		// returns the current row, including its storage version.
		plan.RecordIssueOccurrence(ns[0], freshOccurrence(ns[0]))
		stamp := at.Add(-time.Second).Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET data="+f.edit.jsonPatchExpression("readAt")+" WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", stamp, stamp, f.workspace, f.issue.ID, ns[0].ID); err != nil {
			t.Fatal(err)
		}
		n := domain.Notification{ID: "fresh", IssueID: f.issue.ID, RecipientID: f.viewer.ID, OccurrenceCount: 1, CreatedAt: at, UpdatedAt: at}
		ns = append(ns, n)
		ds = append(ds, domain.NotificationDelivery{ID: "fresh_delivery", NotificationID: n.ID, RecipientID: f.viewer.ID, Status: "pending", Channel: "chat", CreatedAt: at, UpdatedAt: at})
		if mode != "scalar" {
			b.owner = &ResourceRead{store: f.edit}
			defer b.owner.Close()
		}
		release := func() {}
		defer func() { release() }()
		if pressure && mode != "late" {
			// Both caches fit (864 + 464 KiB), leaving only 64 KiB for
			// the next encoding. Keep the competing work through the writes.
			held, err := f.edit.HoldMetadataWorkForTesting(f.edit.MetadataWorkLimitForTesting() - f.edit.MetadataWorkUsedForTesting() - (1392 << 10))
			if err != nil {
				t.Fatal(err)
			}
			release = held
		}
		beforeLocks := f.edit.MetadataWorkUsedForTesting()
		restore := func() {}
		if mode == "budget" {
			restore = f.edit.SetMetadataWorkLimitForTesting(f.edit.MetadataWorkUsedForTesting() + 1)
		}
		ns, ds, err = b.lockChanged(ctx, tx, f.workspace, ns, ds)
		restore()
		if err != nil || len(ns) != count+1 || len(ds) != 2*count+1 || ns[0].OccurrenceCount != 1 || !ns[0].CreatedAt.Equal(at) {
			t.Fatal("status merge", err)
		}
		if pressure && mode != "scalar" && (len(b.notices) != count || len(b.channels) != 2*count || f.edit.MetadataWorkUsedForTesting()-beforeLocks != 1328<<10) {
			t.Fatal("expected both inbox caches to be admitted")
		}
		if mode == "locked" {
			for _, key := range [][3]string{{"notification", f.issue.ID, ns[0].ID}, {"delivery", "", ds[0].ID}} {
				if err := peer(key[0], key[1], key[2]); !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("peer %s: %v", key[0], err)
				}
			}
		}
		reads, writes := 0, 0
		writeCtx := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) && (args[1] == "notification" || args[1] == "delivery") {
				writes++
				if mode == "late" && writes == 1 {
					// The first row has its full allowance. Leave 64 KiB
					// after its temporary allocations are released.
					release = f.edit.SetMetadataWorkLimitForTesting(beforeLocks + (1392 << 10))
				}
			}
			if strings.HasSuffix(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") {
				reads++
			}
		})
		if err := b.writeChanged(writeCtx, tx, f.workspace, ns, ds); err != nil {
			t.Fatal(err)
		}
		if pressure && (f.edit.MetadataWorkUsedForTesting() != beforeLocks || len(b.notices)+len(b.channels) != 0) {
			t.Fatal("status write retained inbox work")
		}
		release()
		release = func() {}
		want := 6*count + 2 // Two reads per existing row, one per new row.
		if mode == "locked" && !pressure {
			want = 2
		}
		if mode == "late" {
			want -= 2
		}
		if reads != want || writes != len(ns)+len(ds) {
			t.Fatalf("%s reads=%d want %d, writes=%d want %d", mode, reads, want, writes, len(ns)+len(ds))
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: eventID, WorkspaceKey: f.workspace, WorkspaceID: workspaceID, AggregateID: f.issue.ID, Type: "issue.updated", Payload: json.RawMessage(`{"stateId":"next"}`), CreatedAt: at.Format(time.RFC3339Nano)}); err != nil {
			t.Fatal(err)
		}
		var got issueBatchSnapshot
		stop := errors.New("rollback after status journal")
		hooks := &commitHooks{beforeCommit: func(current *sqlTx) {
			if current != tx {
				return
			}
			got = snapshot(tx)
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT j.payload FROM domain_events d LEFT JOIN record_journal_events e ON e.event_id=d.id AND e.workspace_id=d.workspace_id JOIN record_journal j ON j.id=COALESCE(e.journal_id,`+singleJournalID(f.edit, "d.id")+`) AND j.workspace_id=d.workspace_id WHERE d.id=?`, eventID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &got.change); err != nil {
				t.Fatal(err)
			}
			got.change.TxID = ""
			tx.writeErr = stop
		}}
		defer f.edit.db.commitHooks.Store(f.edit.db.commitHooks.Swap(hooks))
		if err := tx.Commit(); !errors.Is(err, stop) || len(got.events) != 1 || len(got.signals) != count+1 || !reflect.DeepEqual(initial, committed()) {
			t.Fatal("status rollback", err)
		}
		return got, tx.writtenBytes
	}
	start := f.edit.MetadataWorkUsedForTesting()
	want, bill := run("scalar")
	modes := []string{"locked", "budget"}
	if pressure {
		modes = []string{"locked", "late"}
	}
	for _, mode := range modes {
		got, charged := run(mode)
		if !reflect.DeepEqual(want, got) || charged != bill {
			t.Fatalf("%s content=%t versions=%t signals=%t events=%t journal=%t bytes=%d/%d", mode, reflect.DeepEqual(want.content, got.content), reflect.DeepEqual(want.versions, got.versions), slices.Equal(want.signals, got.signals), reflect.DeepEqual(want.events, got.events), reflect.DeepEqual(want.change, got.change), charged, bill)
		}
	}
	if pressure && f.edit.MetadataWorkUsedForTesting() != start {
		t.Fatal("status write leaked work after rollback")
	}
	if err := peer("notification", f.issue.ID, f.notice(0)); err != nil {
		t.Fatal(err)
	}
	if err := peer("delivery", "", f.delivery(0, "chat")); err != nil {
		t.Fatal(err)
	}
}

func TestIssueStatusInboxStoredVersion(t *testing.T) {
	f := issueRows(t, true, 1)
	ctx := withIssueRecordWriteAdmission(f.context(t), f.edit)
	for _, mode := range []string{"current", "legacy", "repeat", "resource"} {
		t.Run(mode, func(t *testing.T) {
			tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			version := 1
			if mode == "legacy" {
				version = 0
			}
			const where = " WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?"
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET record_version=?"+where, version, f.workspace, f.issue.ID, f.notice(0)); err != nil {
				t.Fatal(err)
			}
			b, err := loadIssueInbox(ctx, tx, f.workspace, f.issue.ID)
			if err != nil || len(b.notifications) != 1 {
				t.Fatal("missing group", err)
			}
			b.owner = &ResourceRead{store: f.edit}
			defer b.owner.Close()
			n := b.notifications[0]
			// A change in memory that encodes to the same stored bytes.
			n.GroupKey += "\x00"
			next := []domain.Notification{n}
			wantReads, wantWrites := 0, 1-version
			switch mode {
			case "repeat":
				first := n
				first.OccurrenceCount++
				next = []domain.Notification{first, n}
				wantReads, wantWrites = 2, 2
			case "resource":
				next[0].IssueID = "different"
				wantReads, wantWrites = 1, 1
			}
			ns, ds, err := b.lockChanged(ctx, tx, f.workspace, next, b.deliveries)
			if err != nil || len(ns) != len(next) {
				t.Fatal("comparison", err)
			}
			reads, writes := 0, 0
			writeCtx := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.HasSuffix(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") {
					reads++
				}
				if strings.HasPrefix(q, contentRecordUpsertPrefix) && args[1] == "notification" {
					writes++
				}
			})
			if err := b.writeChanged(writeCtx, tx, f.workspace, ns, ds); err != nil {
				t.Fatal(err)
			}
			var stored int
			var raw []byte
			if err := tx.QueryRowContext(ctx, "SELECT data,record_version FROM workspace_content_records"+where, f.workspace, next[len(next)-1].IssueID, n.ID).Scan(&raw, &stored); err != nil {
				t.Fatal(err)
			}
			var got domain.Notification
			if err := json.Unmarshal(raw, &got); err != nil || got.OccurrenceCount != n.OccurrenceCount || stored != 1 || reads != wantReads || writes != wantWrites {
				t.Fatalf("version=%d reads=%d writes=%d occurrences=%d: %v", stored, reads, writes, got.OccurrenceCount, err)
			}
		})
	}
}
