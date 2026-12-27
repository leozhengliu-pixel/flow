package store

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"modernc.org/sqlite"
)

// TestInboxPageCost compares the first page and global count for each inbox.
// Timings include scanning, decoding, ordering and source checks.
// Both calls include actor refresh. Seed the sparse case after the dense runs.
func TestInboxPageCost(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		badgeSQLiteVisits()
	}
	f := openJournalScaleDatabase(t, config)
	issues := issueSearchProjectionIssues(f.data, 101)
	hidden := &issues[100]
	hidden.Team.ID = "closed-team"
	hidden.State.TeamID = hidden.Team.ID
	if err := f.ImportIssues(t.Context(), f.data.Workspace.URLKey, issues); err != nil {
		t.Fatal(err)
	}
	issues = issues[:100]
	seed := func(items []domain.Notification, deliveries ...domain.NotificationDelivery) NotificationQuery {
		q := seedBadgeInbox(t, f, issues[0].Team.ID, items, deliveries...)
		q.Limit = 50
		q.Judge = func(_ context.Context, sources []domain.Notification) (map[string]bool, error) {
			if len(sources) > 0 {
				t.Fatalf("expected issue-backed rows, got %d sources", len(sources))
			}
			return nil, nil
		}
		return q
	}
	small := seed(badgeNotifications(f, issues, "small", 150, 50))
	largeItems := badgeNotifications(f, issues, "large", 4950, 50)
	oldest := largeItems[0]
	large := seed(largeItems, domain.NotificationDelivery{
		ID: "pending-desktop", NotificationID: oldest.ID, RecipientID: oldest.RecipientID,
		Channel: "desktop", Status: "pending", CreatedAt: oldest.CreatedAt,
	})
	later := time.Now().UTC().Add(24 * time.Hour)
	mixed := func(entries int) NotificationQuery {
		items := badgeNotifications(f, issues, fmt.Sprintf("mixed-%d", entries), entries-50, 50)
		for i := range items {
			n := &items[i]
			switch i % 10 {
			case 0, 5:
				n.ArchivedAt = &n.CreatedAt
			case 8:
				n.SnoozedUntil = &later
			case 1, 4, 7:
				n.IssueID = ""
				if i%2 == 0 {
					n.Type, n.SourceType, n.SourceID = "documentNewComment", "document", "inbox-doc"
				} else {
					n.Type, n.SourceType, n.SourceID = "projectUpdate", "project", "inbox-project"
					n.ProjectID = n.SourceID
				}
				n.GroupKey = n.SourceID + ":comments"
			}
		}
		q := seed(items)
		q.Judge = func(_ context.Context, sources []domain.Notification) (map[string]bool, error) {
			// Five groups of ten unread, then the first 61 accepted rows.
			if len(sources) != 15+26 {
				t.Fatalf("mixed source budget: got %d, want 41", len(sources))
			}
			for _, n := range sources {
				if n.IssueID != "" || !(n.SourceType == "project" && n.SourceID == "inbox-project" || n.SourceType == "document" && n.SourceID == "inbox-doc") {
					t.Fatalf("unexpected source: %s", n.ID)
				}
			}
			return nil, nil
		}
		return q
	}
	smallMixed, largeMixed := mixed(200), mixed(5000)

	// All keys tie on date, including across fully rejected batches and
	// the page boundary. IDs from 258 on belong to a closed issue.
	items := badgeNotifications(f, issues, "tied", 206, 795)
	for i := range items {
		n := &items[i]
		n.CreatedAt, n.UpdatedAt = items[0].CreatedAt, items[0].CreatedAt
		if i >= 258 {
			n.IssueID, n.SourceID, n.GroupKey = hidden.ID, hidden.ID, hidden.ID+":comments"
		}
	}
	items[257].SnoozedUntil, items[256].ArchivedAt = &later, &items[0].CreatedAt
	tied := seed(items)
	analyze := "ANALYZE workspace_content_records"
	if f.dialect == "mysql" {
		analyze = "ANALYZE TABLE workspace_content_records"
	}
	if _, err := f.db.ExecContext(t.Context(), analyze); err != nil {
		t.Fatal(err)
	}

	// The owner sample includes closed issues. Both partial windows
	// still need the original query after checking issue visibility.
	partial := tied
	partial.Cursor = NotificationCursor(items[333])
	if got := compareInboxPage(t, f, partial, len(items), 1, 1); !got.HasMore {
		t.Fatal("missing cursor after sparse window")
	}
	partial.Cursor = NotificationCursor(items[332])
	if got := compareInboxPage(t, f, partial, len(items), 1, 1); !got.HasMore {
		t.Fatal("missing cursor after partial window")
	}

	for remaining := 256; remaining > 0; remaining -= tied.Limit {
		windows, fallback := 1, 0
		if remaining == 256 {
			fallback = 1
		} else if remaining == 6 {
			windows, fallback = 0, 1
		}
		want := compareInboxPage(t, f, tied, len(items), windows, fallback)
		if len(want.Notifications) != min(remaining, tied.Limit) || want.HasMore != (remaining > tied.Limit) || want.UnreadCount != 50 {
			t.Fatalf("unexpected tied page with %d remaining: %+v", remaining, want)
		}
		for i, n := range want.Notifications {
			if n.ID != items[remaining-1-i].ID {
				t.Fatalf("tied page item %d: got %s want %s", i, n.ID, items[remaining-1-i].ID)
			}
		}
		tied.Cursor = want.NextCursor
	}

	measureInboxPage(t, f, small, "issues-only", 200)
	measureInboxPage(t, f, large, "issues-only", 5000)
	measureInboxPage(t, f, smallMixed, "mixed", 200)
	measureInboxPage(t, f, largeMixed, "mixed", 5000)
	desktop, single := large, large
	desktop.PendingDesktop, desktop.IncludeArchived, desktop.IncludeSnoozed, desktop.SkipUnreadCount = true, true, true, true
	single.ID, single.Limit, single.IncludeSnoozed, single.SkipUnreadCount = oldest.ID, 1, true, true
	measureInboxPage(t, f, desktop, "desktop-poll", len(largeItems))
	measureInboxPage(t, f, single, "single-entry", len(largeItems))
	for _, archived := range []int{200, 5000} {
		sparse := badgeNotifications(f, issues, fmt.Sprintf("sparse-%d", archived), 0, archived+1)
		for i := 1; i < len(sparse); i++ {
			sparse[i].ArchivedAt = &sparse[i].CreatedAt
		}
		q := seed(sparse)
		if _, err := f.db.ExecContext(t.Context(), analyze); err != nil {
			t.Fatal(err)
		}
		measureInboxPage(t, f, q, "archived-first", archived)
	}
}

