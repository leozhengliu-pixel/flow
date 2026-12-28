package main

import (
	"context"
	"flag"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func seedMailPreparation(t *testing.T, f referenceFixture, deliveries, issues int, padding string) {
	t.Helper()
	key, user := f.data.Workspace.URLKey, f.viewer.ID
	at := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, err := f.db.Exec("DELETE FROM workspace_content_records WHERE workspace_key=? AND kind IN ('notification','delivery')", key); err != nil {
		t.Fatal(err)
	}
	insert := scaleInserter{t: t, db: f.db, columns: 9, prefix: "INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,owner_id,parent_id,status)"}
	for i := range deliveries {
		n := domain.Notification{ID: fmt.Sprintf("notice-%04d", i) + padding, Type: "assignment", RecipientID: user, IssueID: referenceIssue(i % issues), Actor: domain.User{ID: f.data.Viewer.ID, Name: "Author"}, CreatedAt: at, UpdatedAt: at}
		d := domain.NotificationDelivery{ID: fmt.Sprintf("mail-%04d", i), NotificationID: n.ID, RecipientID: user, Channel: "email", Status: "digest", CreatedAt: at, UpdatedAt: at}
		insert.add(key, "notification", "", n.ID, at.Format(time.RFC3339Nano), mustJSON(t, n), user, "", "unread")
		insert.add(key, "delivery", "", d.ID, at.Format(time.RFC3339Nano), mustJSON(t, d), user, n.ID, d.Status)
	}
	insert.flush()
	ctx := workspaceFixtureContext(t.Context())
	if report, err := f.repository.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("mail fixture not ready: %v", err)
	}
	if err := f.repository.RefreshInstalledMetadataSource(ctx, key); err != nil {
		t.Fatal(err)
	}
	if f.db.driver == "postgres" {
		if _, err := f.db.Exec("ANALYZE workspace_content_records, issue_records, record_versions, record_journal_dirty"); err != nil {
			t.Fatal(err)
		}
	}
}

func mailSQLGroup(q string) string {
	switch {
	case strings.HasPrefix(q, "INSERT INTO workspace_content_records("):
		return "delivery-write"
	case strings.Contains(q, "kind='delivery' AND resource_id='' AND id=?"):
		if strings.HasPrefix(q, "SELECT data ") {
			return "delivery-data"
		}
		return "delivery-length"
	case strings.HasPrefix(q, "SELECT data,record_version FROM workspace_content_records"):
		return "delivery-version"
	case strings.Contains(q, "next_attempt_at<=?"):
		return "due"
	}
	suffix := "-display"
	if strings.Contains(q, "LENGTH(") {
		suffix = "-length"
	}
	switch {
	case strings.Contains(q, "kind='notification'") && strings.Contains(q, "actor"):
		return "notification" + suffix
	case strings.Contains(q, " FROM issue_records WHERE ") && strings.Contains(q, "identifier") && strings.Contains(q, "COALESCE("):
		return "issue" + suffix
	}
	return "other"
}

// On these fixtures every selected display key has exactly one row. Count
// the keys in each query and verify the returned IDs and order independently.
func observeMailPreparation(t *testing.T, ctx context.Context, elapsed func(telemetry.Stage) time.Duration, n, issues, noticePages int) (context.Context, func(time.Duration)) {
	t.Helper()
	var tx atomic.Int64
	var mu sync.Mutex
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	counts, rows := map[string]int{}, map[string]int{}
	driver := map[string]time.Duration{}
	group, last := "other", time.Duration(0)
	split := func() {
		next := elapsed(telemetry.SQL)
		driver[group] += next - last
		last = next
	}
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		split()
		group = mailSQLGroup(q)
		counts[group]++
		if strings.HasPrefix(group, "delivery-") {
			rows[group]++
		}
		if strings.HasPrefix(group, "notification-") || strings.HasPrefix(group, "issue-") {
			keys, bytes := 0, 0
			for _, arg := range args {
				if id, ok := arg.(string); ok && (strings.HasPrefix(id, "notice-") || strings.HasPrefix(id, "reference-")) {
					keys++
					bytes += len(id)
				}
			}
			if keys == 0 || keys > 100 || bytes > 16<<10 || !strings.Contains(q, "FROM workspace_states") {
				t.Errorf("%s keys=%d bytes=%d, expected an owner-scoped page", group, keys, bytes)
			}
			rows[group] += keys
		}
	})
	return ctx, func(wall time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		split()
		if noticePages == 0 {
			wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
			begin, commit := elapsed(telemetry.SQLBegin), elapsed(telemetry.Commit)
			t.Logf("due=%d issues=%d tx=%d statements=%v rows=%v driverSQL=%v begin=%s commit=%s admissionWait=%s remainderIncludingScan=%s observedWall=%s", n, issues, tx.Load(), counts, rows, driver, begin, commit, wait, wall-last-wait-begin-commit, wall)
		} else {
			t.Logf("due=%d issues=%d tx=%d statements=%v rows=%v", n, issues, tx.Load(), counts, rows)
		}
		if counts["due"] != 1 || tx.Load() == 0 {
			t.Error("missing due query or read transactions")
		}
		for kind, size := range map[string]int{"notification": n, "issue": issues} {
			for _, suffix := range []string{"-length", "-display"} {
				name := kind + suffix
				want := noticePages
				if kind == "issue" {
					want = (issues + 99) / 100
				}
				if rows[name] != size || counts[name] == 0 || noticePages > 0 && counts[name] != want {
					t.Errorf("%s: %d queries, %d rows for %d keys", name, counts[name], rows[name], size)
				}
			}
		}
		if noticePages == 0 {
			for _, name := range []string{"delivery-length", "delivery-data", "delivery-version", "delivery-write"} {
				if counts[name] != 2*n {
					t.Errorf("%s: got %d, want %d claims and finishes", name, counts[name], 2*n)
				}
			}
		}
	}
}

