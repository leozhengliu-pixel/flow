package store

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// TestInboxPageCost compares the first page and global count on the same
// 10,708 notifications. Timings include scanning, decoding and ordering.
// Actor refresh runs only in the untimed reference read.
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
	seed := func(items []domain.Notification) NotificationQuery {
		q := seedBadgeInbox(t, f, issues[0].Team.ID, items, false)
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
	large := seed(badgeNotifications(f, issues, "large", 4950, 50))
	seed(badgeNotifications(f, issues, "other", 5000, 50))

	// All keys tie on date, including across fully rejected batches and
	// the page boundary. The last 200 IDs belong to a closed issue.
	items := badgeNotifications(f, issues, "tied", 206, 252)
	for i := range items {
		n := &items[i]
		n.CreatedAt, n.UpdatedAt = items[0].CreatedAt, items[0].CreatedAt
		if i >= 258 {
			n.IssueID, n.SourceID, n.GroupKey = hidden.ID, hidden.ID, hidden.ID+":comments"
		}
	}
	later := time.Now().UTC().Add(24 * time.Hour)
	items[257].SnoozedUntil, items[256].ArchivedAt = &later, &items[0].CreatedAt
	tied := seed(items)
	analyze := "ANALYZE workspace_content_records"
	if f.dialect == "mysql" {
		analyze = "ANALYZE TABLE workspace_content_records"
	}
	if _, err := f.db.ExecContext(t.Context(), analyze); err != nil {
		t.Fatal(err)
	}

	for remaining := 256; remaining > 0; remaining -= tied.Limit {
		variants, want := inboxPageQueries(t, f, tied)
		if len(want.ids) != min(remaining, tied.Limit) || (want.next != "") != (remaining > tied.Limit) {
			t.Fatalf("unexpected tied page with %d remaining: %+v", remaining, want)
		}
		for i, id := range want.ids {
			if id != items[remaining-1-i].ID {
				t.Fatalf("tied page item %d: got %s want %s", i, id, items[remaining-1-i].ID)
			}
		}
		for _, v := range variants {
			if v.name == "A" || v.name == "F" {
				v.check(t, f, tied, want)
			}
		}
		tied.Cursor = want.next
	}

	measureInboxPage(t, f, small, 200)
	measureInboxPage(t, f, large, 5000)
}

type inboxPageStatement struct {
	query string
	args  []any
}

type inboxPageVariant struct {
	name string
	inboxPageStatement
	batched, count bool
	samples        [30]time.Duration
	wait           time.Duration
}

type inboxPageAnswer struct {
	ids    []string
	unread int
	next   string
}

const inboxPageUnion = " UNION ALL "

func inboxPageQueries(t *testing.T, f scaleFixture, q NotificationQuery) ([]inboxPageVariant, inboxPageAnswer) {
	t.Helper()
	var a inboxPageStatement
	capture := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
		if strings.Contains(query, " AS listed,p.id,p.created_at") {
			a = inboxPageStatement{query, slices.Clone(args)}
		}
	})
	page, err := f.QueryNotifications(capture, q)
	if err != nil || page.UnreadCount != 50 || page.HasMore != (page.NextCursor != "") {
		t.Fatalf("product page: unread=%d more=%t err=%v", page.UnreadCount, page.HasMore, err)
	}
	want := inboxPageAnswer{unread: page.UnreadCount, next: page.NextCursor}
	for _, n := range page.Notifications {
		want.ids = append(want.ids, n.ID)
	}

	// Keep the shared access CTE on both sides when replaying the two
	// branches separately. A and B retain the product's spare rows.
	rows := f.notificationRows(q)
	left, right, ok := strings.Cut(a.query, inboxPageUnion)
	if !ok || !strings.HasPrefix(right, "SELECT 0,n.id,") || !strings.HasPrefix(left, rows.prefix) {
		t.Fatal("review the captured inbox statement")
	}
	split := strings.Count(left, "?")
	b := inboxPageStatement{left, a.args[:split]}
	c := inboxPageStatement{rows.prefix + right, slices.Concat(rows.prefixArgs, a.args[split:])}
	variants := []inboxPageVariant{
		{name: "A", inboxPageStatement: a, count: true},
		{name: "B", inboxPageStatement: b},
		{name: "C", inboxPageStatement: c, count: true},
	}
	if f.dialect == "mysql" {
		const table = " FROM workspace_content_records n"
		d := strings.Replace(left, table, table+" FORCE INDEX (content_owner_idx)", 1)
		if d == left {
			t.Fatal("missing page table for owner hint")
		}
		variants = append(variants, inboxPageVariant{name: "D", inboxPageStatement: inboxPageStatement{d, b.args}})
	}
	e := inboxKeyPage(t, f, q)
	combined := inboxPageStatement{e.query + inboxPageUnion + right, slices.Concat(e.args, a.args[split:])}
	return append(variants,
		inboxPageVariant{name: "E", inboxPageStatement: e, batched: true},
		inboxPageVariant{name: "F", inboxPageStatement: combined, batched: true, count: true},
	), want
}

