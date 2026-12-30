package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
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

// Capture probes upserts and locks existing keys. Plain inserts need only
// the readback and journal writes.
func observeStatusInbox(t *testing.T, ctx context.Context, repo *SQLiteStore, observe func(string, []any), newIDs ...string) (context.Context, func()) {
	t.Helper()
	if repo.RecordJournalCapture() != RecordJournalCaptureApplication {
		return WithSQLStatementArgsObserverForTesting(ctx, observe), func() {}
	}
	columns := strings.Join(captureTables["workspace_content_records"].columns("t"), ",")
	prefix := "SELECT " + columns + " FROM workspace_content_records t WHERE (t.workspace_key,t.kind,t.resource_id,t.id) IN ("
	var before, after, writes []string
	pages, statements, expected := 0, 0, 0
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		observe(q, args)
		if len(after) > 0 {
			if q != after[0] {
				t.Errorf("inbox page %d unexpected capture statement with %d remaining", pages, len(after))
			}
			after = after[1:]
			statements++
			return
		}
		// The version and dirty-key writes carry no observer arguments.
		// Check for repeats before moving on to another writer's SQL.
		if slices.Contains(writes, q) {
			t.Errorf("inbox page %d repeated capture write", pages)
			statements++
			return
		}
		writes = nil
		if len(args) < 4 || args[1] != "notification" && args[1] != "delivery" {
			return
		}
		if strings.HasPrefix(q, prefix) {
			before = append(before, q)
			statements++
			return
		}
		if !strings.HasPrefix(q, contentRecordUpsertPrefix) {
			return
		}
		pages++
		rows := len(args) / 10
		tuples := func(tuple string) string { return strings.TrimSuffix(strings.Repeat(tuple+",", rows), ",") }
		read := prefix + tuples("(?,?,?,?)") + ")"
		locked := read + " FOR UPDATE"
		want := []string{read, locked}
		if slices.Contains(newIDs, args[3].(string)) {
			want = want[:1]
			if q == contentRecordUpsertPrefix+contentRecordTuple {
				want = nil
			}
		}
		if !slices.Equal(before, want) {
			t.Errorf("inbox page %d (%d rows) capture pre-reads=%d want %d with matching keys", pages, rows, len(before), len(want))
		}
		before = before[:0]
		after = []string{
			locked,
			"INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES " + tuples("(?,?,?,1,?)") + " ON DUPLICATE KEY UPDATE version=version+1,deleted=VALUES(deleted)",
			"INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES " + tuples("(?,?,?,?,?)") + " ON DUPLICATE KEY UPDATE source=VALUES(source)",
		}
		writes = after[1:]
		expected += len(want) + len(after)
	})
	return ctx, func() {
		t.Helper()
		if len(before)+len(after) != 0 || statements != expected {
			t.Errorf("inbox capture statements=%d want %d for %d pages", statements, expected, pages)
		}
	}
}

func statusInboxCaptureModes(t *testing.T, check func(*testing.T)) {
	t.Helper()
	t.Run("default", check)
	if cfg := journalScaleDatabaseConfig(t); cfg.Driver == "mysql" {
		t.Run("application", func(t *testing.T) {
			repo := openApplicationFixture(t, cfg)
			defer repo.Close()
			check(t)
		})
	}
}

func TestIssueStatusInboxDifferential(t *testing.T) {
	statusInboxCaptureModes(t, func(t *testing.T) { checkIssueStatusInbox(t, 5, false) })
}

func TestIssueStatusInboxBudget(t *testing.T) {
	checkIssueStatusInbox(t, 50, true)
}

func TestIssueStatusInboxPages(t *testing.T) {
	checkIssueStatusInbox(t, contentRecordWriteBatchSize+1, false)
}