// Run with -run '^TestMailPreparationCost$' on either implementation.
// The observed round is separate from the seven timed scheduler rounds.
func TestMailPreparationCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		t.Skip("requires an exact selection")
	}
	useProductionAggregateLookups(t)
	f := seedReferenceLists(t, 20_000, 2_500, 800)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	mailer, sink := newSinkMailer(t)
	s := &server{store: f.repository, mailer: mailer}
	for _, n := range []int{10, 1000} {
		for _, issues := range []int{1, n} {
			var walls, locks, sqlLocks []time.Duration
			for sample := range 8 {
				seedMailPreparation(t, f, n, issues, "")
				ctx := rec.BeginRequest(t.Context(), telemetry.Unmatched, "POST")
				stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
				elapsed := func(stage telemetry.Stage) time.Duration {
					return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
				}
				ctx, _ = store.StartMutationTrace(ctx, time.Now())
				trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
				var report func(time.Duration)
				if sample == 0 {
					ctx, report = observeMailPreparation(t, ctx, elapsed, n, issues, 0)
				}
				start := time.Now()
				s.dispatchNotificationDigests(ctx, f.data.Workspace.URLKey, start.UTC())
				wall := time.Since(start)
				rec.EndRequest(ctx, 200, false, 0)
				if report != nil {
					report(wall)
				} else {
					walls = append(walls, wall)
					locks = append(locks, time.Duration(trace.FieldByName("lockHeld").Int()))
					sqlLocks = append(sqlLocks, elapsed(telemetry.SQLWriteLockHold))
				}
				mail := sink.take()
				if len(mail) != 1 || mailSubject(t, mail[0]) != fmt.Sprintf("Flow: %d notifications", n) || strings.Count(mail[0].text, " assigned the issue to you") != n {
					t.Fatalf("expected a single digest with %d items, got %d messages", n, len(mail))
				}
				var sent int
				if err := f.db.QueryRow("SELECT count(*) FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND status='delivered'", f.data.Workspace.URLKey).Scan(&sent); err != nil || sent != n {
					t.Fatalf("delivered %d of %d: %v", sent, n, err)
				}
			}
			slices.Sort(walls)
			slices.Sort(locks)
			slices.Sort(sqlLocks)
			t.Logf("%s 20000 issues 2500 projects 800 members due=%d distinct=%d n=7 request p50=%s workspace lock held p50=%s instrumented SQL lock held p50=%s", f.db.driver, n, issues, walls[3], locks[3], sqlLocks[3])
		}
	}
}

func TestMailPreparationStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f := seedReferenceLists(t, 1000, 2, 4)
	for _, size := range []struct{ n, issues, pages, padding int }{
		{1, 1, 1, 0}, {10, 1, 1, 0}, {10, 10, 1, 0}, {1000, 1, 10, 0}, {1000, 1000, 10, 0},
		// 100 keys of 180 bytes must split before the row limit.
		{100, 1, 2, 169},
	} {
		n, issues := size.n, size.issues
		padding := strings.Repeat("x", size.padding)
		seedMailPreparation(t, f, n, issues, padding)
		ctx, report := observeMailPreparation(t, t.Context(), func(telemetry.Stage) time.Duration { return 0 }, n, issues, size.pages)
		selection := store.NotificationDeliverySelection{Statuses: []string{"digest"}, Channel: "email", ScheduleMail: true}
		start := time.Now()
		read, err := f.repository.BeginNotificationDeliveryContextRead(ctx, f.data.Workspace.URLKey, selection, start.UTC())
		if err != nil {
			t.Fatal(err)
		}
		report(time.Since(start))
		data := &read.Data
		if len(data.NotificationDeliveries) != n || len(data.Notifications) != n || len(data.Issues) != issues || len(read.Unread) != 0 {
			t.Fatalf("got %d deliveries, %d notifications, %d issues, %d unread", len(data.NotificationDeliveries), len(data.Notifications), len(data.Issues), len(read.Unread))
		}
		for i, d := range data.NotificationDeliveries {
			notice, issue := data.Notifications[i], data.Issues[i%issues]
			if d.ID != fmt.Sprintf("mail-%04d", i) || d.NotificationID != fmt.Sprintf("notice-%04d", i)+padding || notice.ID != d.NotificationID || notice.IssueID != referenceIssue(i%issues) || issue.ID != notice.IssueID || issue.Title != issue.ID {
				t.Fatalf("wrong rendering inputs at delivery %d", i)
			}
		}
		read.Close()
	}
}
