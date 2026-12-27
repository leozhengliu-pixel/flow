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
	"testing"
	"time"

	"flow/api/internal/domain"
	"modernc.org/sqlite"
)

// TestInboxPageCost compares the first page and global count on the same
// 10,708 notifications. Timings include scanning, decoding and ordering.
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
	seed := func(items []domain.Notification) NotificationQuery {
		q := seedBadgeInbox(t, f, issues[0].Team.ID, items)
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
		want := compareInboxPage(t, f, tied)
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

	measureInboxPage(t, f, small, 200)
	measureInboxPage(t, f, large, 5000)
	sparse := badgeNotifications(f, issues, "sparse", 0, 5001)
	for i := 1; i < len(sparse); i++ {
		sparse[i].ArchivedAt = &sparse[i].CreatedAt
	}
	q := seed(sparse)
	if _, err := f.db.ExecContext(t.Context(), analyze); err != nil {
		t.Fatal(err)
	}
	measureInboxPage(t, f, q, len(sparse))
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

func seedBadgeInbox(t *testing.T, f scaleFixture, team string, items []domain.Notification) NotificationQuery {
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
	samples    [30]time.Duration
	wait       time.Duration
}

const inboxPageUnion = " UNION ALL SELECT 0,n.id,"

func (v *inboxPageVariant) check(t *testing.T, q NotificationQuery, want NotificationPage, sparse bool) time.Duration {
	t.Helper()
	v.statements = v.statements[:0]
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
		if strings.Contains(query, " AS listed") {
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
	keys, original := 0, 0
	for i, stmt := range v.statements {
		if strings.Contains(stmt.query, inboxPageUnion) != (i == 0) {
			t.Fatalf("%s: unexpected unread branch at %d", v.name, i)
		}
		if strings.Contains(stmt.query, "ORDER BY k.created_at") {
			keys++
		} else {
			original++
		}
	}
	if v.name == "A" && (keys != 0 || original != 1) ||
		v.name == "F" && (keys != 1 || original > 1 || (original == 1) != sparse) {
		t.Fatalf("%s %s: key batches=%d original pages=%d", q.UserID, v.name, keys, original)
	}
	return elapsed
}

func measureInboxPage(t *testing.T, f scaleFixture, q NotificationQuery, entries int) {
	t.Helper()
	want, err := f.originalInboxPage(t.Context(), q)
	sparse := entries == 5001
	if err != nil || want.HasMore != (want.NextCursor != "") {
		t.Fatalf("reference page: %v", err)
	}
	if sparse {
		if len(want.Notifications) != 1 || want.Notifications[0].ID != "sparse-00000" || want.HasMore || want.UnreadCount != 1 {
			t.Fatalf("sparse page: %+v", want)
		}
	} else if len(want.Notifications) != q.Limit || !want.HasMore || want.UnreadCount != 50 {
		t.Fatal("expected a full first page with a cursor and 50 unread")
	}
	variants := []inboxPageVariant{{name: "A", read: f.originalInboxPage}, {name: "F", read: f.QueryNotifications}}
	for i := range variants {
		variants[i].check(t, q, want, sparse)
	}
	for round := range variants[0].samples {
		for j := range variants {
			v := &variants[(round+j)%len(variants)]
			pool := f.db.queryPool(t.Context(), v.statements[0].query)
			if v.name == "F" && f.db.useSQLiteSnapshots && f.db.snapshots != nil {
				pool = f.db.snapshots
			}
			before := pool.Stats().WaitDuration
			v.samples[round] = v.check(t, q, want, sparse)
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
		} else {
			saved := baseline - p50
			delta = fmt.Sprintf(" saved=%s saved_pct=%.2f", saved, 100*float64(saved)/float64(baseline))
			switch {
			case sparse:
				within := -saved <= 2*time.Millisecond && -10*saved <= baseline
				delta += fmt.Sprintf(" archived=5000 within_sparse_limit=%t", within)
				if !within {
					t.Errorf("5000 archived: product p50 %s, original %s", p50, baseline)
				}
			case entries == 200:
				delta += fmt.Sprintf(" within_1ms=%t", saved >= -time.Millisecond)
			case f.dialect == "mysql" || f.dialect == "postgres":
				delta += fmt.Sprintf(" meets_5000_target=%t", saved >= 25*time.Millisecond && 5*saved >= 2*baseline)
			}
		}
		var plans []string
		for _, stmt := range v.statements {
			plans = append(plans, stmt.plan(t, f, q, want))
		}
		fmt.Printf("inbox-page db=%s entries=%d variant=%s n=%d p50=%s p95=%s pool_wait_total=%s%s %s\n",
			f.dialect, entries, v.name, len(v.samples), p50, v.samples[28], v.wait, delta, strings.Join(plans, " fallback_"))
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
		if keys {
			// Compare the key scan with MySQL's own choice on the same data.
			if !strings.Contains(plan, "content_owner_idx") {
				t.Fatal("missing owner index in inbox key plan")
			}
			plan += " unhinted_plan=" + explain(strings.Replace(v.query, " FORCE INDEX (content_owner_idx)", "", 1))
		}
		return "plan=" + plan
	case "postgres":
		scans := 1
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
		var listed, unread, visible int
		for rows.Next() {
			var rank int
			var id, date string
			var judged bool
			var raw []byte
			if err := rows.Scan(&rank, &id, &date, &judged, &raw); err != nil {
				t.Fatal(err)
			}
			if judged {
				t.Fatal("unexpected source check")
			}
			if rank == 0 {
				unread++
			} else {
				listed++
				if raw != nil {
					visible++
					item, err := decodeListedNotification(raw, q.UserID)
					if err != nil || item.ID != id || rank <= len(want.Notifications) && id != want.Notifications[rank-1].ID {
						t.Fatalf("SQLite probe position %d: id=%s err=%v", rank, id, err)
					}
					if want.HasMore && rank == q.Limit && (contentCursor{Date: date, ID: id}).encode() != want.NextCursor {
						t.Fatal("SQLite probe cursor differs")
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if want.HasMore && visible <= q.Limit || !want.HasMore && (keys && visible != 0 || !keys && visible != 1) {
			t.Fatalf("SQLite probe returned %d visible rows", visible)
		}
		if listed == 0 || visits[0] < listed || visits[1] < unread || count && unread != want.UnreadCount || keys && (listed != q.pageSize()+1 || visits[2] < listed) {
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