func badgeNotifications(f scaleFixture, issues []domain.Issue, owner string, read, unread int) []domain.Notification {
	items := make([]domain.Notification, read+unread)
	for i := range items {
		at := issues[0].CreatedAt.Add(time.Duration(i) * time.Minute)
		issue := issues[i%len(issues)].ID
		n := domain.Notification{
			ID: fmt.Sprintf("%s-%05d", owner, i), RecipientID: owner, Actor: f.data.Viewer,
			Type: "issue.comment", IssueID: issue, SourceType: "issue", SourceID: issue,
			CommentID: fmt.Sprintf("comment-%05d", i), Category: "comments", GroupKey: issue + ":comments",
			OccurrenceCount: 1, LatestActorIDs: []string{f.data.Viewer.ID}, CreatedAt: at, UpdatedAt: at,
		}
		if i < read {
			n.ReadAt = &at
		}
		items[i] = n
	}
	return items
}

func seedBadgeInbox(t *testing.T, f scaleFixture, team string, items []domain.Notification, deliveries ...domain.NotificationDelivery) NotificationQuery {
	t.Helper()
	ctx, workspace, owner := t.Context(), f.data.Workspace.URLKey, items[0].RecipientID
	records := make([]contentRecordRow, len(items), len(items)+len(deliveries))
	for i, n := range items {
		row, err := contentRecordRowFor(workspace, "notification", n.IssueID, n)
		if err != nil {
			t.Fatal(err)
		}
		records[i] = row
	}
	for _, delivery := range deliveries {
		row, err := contentRecordRowFor(workspace, "delivery", "", delivery)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, row)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := writeContentRecordRows(ctx, tx, records); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return NotificationQuery{Workspace: workspace, UserID: owner, Limit: 1, Issues: &IssueRecordAccess{
		UserID: owner, WorkspaceID: f.data.Workspace.ID, VisibleTeamIDs: []string{team},
	}}
}