// Return the cursor even for a rejected key, so an empty visible batch can
// advance. Only accepted rows carry bodies. The window preserves database
// order across the rejoin and the optional UNION ALL.
func inboxKeyPage(t *testing.T, f scaleFixture, q NotificationQuery) inboxPageStatement {
	t.Helper()
	rows := f.notificationRows(q)
	keys := q
	keys.IncludeSnoozed, keys.IncludeArchived, keys.IncludeDeleted = true, true, true
	where, args, err := f.notificationPageWhere(keys)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle, values := f.notificationWhere(q)
	join, ok := strings.CutPrefix(rows.from, " FROM workspace_content_records n")
	if !ok || !strings.HasSuffix(join, " WHERE ") {
		t.Fatal("review the inbox issue join")
	}
	query := rows.prefix + `SELECT ROW_NUMBER() OVER (ORDER BY k.created_at DESC,k.id DESC) AS listed,
		k.id,k.created_at,` + notificationJudged + `,CASE WHEN ` + lifecycle + rows.open() + ` THEN n.data END AS data
		FROM (SELECT n.workspace_key,n.kind,n.resource_id,n.id,n.created_at
			FROM workspace_content_records n WHERE ` + where + `
			ORDER BY n.created_at DESC,n.id DESC LIMIT ?) k
		JOIN workspace_content_records n ON n.workspace_key=k.workspace_key AND n.kind=k.kind
			AND n.resource_id=k.resource_id AND n.id=k.id` + strings.TrimSuffix(join, " WHERE ")
	return inboxPageStatement{query, slices.Concat(rows.prefixArgs, values, rows.args, args, []any{q.pageSize() + 1})}
}

func (s inboxPageStatement) read(t *testing.T, db metadataReader, owner string) ([]notificationRow, int) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), s.query, s.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var batch []notificationRow
	unread := 0
	for rows.Next() {
		var row notificationRow
		var raw []byte
		if err := rows.Scan(&row.listed, &row.cursor.ID, &row.cursor.Date, &row.judged, &raw); err != nil {
			t.Fatal(err)
		}
		if row.judged {
			t.Fatal("unexpected source check")
		}
		if row.listed == 0 {
			unread++
			continue
		}
		if raw != nil {
			row.item, err = decodeListedNotification(raw, owner)
			if err != nil {
				t.Fatal(err)
			}
		}
		batch = append(batch, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(batch, func(a, b notificationRow) int { return a.listed - b.listed })
	return batch, unread
}

func (v inboxPageVariant) run(t *testing.T, f scaleFixture, q NotificationQuery) inboxPageAnswer {
	t.Helper()
	var db metadataReader = f.db
	if v.batched {
		// Include the cost of holding one snapshot across the count and
		// every batch, even when the first batch fills the page.
		tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		db = tx
	}
	var answer inboxPageAnswer
	var last contentCursor
	stmt := v.inboxPageStatement
	for {
		batch, unread := stmt.read(t, db, q.UserID)
		answer.unread += unread
		for _, row := range batch {
			if row.item.ID == "" {
				continue
			}
			if len(answer.ids) == q.pageSize() {
				answer.next = last.encode()
				return answer
			}
			answer.ids = append(answer.ids, row.item.ID)
			last = row.cursor
		}
		if !v.batched || len(batch) < q.pageSize()+1 {
			return answer
		}
		next := batch[len(batch)-1].cursor.encode()
		if next == q.Cursor {
			t.Fatal("key batch did not advance")
		}
		q.Cursor = next
		stmt = inboxKeyPage(t, f, q)
	}
}

func (v inboxPageVariant) check(t *testing.T, f scaleFixture, q NotificationQuery, want inboxPageAnswer) time.Duration {
	t.Helper()
	if !v.count {
		want.unread = 0
	}
	if v.name == "C" {
		want.ids, want.next = nil, ""
	}
	start := time.Now()
	got := v.run(t, f, q)
	elapsed := time.Since(start)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s %s cursor=%s: got %+v want %+v", q.UserID, v.name, q.Cursor, got, want)
	}
	return elapsed
}