func checkIssueStatusInbox(t *testing.T, count int, pressure bool) {
	t.Helper()
	useProductionAggregateLookups(t)
	f := issueRows(t, true, count)
	t.Logf("driver=%s capture=%s", f.edit.dialect, f.edit.RecordJournalCapture())
	limit := contentRecordWriteBatchSize
	if f.edit.dialect == "sqlite" {
		limit = 90
	}
	for _, channel := range []string{"chat", "email"} {
		if err := f.other.MutateNotificationDelivery(t.Context(), f.workspace, f.delivery(0, channel), func(d *domain.NotificationDelivery) error {
			d.Attempts = 3
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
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
	type result struct {
		issueBatchSnapshot
		journal                  string
		contentBytes, totalBytes int
	}
	// Zero keeps the mixed update/insert case. Positive sizes start with
	// existing rows, each kind reaching the same page boundary.
	run := func(mode string, n, bill int) result {
		t.Helper()
		scalar := mode == "scalar" || mode == "alias-scalar"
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
		if n > 0 {
			ns = ns[:n]
			if !pressure {
				ds = ds[:n]
			}
		}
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
		var newIDs []string
		if n == 0 {
			n := domain.Notification{ID: "fresh", IssueID: f.issue.ID, RecipientID: f.viewer.ID, OccurrenceCount: 1, CreatedAt: at, UpdatedAt: at}
			ns = append(ns, n)
			ds = append(ds, domain.NotificationDelivery{ID: "fresh_delivery", NotificationID: n.ID, RecipientID: f.viewer.ID, Status: "pending", Channel: "chat", CreatedAt: at, UpdatedAt: at})
			newIDs = []string{n.ID, ds[len(ds)-1].ID}
		} else {
			ns[1].ReadAt = &at // A changed row that must not signal.
		}
		wantNotices, wantDeliveries := len(ns), len(ds)
		if !scalar {
			b.owner = &ResourceRead{store: f.edit}
			defer b.owner.Close()
		}
		release := func() {}
		defer func() { release() }()
		if pressure && mode != "late" && mode != "prefix" {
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
		if err != nil || len(ns) != wantNotices || len(ds) != wantDeliveries || ns[0].OccurrenceCount != 1 || !ns[0].CreatedAt.Equal(at) {
			t.Fatal("status merge", err)
		}
		if pressure && !scalar && (len(b.notices) != count || len(b.channels) != 2*count || f.edit.MetadataWorkUsedForTesting()-beforeLocks != 1328<<10) {
			t.Fatal("expected both inbox caches to be admitted")
		}
		alias := mode == "alias" || mode == "alias-scalar"
		if alias {
			// Keep the full comparison cache, then spell the next row's
			// key differently after two pending rows. The database decides
			// whether the two spellings identify the same stored row.
			ns[2].ID = strings.ToUpper(ns[3].ID)
			ns[2].OccurrenceCount++
			var found int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?", f.workspace, f.issue.ID, ns[2].ID).Scan(&found); err != nil {
				t.Fatal(err)
			}
			if found == 0 {
				newIDs = []string{ns[2].ID}
			}
		}
		if mode == "locked" {
			for _, key := range [][3]string{{"notification", f.issue.ID, ns[0].ID}, {"delivery", "", ds[0].ID}} {
				if err := peer(key[0], key[1], key[2]); !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("peer %s: %v", key[0], err)
				}
			}
		}
		if mode == "declined" {
			release = f.edit.SetMetadataWorkLimitForTesting(f.edit.MetadataWorkUsedForTesting() + 4<<20)
		}
		if mode == "packet" {
			tx.importPacket = 1024
		}
		if mode == "prefix" {
			// Take the room during the third encoding. Even after flushing
			// two pending rows, the comparison caches must yield as well.
			budget := f.edit.metadataResidency.work
			budget.mu.Lock()
			prior, original := budget.observeAdmission, budget.limit
			observe := func(ctx context.Context, _ int, _ bool) {
				if page, _ := ctx.Value(issueContentPageKey{}).(*issueContentBatch); page != nil && len(page.rows) == 2 {
					budget.limit = beforeLocks + (1392 << 10)
				}
			}
			budget.observeAdmission = &observe
			budget.mu.Unlock()
			release = func() {
				budget.mu.Lock()
				budget.observeAdmission, budget.limit = prior, original
				budget.mu.Unlock()
			}
		}
		reads, writes, tuples := 0, 0, 0
		writeCtx, checkCapture := observeStatusInbox(t, ctx, f.edit, func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) && (args[1] == "notification" || args[1] == "delivery") {
				writes++
				for i := 0; i < len(args); i += 10 {
					kind, id := "notification", ""
					if tuples < len(ns) {
						id = ns[tuples].ID
					} else {
						kind, id = "delivery", ds[tuples-len(ns)].ID
					}
					if args[i+1] != kind || args[i+3] != id || args[i+1] != args[1] {
						t.Fatalf("unexpected tuple %d: %v %v", tuples, args[i+1], args[i+3])
					}
					if !scalar && slices.Contains(newIDs, id) {
						if q != contentRecordUpsertPrefix+contentRecordTuple {
							t.Errorf("expected single insert for new %s %s", kind, id)
						}
					} else if !strings.HasSuffix(q, contentRecordUpsertSuffix) {
						t.Errorf("expected upsert for %s %s", kind, id)
					}
					tuples++
				}
				if mode == "late" && writes == 1 {
					// The first row has its full allowance. Leave 64 KiB
					// after its temporary allocations are released.
					release = f.edit.SetMetadataWorkLimitForTesting(beforeLocks + (1392 << 10))
				}
			}
			if strings.HasSuffix(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") {
				if mode == "alias" && reads == 0 && (writes != 1 || tuples != 2 || args[len(args)-1] != ns[2].ID) {
					t.Fatal("expected a two-row page before the alias lookup")
				}
				reads++
			}
		}, newIDs...)
		defer checkCapture()
		// Match the exact single-row allowance through the last write.
		// Restore the fixture budget before SQLite selects its journal path.
		originalLimit := tx.maxTransactionBytes
		if bill > 0 {
			tx.maxTransactionBytes = bill
		}
		if scalar {
			// Keep the reference independent of issueInbox.writeChanged.
			for _, item := range ns {
				if err := writeContentRecord(writeCtx, tx, f.workspace, "notification", item.IssueID, item); err != nil {
					t.Fatal(err)
				}
			}
			for _, item := range ds {
				if err := writeContentRecord(writeCtx, tx, f.workspace, "delivery", "", item); err != nil {
					t.Fatal(err)
				}
			}
		} else if mode == "short" {
			err := b.writeChanged(writeCtx, tx, f.workspace, ns, ds)
			if !errors.Is(err, ErrTransactionWriteBudget) || writes != 1 || tuples != len(ns) || reads != 0 {
				t.Fatalf("delivery page budget: writes=%d tuples=%d reads=%d err=%v", writes, tuples, reads, err)
			}
			if err := tx.Rollback(); err != nil || !reflect.DeepEqual(initial, committed()) || f.edit.MetadataWorkUsedForTesting() != beforeLocks {
				t.Fatal("failed flush left rows or work", err)
			}
			return result{}
		} else if err := b.writeChanged(writeCtx, tx, f.workspace, ns, ds); err != nil {
			t.Fatal(err)
		}
		got := result{contentBytes: tx.writtenBytes}
		tx.maxTransactionBytes = originalLimit
		if f.edit.MetadataWorkUsedForTesting() != beforeLocks || len(b.notices)+len(b.channels) != 0 {
			t.Fatal("status write retained inbox work")
		}
		release()
		release = func() {}
		wantWrites, wantReads, signals := len(ns)+len(ds), 2*(len(ns)+len(ds)), len(ns)
		if n == 0 {
			wantReads -= 2 // One read per new row.
			if mode == "locked" && !pressure {
				wantReads = 2
			}
			if mode == "late" {
				wantReads -= 2
			}
		} else {
			signals--
			switch mode {
			case "alias", "alias-scalar":
				if !scalar {
					// One prefix page, three point writes, one delivery page.
					wantReads, wantWrites = 6, 5
				}
				if len(newIDs) != 0 {
					wantReads-- // Only the length probe for the new spelling.
				} else {
					signals-- // The following write lowers the same row's count.
				}
			case "grouped":
				wantReads, wantWrites = 0, 2*((n+limit-1)/limit)
			case "packet", "declined":
				wantReads = 0
			case "prefix":
				wantReads -= 4
				wantWrites--
			}
		}
		if reads != wantReads || writes != wantWrites || tuples != len(ns)+len(ds) {
			t.Fatalf("%s n=%d reads=%d/%d writes=%d/%d tuples=%d", mode, n, reads, wantReads, writes, wantWrites, tuples)
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: eventID, WorkspaceKey: f.workspace, WorkspaceID: workspaceID, AggregateID: f.issue.ID, Type: "issue.updated", Payload: json.RawMessage(`{"stateId":"next"}`), CreatedAt: at.Format(time.RFC3339Nano)}); err != nil {
			t.Fatal(err)
		}
		stop := errors.New("rollback after status journal")
		hooks := &commitHooks{beforeCommit: func(current *sqlTx) {
			if current != tx {
				return
			}
			got.issueBatchSnapshot = snapshot(tx)
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT j.payload FROM domain_events d LEFT JOIN record_journal_events e ON e.event_id=d.id AND e.workspace_id=d.workspace_id JOIN record_journal j ON j.id=COALESCE(e.journal_id,`+singleJournalID(f.edit, "d.id")+`) AND j.workspace_id=d.workspace_id WHERE d.id=?`, eventID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &got.change); err != nil {
				t.Fatal(err)
			}
			got.journal = strings.Replace(string(raw), got.change.TxID, "", 1)
			got.change.TxID = ""
			tx.writeErr = stop
		}}
		defer f.edit.db.commitHooks.Store(f.edit.db.commitHooks.Swap(hooks))
		if err := tx.Commit(); !errors.Is(err, stop) || len(got.events) != 1 || len(got.signals) != signals || !reflect.DeepEqual(initial, committed()) {
			t.Fatal("status rollback", err)
		}
		got.totalBytes = tx.writtenBytes
		return got
	}
	start := f.edit.MetadataWorkUsedForTesting()
	compare := func(n int, modes ...string) {
		t.Helper()
		reference := run("scalar", n, 0)
		if n == 5 {
			run("short", n, reference.contentBytes-1)
		}
		for _, mode := range modes {
			want := reference
			if mode == "alias" {
				want = run("alias-scalar", n, 0)
			}
			got := run(mode, n, want.contentBytes)
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("%s n=%d content=%t versions=%t signals=%t events=%t journal=%t bytes=%d/%d total=%d/%d", mode, n, reflect.DeepEqual(want.content, got.content), reflect.DeepEqual(want.versions, got.versions), slices.Equal(want.signals, got.signals), reflect.DeepEqual(want.events, got.events), want.journal == got.journal, got.contentBytes, want.contentBytes, got.totalBytes, want.totalBytes)
			}
		}
	}
	switch {
	case pressure:
		compare(0, "locked", "late")
		compare(count, "prefix")
	case count > limit:
		compare(limit, "grouped")
		compare(limit+1, "grouped")
	default:
		compare(0, "locked", "budget")
		modes := []string{"grouped", "declined", "alias"}
		if f.edit.dialect == "mysql" {
			modes = append(modes, "packet")
		}
		compare(count, modes...)
	}
	if f.edit.MetadataWorkUsedForTesting() != start {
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
	f := issueRows(t, true, 3)
	ctx := withIssueRecordWriteAdmission(f.context(t), f.edit)
	for _, mode := range []string{"current", "legacy", "repeat", "resource", "page-current", "page-legacy", "page-resource"} {
		t.Run(mode, func(t *testing.T) {
			tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			version := 1
			if strings.HasSuffix(mode, "legacy") {
				version = 0
			}
			const where = " WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?"
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET record_version=?"+where, version, f.workspace, f.issue.ID, f.notice(0)); err != nil {
				t.Fatal(err)
			}
			b, err := loadIssueInbox(ctx, tx, f.workspace, f.issue.ID)
			if err != nil || len(b.notifications) != 3 {
				t.Fatal("missing group", err)
			}
			b.owner = &ResourceRead{store: f.edit}
			defer b.owner.Close()
			slices.SortFunc(b.notifications, func(a, b domain.Notification) int { return strings.Compare(a.ID, b.ID) })
			n := b.notifications[0]
			// A change in memory that encodes to the same stored bytes.
			n.GroupKey += "\x00"
			next := []domain.Notification{n}
			wantReads, wantRows := 0, 1-version
			switch mode {
			case "repeat":
				first := n
				first.OccurrenceCount++
				next = []domain.Notification{first, n}
				wantReads, wantRows = 2, 2
			case "resource":
				next[0].IssueID = "different"
				wantReads, wantRows = 1, 1
			}
			wantWrites := wantRows
			if strings.HasPrefix(mode, "page-") {
				first, second := b.notifications[1], b.notifications[2]
				first.OccurrenceCount++
				second.OccurrenceCount++
				next = []domain.Notification{first, second, n}
				wantRows, wantWrites = 2+wantRows, 1
				if mode == "page-resource" {
					next[2].IssueID = "different"
					wantReads, wantRows, wantWrites = 1, 3, 2
				}
			}
			ns, ds, err := b.lockChanged(ctx, tx, f.workspace, next, b.deliveries)
			if err != nil || len(ns) != len(next) {
				t.Fatal("comparison", err)
			}
			reads, writes, tuples := 0, 0, 0
			var newIDs []string
			if strings.HasSuffix(mode, "resource") {
				newIDs = []string{n.ID}
			}
			writeCtx, checkCapture := observeStatusInbox(t, ctx, f.edit, func(q string, args []any) {
				if strings.HasSuffix(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") {
					reads++
				}
				if strings.HasPrefix(q, contentRecordUpsertPrefix) && args[1] == "notification" {
					writes++
					tuples += len(args) / 10
				}
			}, newIDs...)
			defer checkCapture()
			if err := b.writeChanged(writeCtx, tx, f.workspace, ns, ds); err != nil {
				t.Fatal(err)
			}
			var stored int
			var raw []byte
			if err := tx.QueryRowContext(ctx, "SELECT data,record_version FROM workspace_content_records"+where, f.workspace, next[len(next)-1].IssueID, n.ID).Scan(&raw, &stored); err != nil {
				t.Fatal(err)
			}
			var got domain.Notification
			if err := json.Unmarshal(raw, &got); err != nil || got.OccurrenceCount != n.OccurrenceCount || stored != 1 || reads != wantReads || writes != wantWrites || tuples != wantRows {
				t.Fatalf("version=%d reads=%d writes=%d tuples=%d occurrences=%d: %v", stored, reads, writes, tuples, got.OccurrenceCount, err)
			}
		})
	}
}

// Measure a single stored change on the writer itself. Application capture
// can run while the database still has its journal triggers.
func statusInboxVersionStep(t *testing.T, f issueRowFixture, n domain.Notification) int {
	t.Helper()
	tx := beginFenceTx(t, f.view)
	defer tx.Rollback()
	key, err := json.Marshal([]string{n.IssueID, n.ID})
	if err != nil {
		t.Fatal(err)
	}
	version := func() int {
		t.Helper()
		var v int
		if err := tx.QueryRowContext(t.Context(), "SELECT version FROM record_versions WHERE workspace_key=? AND field='notifications' AND record_key=? AND deleted=0", f.workspace, string(key)).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := version()
	n.OccurrenceCount++
	if err := writeContentRecord(t.Context(), tx, f.workspace, "notification", n.IssueID, n); err != nil {
		t.Fatal(err)
	}
	step := version() - before
	if step <= 0 {
		t.Fatalf("single notification version advanced by %d", step)
	}
	t.Logf("driver=%s capture=%s single-row delta=%d", f.view.dialect, f.view.RecordJournalCapture(), step)
	return step
}

// A bad delivery after a full page rolls the entire edit back. A missing
// COMMIT reply leaves exactly one edit in SQL and publishes no signals.
func TestIssueStatusInboxCommit(t *testing.T) {
	statusInboxCaptureModes(t, checkIssueStatusInboxCommit)
}

func checkIssueStatusInboxCommit(t *testing.T) {
	t.Helper()
	useProductionAggregateLookups(t)
	f := newIssueRowFixture(t)
	limit := contentRecordWriteBatchSize
	if f.view.dialect == "sqlite" {
		limit = 90
	}
	at := time.Now().UTC().Truncate(time.Second)
	seed := beginFenceTx(t, f.view)
	n := domain.Notification{ID: "status-group", IssueID: f.issue.ID, RecipientID: f.issue.Creator.ID, CreatedAt: at, UpdatedAt: at}
	if err := writeContentRecord(t.Context(), seed, f.workspace, "notification", f.issue.ID, n); err != nil {
		t.Fatal(err)
	}
	var rows []contentRecordRow
	for i := range limit + 5 {
		d := domain.NotificationDelivery{ID: fmt.Sprintf("status-chat-%03d", i), NotificationID: n.ID, RecipientID: n.RecipientID,
			Channel: "chat", Attempts: 3, Status: "failed", CreatedAt: at, UpdatedAt: at}
		row, err := contentRecordRowFor(f.workspace, "delivery", "", d)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	for part := range slices.Chunk(rows, limit) {
		if err := writeContentRecordRows(t.Context(), seed, part); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	step := statusInboxVersionStep(t, f, n)
	snapshot := func() issueBatchSnapshot {
		tx := beginFenceTx(t, f.view)
		defer tx.Rollback()
		return issueBatchSnapshot{
			issues:   noticeResultRows(t, tx, f.workspace, "SELECT id,data FROM issue_records WHERE workspace_key=? ORDER BY id"),
			content:  noticeResultRows(t, tx, f.workspace, "SELECT kind,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id"),
			versions: noticeResultRows(t, tx, f.workspace, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"),
			events:   noticeResultRows(t, tx, f.issue.ID, "SELECT id FROM domain_events WHERE aggregate_id=? AND event_type='issue.updated' ORDER BY id"),
		}
	}
	initial, head := snapshot(), scaleHead(t, f.scaleFixture)
	var published []notificationSignal
	sink := func(signals []notificationSignal) { published = append(published, signals...) }
	defer f.view.db.notified.Store(f.view.db.notified.Swap(&sink))
	occurrences := map[string]int{}
	run := func(bad bool) error {
		calls := 0
		var pages []int
		ctx, checkCapture := observeStatusInbox(t, f.ctx, f.view, func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) && (args[1] == "notification" || args[1] == "delivery") {
				pages = append(pages, len(args)/10)
			}
		})
		defer checkCapture()
		_, err := f.update(ctx, domain.IssueUpdateInput{StateID: &f.state.ID}, func(data *domain.Bootstrap, issue *domain.Issue) error {
			calls++
			issue.State = f.state
			for i := range data.Notifications {
				data.Notifications[i].OccurrenceCount++
				occurrences[data.Notifications[i].ID] = data.Notifications[i].OccurrenceCount
			}
			for i := range data.NotificationDeliveries {
				RequeueIssueDelivery(&data.NotificationDeliveries[i], "pending", at.Add(time.Minute))
			}
			if bad {
				data.NotificationDeliveries[limit+2].UpdatedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
			}
			return nil
		})
		want := []int{2, limit}
		if !bad {
			want = append(want, 5)
		}
		if calls != 1 || !slices.Equal(pages, want) || len(published) != 0 {
			t.Fatalf("calls=%d pages=%v signals=%d err=%v", calls, pages, len(published), err)
		}
		return err
	}
	used := f.view.MetadataWorkUsedForTesting()
	if err := run(true); err == nil || MayHaveCommitted(err) || !reflect.DeepEqual(initial, snapshot()) || scaleHead(t, f.scaleFixture) != head || f.view.MetadataWorkUsedForTesting() != used {
		t.Fatal("partial delivery page did not roll back cleanly", err)
	}
	answers := 0
	restore := f.view.SetObservedCommitAnswerForTesting(func() error {
		answers++
		return driver.ErrBadConn
	})
	defer restore()
	err := run(false)
	restore()
	if !errors.Is(err, ErrCommitOutcomeUnknown) || !errors.Is(err, errIssueUpdateUncertain) || answers != 1 || !f.view.WorkspaceUnpublished(f.workspace) {
		t.Fatalf("commit answers=%d err=%v", answers, err)
	}
	after := snapshot()
	versions := map[RecordKey]int{}
	for _, row := range initial.versions {
		if row[0] == "notifications" || row[0] == "notificationDeliveries" {
			versions[RecordKey{row[0], row[1]}], err = strconv.Atoi(row[2])
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	advanced := 0
	for _, row := range after.versions {
		if v, ok := versions[RecordKey{row[0], row[1]}]; ok && row[2] != strconv.Itoa(v) {
			if row[2] != strconv.Itoa(v+step) || row[3] != "0" {
				t.Fatalf("version %s moved from %d to %s, deleted=%s, want a live row with delta %d", row[1], v, row[2], row[3], step)
			}
			advanced++
		}
	}
	if advanced != limit+7 {
		t.Fatalf("%d inbox versions advanced", advanced)
	}
	if len(after.events) != len(initial.events)+1 {
		t.Fatal("expected one status event")
	}
	tx := beginFenceTx(t, f.view)
	defer tx.Rollback()
	b, err := loadIssueInbox(t.Context(), tx, f.workspace, f.issue.ID)
	if err != nil || len(b.notifications) != 2 || len(b.deliveries) != limit+5 {
		t.Fatal("committed inbox", err)
	}
	for _, item := range b.notifications {
		if item.OccurrenceCount != occurrences[item.ID] {
			t.Fatalf("occurrences=%d", item.OccurrenceCount)
		}
	}
	for _, d := range b.deliveries {
		if d.Status != "pending" || d.Attempts != 3 {
			t.Fatalf("status=%s attempts=%d", d.Status, d.Attempts)
		}
	}
}
