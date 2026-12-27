package store

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"flag"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"modernc.org/sqlite"
)

// Run by name on an isolated test database. All four recipients share the
// same workspace so a scan by status alone also finds other people's rows.
func TestUnreadBadgeCost(t *testing.T) {
	if strings.Trim(flag.Lookup("test.run").Value.String(), "^$") != t.Name() {
		t.Skip("run TestUnreadBadgeCost alone to measure with a temporary index")
	}
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		badgeSQLiteVisits()
	}
	f := openJournalScaleDatabase(t, config)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	issues := issueSearchProjectionIssues(f.data, 100)
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}

	seed := func(owner string, read, unread int, stale bool) NotificationQuery {
		t.Helper()
		return seedBadgeInbox(t, f, issues[0].Team.ID, badgeNotifications(f, issues, owner, read, unread), stale)
	}

	// The count must still include both old rows, even with a nonempty
	// stale status. Keep this correctness check outside the timed fixtures.
	legacy := seed("old-status", 0, 2, true)
	if _, count, sources, err := f.readNotificationPage(ctx, legacy, legacy.pageSize()+1+notificationPageSpare, true); err != nil || count != 2 || len(sources) != 0 {
		t.Fatalf("old statuses: count=%d sources=%d err=%v", count, len(sources), err)
	}
	type inbox struct {
		q            NotificationQuery
		read, unread int
	}
	var cases []inbox
	for _, read := range []int{300, 5000} {
		for _, unread := range []int{3, 50} {
			owner := fmt.Sprintf("badge-%d-%d", read, unread)
			cases = append(cases, inbox{seed(owner, read, unread, false), read, unread})
		}
	}
	analyze := "ANALYZE workspace_content_records"
	if f.dialect == "mysql" {
		analyze = "ANALYZE TABLE workspace_content_records"
	}
	for _, variant := range []string{"current", "status", "status+index"} {
		if variant == "status+index" {
			const index = "badge_cost_idx"
			if _, err := f.db.ExecContext(ctx, "CREATE INDEX "+index+" ON workspace_content_records(workspace_key,kind,owner_id,status,created_at,id)"); err != nil {
				t.Fatal(err)
			}
			drop := "DROP INDEX " + index
			if f.dialect == "mysql" {
				drop += " ON workspace_content_records"
			}
			defer func() {
				if _, err := f.db.ExecContext(context.Background(), drop); err != nil {
					t.Errorf("remove test index: %v", err)
				}
			}()
		}
		if variant != "status" {
			if _, err := f.db.ExecContext(ctx, analyze); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range cases {
			measureUnreadBadge(t, f, c.q, c.read, c.unread, variant)
		}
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

func seedBadgeInbox(t *testing.T, f scaleFixture, team string, items []domain.Notification, stale bool) NotificationQuery {
	t.Helper()
	ctx, workspace, owner := t.Context(), f.data.Workspace.URLKey, items[0].RecipientID
	records := make([]contentRecordRow, len(items))
	for i, n := range items {
		row, err := contentRecordRowFor(workspace, "notification", n.IssueID, n)
		if err != nil {
			t.Fatal(err)
		}
		records[i] = row
	}
	if stale {
		records[0].status, records[1].status = "", "read"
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

func measureUnreadBadge(t *testing.T, f scaleFixture, q NotificationQuery, read, unread int, variant string) {
	t.Helper()
	ctx := t.Context()
	var statement string
	var args []any
	capture := WithSQLStatementArgsObserverForTesting(ctx, func(query string, values []any) {
		statement, args = query, slices.Clone(values)
	})
	size := q.pageSize() + 1 + notificationPageSpare
	want, count, sources, err := f.readNotificationPage(capture, q, size, true)
	if err != nil || count != unread || len(sources) != 0 || len(want) != size {
		t.Fatalf("reference: page=%d count=%d want=%d sources=%d err=%v", len(want), count, unread, len(sources), err)
	}
	const union = " UNION ALL SELECT 0,n.id,"
	page, rest, ok := strings.Cut(statement, union)
	const owner = "n.owner_id=?"
	if !ok || strings.Count(rest, owner) != 1 || strings.Contains(rest, "n.status") {
		t.Fatal("review the badge control against the current unread branch")
	}
	if variant != "current" {
		statement = page + union + strings.Replace(rest, owner, owner+" AND n.status='unread'", 1)
	}

	// Replay one captured SELECT, including the page decode and ordering.
	// All fixture notices refer to visible issues, so none need a source read.
	run := func(db metadataReader, query string, bindings []any) time.Duration {
		t.Helper()
		start := time.Now()
		rows, err := db.QueryContext(ctx, query, bindings...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []notificationRow
		n := 0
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
				n++
				continue
			}
			row.item, err = decodeListedNotification(raw, q.UserID)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(got, func(a, b notificationRow) int { return a.listed - b.listed })
		elapsed := time.Since(start)
		if n != count || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s read=%d unread=%d: page matches=%t count=%d", variant, read, unread, reflect.DeepEqual(got, want), n)
		}
		return elapsed
	}
	run(f.db, statement, args)
	var samples [30]time.Duration
	var total time.Duration
	pool := f.db.queryPool(ctx, statement)
	before := pool.Stats().WaitDuration
	for i := range samples {
		samples[i] = run(f.db, statement, args)
		total += samples[i]
	}
	wait := pool.Stats().WaitDuration - before
	slices.Sort(samples[:])
	var work string
	switch f.dialect {
	case "mysql":
		conn, err := pool.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		// Measure one execution on one session, subtracting SHOW's own reads.
		first := identityHandlers(t, ctx, conn)
		base := identityHandlers(t, ctx, conn)
		run(conn, rewriteSQL(statement, f.dialect), textArgs(f.dialect, args))
		var reads int64
		for k, v := range identityHandlers(t, ctx, conn) {
			reads += v - base[k] - (base[k] - first[k])
		}
		var plan string
		if err := conn.QueryRowContext(ctx, "EXPLAIN ANALYZE "+statement, args...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		access := regexp.MustCompile(`on n using [[:alnum:]_]+|Table scan on n\b`)
		var scans []string
		for line := range strings.SplitSeq(plan, "\n") {
			if name := access.FindString(line); name != "" {
				_, actual, _ := strings.Cut(line, "actual time=")
				scans = append(scans, name+" "+strings.TrimSuffix(actual, ")"))
			}
		}
		root, _, _ := strings.Cut(plan, "\n")
		work = fmt.Sprintf("handler_reads=%d scans=%q root=%s", reads, scans, strings.TrimSpace(root))
	case "postgres":
		work = badgePostgresPlan(t, f, statement, args, 2)
	case "sqlite":
		// SQLite has no EXPLAIN ANALYZE. Count visits ahead of residual
		// filters in a separate execution using the same two access paths.
		visit := func(branch string, i int) string {
			return strings.Replace(branch, "WHERE n.workspace_key", fmt.Sprintf("WHERE badge_visit(%d,n.id) AND n.workspace_key", i), 1)
		}
		left, right, _ := strings.Cut(statement, union)
		probe := visit(left, 0) + union + visit(right, 1)
		plan := badgeSQLitePlan(t, f, statement, args)
		if plan != badgeSQLitePlan(t, f, probe, args) {
			t.Fatal("visit counter changed the SQLite access paths")
		}
		visits := badgeSQLiteVisits()
		*visits = [3]int{}
		run(f.db, probe, args)
		if visits[0] < size || visits[1] < count {
			t.Fatalf("missing SQLite visits: %v", *visits)
		}
		work = fmt.Sprintf("page_visits=%d unread_visits=%d access=%s", visits[0], visits[1], plan)
	default:
		t.Fatal(f.dialect)
	}
	t.Logf("%s read=%d unread=%d %s n=%d mean=%s p50=%s p95=%s pool_wait_total=%s %s",
		f.dialect, read, unread, variant, len(samples), total/time.Duration(len(samples)), (samples[14]+samples[15])/2, samples[28], wait, work)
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

func badgeSQLitePlan(t *testing.T, f scaleFixture, statement string, args []any) string {
	t.Helper()
	var scans []string
	for _, detail := range badgeSQLitePlanDetails(t, f, statement, args) {
		if strings.HasPrefix(detail, "SEARCH n ") || strings.HasPrefix(detail, "SCAN n") {
			scans = append(scans, detail)
		}
	}
	if len(scans) != 2 {
		t.Fatalf("expected both notification scans, got %v", scans)
	}
	return strings.Join(scans, " / ")
}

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