func measureInboxPage(t *testing.T, f scaleFixture, q NotificationQuery, entries int) {
	t.Helper()
	variants, want := inboxPageQueries(t, f, q)
	if len(want.ids) != q.Limit || want.next == "" {
		t.Fatal("expected a full first page with a cursor")
	}
	for _, v := range variants {
		v.check(t, f, q, want)
	}
	// Rotate the first query each round. Each variant occupies every
	// position equally often with either five or six variants.
	for round := range variants[0].samples {
		for j := range variants {
			v := &variants[(round+j)%len(variants)]
			pool := f.db.queryPool(t.Context(), v.query)
			if v.batched && f.db.useSQLiteSnapshots && f.db.snapshots != nil {
				pool = f.db.snapshots
			}
			before := pool.Stats().WaitDuration
			v.samples[round] = v.check(t, f, q, want)
			v.wait += pool.Stats().WaitDuration - before
		}
	}
	var baseline time.Duration
	for _, v := range variants {
		slices.Sort(v.samples[:])
		p50 := (v.samples[14] + v.samples[15]) / 2
		var delta string
		if v.name == "A" {
			baseline = p50
		}
		if v.name == "F" {
			saved := baseline - p50
			delta = fmt.Sprintf(" saved=%s saved_pct=%.2f", saved, 100*float64(saved)/float64(baseline))
			// Report the decision thresholds without making CI depend on load.
			if entries == 200 {
				delta += fmt.Sprintf(" within_1ms=%t", saved >= -time.Millisecond)
			} else if f.dialect == "mysql" || f.dialect == "postgres" {
				delta += fmt.Sprintf(" meets_5000_target=%t", saved >= 25*time.Millisecond && 5*saved >= 2*baseline)
			}
		}
		fmt.Printf("inbox-page db=%s entries=%d variant=%s n=%d p50=%s p95=%s pool_wait_total=%s%s %s\n",
			f.dialect, entries, v.name, len(v.samples), p50, v.samples[28], v.wait, delta, v.plan(t, f, q, want))
	}
}

// Timed owners fill the page in one statement. Explain it separately so
// instrumentation and server-side timings never enter the warm samples.
func (v inboxPageVariant) plan(t *testing.T, f scaleFixture, q NotificationQuery, want inboxPageAnswer) string {
	t.Helper()
	switch f.dialect {
	case "mysql":
		var plan string
		if err := f.db.QueryRowContext(t.Context(), "EXPLAIN ANALYZE "+v.query, v.args...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		// Preserve estimates and actual rows per loop, including both
		// access paths of the rejoin and every issue lookup.
		return "plan=" + strings.Join(strings.Fields(plan), " ")
	case "postgres":
		scans := 1
		if v.count && v.name != "C" {
			scans++
		}
		if v.batched {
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
		if v.name == "C" {
			probe.query = visit(v.query, 1)
		} else {
			left, right, both := strings.Cut(v.query, inboxPageUnion)
			probe.query = visit(left, 0)
			if v.batched {
				probe.query = strings.Replace(probe.query, "ON n.workspace_key=k.workspace_key", "ON badge_visit(2,n.id) AND n.workspace_key=k.workspace_key", 1)
			}
			if both {
				probe.query += inboxPageUnion + visit(right, 1)
			}
		}
		if !slices.Equal(plan, badgeSQLitePlanDetails(t, f, probe.query, probe.args)) {
			t.Fatalf("%s: visit counters changed the SQLite plan", v.name)
		}
		visits := badgeSQLiteVisits()
		*visits = [3]int{}
		probe.check(t, f, q, want)
		if (v.name != "C" && visits[0] < q.pageSize()+1) || (v.count && visits[1] < want.unread) || (v.batched && visits[2] < q.pageSize()+1) {
			t.Fatalf("%s: missing SQLite visits: %v", v.name, *visits)
		}
		return fmt.Sprintf("page_visits=%d unread_visits=%d rejoin_visits=%d loops=unavailable estimates=unavailable plan=%s",
			visits[0], visits[1], visits[2], strings.Join(plan, " / "))
	default:
		t.Fatal(f.dialect)
		return ""
	}
}