type inboxPageStatement struct {
	query string
	args  []any
}

type inboxPageVariant struct {
	name       string
	read       func(context.Context, NotificationQuery) (NotificationPage, error)
	statements []inboxPageStatement
	samples    [60]time.Duration
	wait       time.Duration
}

func (v *inboxPageVariant) check(t *testing.T, q NotificationQuery, want NotificationPage, expected inboxStatements) time.Duration {
	t.Helper()
	v.statements = v.statements[:0]
	var starts atomic.Int64
	ctx := WithSQLTransactionCountForTesting(t.Context(), &starts)
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if strings.Contains(query, "workspace_content_records") {
			v.statements = append(v.statements, inboxPageStatement{query, slices.Clone(args)})
		}
	})
	start := time.Now()
	got, err := v.read(ctx, q)
	elapsed := time.Since(start)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s %s: page differs, err=%v", q.UserID, v.name, err)
	}
	// Verify the timed path on every request and count unread only once.
	if v.name == "A" {
		expected = inboxStatements{originals: 1}.withUnread(q)
	}
	var actual inboxStatements
	for _, stmt := range v.statements {
		actual.observe(t, stmt.query)
	}
	if actual != expected || starts.Load() != expected.transactions() {
		t.Fatalf("%s %s: statements=%+v want=%+v transactions=%d", q.UserID, v.name, actual, expected, starts.Load())
	}
	return elapsed
}

func measureInboxPage(t *testing.T, f scaleFixture, q NotificationQuery, kind string, entries int) {
	t.Helper()
	want, err := f.originalInboxPage(t.Context(), q)
	sparse := kind == "archived-first"
	direct := q.PendingDesktop || q.ID != ""
	windows, fallback, unread := 1, 0, 50
	if kind == "mixed" {
		unread = 35
	}
	if err != nil || want.HasMore != (want.NextCursor != "") {
		t.Fatalf("reference page: %v", err)
	}
	if direct || sparse {
		windows, fallback, unread = 0, 1, 1
		if direct {
			unread = 0
		}
		if len(want.Notifications) != 1 || want.Notifications[0].ID != q.UserID+"-00000" || want.HasMore || want.UnreadCount != unread {
			t.Fatalf("%s page: %+v", kind, want)
		}
	} else if len(want.Notifications) != q.Limit || !want.HasMore || want.UnreadCount != unread {
		t.Fatalf("expected a full first page with a cursor and %d unread", unread)
	}
	expected := expectedInboxStatements(f, q, entries, windows, fallback)
	variants := []inboxPageVariant{{name: "A", read: f.originalInboxPage}, {name: "F", read: f.QueryNotifications}}
	for i := range variants {
		variants[i].check(t, q, want, expected)
	}
	if expected.originals == 1 && variants[0].statements[0].query != variants[1].statements[expected.probes+expected.windows].query {
		t.Fatalf("%s changed the original statement", kind)
	}
	// Alternate which variant leads each pair.
	for round := range variants[0].samples {
		for j := range variants {
			v := &variants[(round+j)%len(variants)]
			pool := f.db.queryPool(t.Context(), v.statements[0].query)
			before := pool.Stats().WaitDuration
			v.samples[round] = v.check(t, q, want, expected)
			v.wait += pool.Stats().WaitDuration - before
		}
	}
	var baseline time.Duration
	for _, v := range variants {
		slices.Sort(v.samples[:])
		mid := len(v.samples) / 2
		p50 := (v.samples[mid-1] + v.samples[mid]) / 2
		p95 := v.samples[95*len(v.samples)/100-1]
		var delta string
		if v.name == "A" {
			baseline = p50
		} else {
			saved := baseline - p50
			delta = fmt.Sprintf(" saved=%s saved_pct=%.2f", saved, 100*float64(saved)/float64(baseline))
			switch {
			case direct || f.dialect == "sqlite" || entries == 200:
				allowed := time.Millisecond
				if f.dialect == "sqlite" && !direct {
					allowed = 500 * time.Microsecond
					if baseline > 20*time.Millisecond {
						allowed = 3 * baseline / 100
					}
				}
				delta += fmt.Sprintf(" allowed=%s within_limit=%t", allowed, -saved <= allowed)
				if -saved > allowed {
					t.Errorf("%s %d: product p50 %s, original %s, allowed slowdown %s", kind, entries, p50, baseline, allowed)
				}
			case sparse:
				within := -20*saved <= baseline
				delta += fmt.Sprintf(" archived=%d within_sparse_limit=%t", entries, within)
				if !within {
					t.Errorf("%d archived: product p50 %s, original %s", entries, p50, baseline)
				}
			default:
				within := 5*saved >= 2*baseline
				delta += fmt.Sprintf(" meets_5000_target=%t", within)
				if !within {
					t.Errorf("%s %d: product p50 %s, original %s", kind, entries, p50, baseline)
				}
			}
		}
		var plans []string
		for _, stmt := range v.statements {
			plan := stmt.plan(t, f, q, want)
			if strings.Contains(stmt.query, inboxSizeProbe) {
				fmt.Printf("inbox-probe db=%s entries=%d kind=%s %s\n", f.dialect, entries, kind, plan)
			}
			plans = append(plans, plan)
		}
		fmt.Printf("inbox-page db=%s entries=%d variant=%s n=%d p50=%s p95=%s pool_wait_total=%s kind=%s%s %s\n",
			f.dialect, entries, v.name, len(v.samples), p50, p95, v.wait, kind, delta, strings.Join(plans, " next_"))
	}
}

// Explain the statements captured from each call outside the timed samples.
func (v inboxPageStatement) plan(t *testing.T, f scaleFixture, q NotificationQuery, want NotificationPage) string {
	t.Helper()
	left, right, count := strings.Cut(v.query, inboxPageUnion)
	keys := strings.Contains(left, "ORDER BY k.created_at")
	switch f.dialect {
	case "mysql":
		explain := func(query string) string {
			var plan string
			if err := f.db.QueryRowContext(t.Context(), "EXPLAIN ANALYZE "+query, v.args...).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			return strings.Join(strings.Fields(plan), " ")
		}
		plan := explain(v.query)
		if strings.Contains(v.query, inboxSizeProbe) && strings.Contains(plan, "-> Sort:") {
			t.Fatalf("inbox probe sorted the owner's rows: %s", plan)
		}
		if keys || strings.Contains(v.query, inboxSizeProbe) {
			// Compare the key scan with MySQL's own choice on the same data.
			if !strings.Contains(plan, "content_owner_idx") {
				t.Fatal("missing owner index in inbox key plan")
			}
			plan += " unhinted_plan=" + explain(strings.Replace(v.query, " FORCE INDEX (content_owner_idx)", "", 1))
		}
		return "plan=" + plan
	case "postgres":
		scans := 1
		if strings.Contains(v.query, inboxSizeProbe) {
			scans++ // Size check and bounded owner sample.
		}
		if q.PendingDesktop {
			scans++ // Delivery lookup in EXISTS.
		}
		if count {
			scans++
		}
		if keys {
			scans++
		}
		return badgePostgresPlan(t, f, v.query, v.args, scans)
	case "sqlite":
		// SQLite exposes neither EXPLAIN ANALYZE nor row estimates.
		// Count visits before residual predicates on unchanged access paths.
		plan := badgeSQLitePlanDetails(t, f, v.query, v.args)
		probe := v
		visit := func(branch string, index int) string {
			return strings.Replace(branch, "WHERE n.workspace_key", fmt.Sprintf("WHERE badge_visit(%d,n.id) AND n.workspace_key", index), 1)
		}

		probe.query = visit(left, 0)
		if keys {
			probe.query = strings.Replace(probe.query, "ON n.workspace_key=k.workspace_key", "ON badge_visit(2,n.id) AND n.workspace_key=k.workspace_key", 1)
		}
		if count {
			probe.query += inboxPageUnion + visit(right, 1)
		}
		if !slices.Equal(plan, badgeSQLitePlanDetails(t, f, probe.query, probe.args)) {
			t.Fatal("visit counters changed the SQLite plan")
		}
		visits := badgeSQLiteVisits()
		*visits = [3]int{}
		rows, err := f.db.QueryContext(t.Context(), probe.query, probe.args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var listed, unread int
		var accepted []notificationRow
		for rows.Next() {
			var row notificationRow
			var raw []byte
			if err := rows.Scan(&row.listed, &row.cursor.ID, &row.cursor.Date, &row.judged, &raw); err != nil {
				t.Fatal(err)
			}
			if row.listed == 0 {
				unread++
				continue
			}
			listed++
			if raw != nil {
				row.item, err = decodeListedNotification(raw, q.UserID)
				if err != nil || row.item.ID != row.cursor.ID || row.judged != (row.item.IssueID == "") {
					t.Fatalf("SQLite probe id=%s err=%v", row.cursor.ID, err)
				}
				accepted = append(accepted, row)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(accepted, func(a, b notificationRow) int { return a.listed - b.listed })
		if want.HasMore {
			if len(accepted) < q.Limit+1+notificationPageSpare || accepted[q.Limit-1].cursor.encode() != want.NextCursor {
				t.Fatal("SQLite probe missing spare rows or cursor")
			}
		} else if keys {
			if len(accepted) != 0 {
				t.Fatal("unexpected visible rows in archived window")
			}
		} else if len(accepted) != 1 {
			t.Fatal("expected one visible row")
		}
		for i, row := range accepted[:min(len(accepted), len(want.Notifications))] {
			if row.item.ID != want.Notifications[i].ID {
				t.Fatalf("SQLite probe differs at %d", i)
			}
		}
		if listed == 0 || visits[0] < listed || visits[1] < unread || count && unread != want.UnreadCount || keys && visits[2] < listed {
			t.Fatalf("SQLite visits=%v listed=%d unread=%d", *visits, listed, unread)
		}
		return fmt.Sprintf("page_visits=%d unread_visits=%d rejoin_visits=%d loops=unavailable estimates=unavailable plan=%s",
			visits[0], visits[1], visits[2], strings.Join(plan, " / "))
	default:
		t.Fatal(f.dialect)
		return ""
	}
}

func badgePostgresPlan(t *testing.T, f scaleFixture, statement string, args []any, expected int) string {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+statement, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	type node struct {
		Table    string `json:"Relation Name"`
		Alias    string
		Kind     string  `json:"Node Type"`
		Index    string  `json:"Index Name"`
		Estimate float64 `json:"Plan Rows"`
		MS       float64 `json:"Actual Total Time"`
		Rows     float64 `json:"Actual Rows"`
		Removed  float64 `json:"Rows Removed by Filter"`
		Recheck  float64 `json:"Rows Removed by Index Recheck"`
		Loops    float64 `json:"Actual Loops"`
		Plans    []node
	}
	var plan []struct {
		Plan node
		MS   float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
		t.Fatalf("badge plan: %v", err)
	}
	var indexes, scans, nodes []string
	var walk func(node)
	walk = func(n node) {
		name := strings.TrimSpace(n.Kind + " " + n.Alias + " " + n.Index)
		nodes = append(nodes, fmt.Sprintf("%s est=%g rows=%g loops=%g ms=%.3f", name, n.Estimate, n.Rows, n.Loops, n.MS))
		if n.Index != "" {
			indexes = append(indexes, n.Index)
		}
		if n.Table == "workspace_content_records" {
			if strings.Contains(statement, inboxSizeProbe) && strings.Contains(n.Kind, "Seq Scan") {
				t.Errorf("sequential inbox probe scan on %s: rows=%g loops=%g", n.Alias, n.Rows, n.Loops)
			}
			scans = append(scans, fmt.Sprintf("%s:%s rows=%.0f", n.Alias, n.Kind, (n.Rows+n.Removed+n.Recheck)*n.Loops))
		}
		for _, child := range n.Plans {
			walk(child)
		}
	}
	walk(plan[0].Plan)
	if len(scans) != expected {
		t.Fatalf("expected %d notification scans, got %v", expected, scans)
	}
	return fmt.Sprintf("explain_ms=%.3f scans=%v indexes=%v nodes=%s", plan[0].MS, scans, indexes, strings.Join(nodes, " / "))
}

var badgeSQLiteVisits = sync.OnceValue(func() *[3]int {
	var visits [3]int
	sqlite.MustRegisterFunction("badge_visit", &sqlite.FunctionImpl{NArgs: 2, Scalar: func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		visits[args[0].(int64)]++
		return int64(1), nil
	}})
	return &visits
})

func badgeSQLitePlanDetails(t *testing.T, f scaleFixture, statement string, args []any) []string {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var scans []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		scans = append(scans, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return scans
}
