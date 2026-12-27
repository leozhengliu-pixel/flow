package store

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// TestInboxPageCost compares the first page and global count for each inbox.
// PostgreSQL timings include scanning, decoding, ordering and source checks.
// Both calls include actor refresh. Seed the sparse case after the dense runs.
func TestInboxPageCost(t *testing.T) {
	f := journalScaleDatabase(t)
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

	// All keys tie on date, including across closed issues and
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
	analyze := func() {
		if f.dialect == "postgres" {
			if _, err := f.db.ExecContext(t.Context(), "ANALYZE workspace_content_records"); err != nil {
				t.Fatal(err)
			}
		}
	}
	analyze()

	// These cursors leave fewer than 1,001 keys in the owner index.
	partial := tied
	partial.Cursor = NotificationCursor(items[333])
	if got := compareInboxPage(t, f, partial, false); !got.HasMore {
		t.Fatal("missing cursor after sparse page")
	}
	partial.Cursor = NotificationCursor(items[332])
	if got := compareInboxPage(t, f, partial, false); !got.HasMore {
		t.Fatal("missing cursor after partial page")
	}

	for remaining := 256; remaining > 0; remaining -= tied.Limit {
		// The first page must read through 743 rows on a closed issue in one statement.
		want := compareInboxPage(t, f, tied, remaining == 256)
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
		analyze()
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
		expected = inboxStatements{originals: 1, combined: expected.combined}
	}
	var actual inboxStatements
	for _, stmt := range v.statements {
		actual.observe(t, stmt.query)
	}
	if actual != expected || starts.Load() != int64(expected.probes) {
		t.Fatalf("%s %s: statements=%+v want=%+v transactions=%d", q.UserID, v.name, actual, expected, starts.Load())
	}
	return elapsed
}

func measureInboxPage(t *testing.T, f scaleFixture, q NotificationQuery, kind string, entries int) {
	t.Helper()
	sparse := kind == "archived-first"
	direct := q.PendingDesktop || q.ID != ""
	ordered := entries > 1000 && !sparse && !direct
	want := compareInboxPage(t, f, q, ordered)
	unread := 50
	if kind == "mixed" {
		unread = 35
	}
	if want.HasMore != (want.NextCursor != "") {
		t.Fatal("reference cursor differs from HasMore")
	}
	if direct || sparse {
		unread = 1
		if direct {
			unread = 0
		}
		if len(want.Notifications) != 1 || want.Notifications[0].ID != q.UserID+"-00000" || want.HasMore || want.UnreadCount != unread {
			t.Fatalf("%s page: %+v", kind, want)
		}
	} else if len(want.Notifications) != q.Limit || !want.HasMore || want.UnreadCount != unread {
		t.Fatalf("expected a full first page with a cursor and %d unread", unread)
	}
	if f.dialect != "postgres" {
		return
	}
	expected := expectedInboxStatements(f, q, ordered)
	variants := []inboxPageVariant{{name: "A", read: f.originalInboxPage}, {name: "F", read: f.QueryNotifications}}
	for i := range variants {
		variants[i].check(t, q, want, expected)
	}
	if expected.originals == 1 && variants[0].statements[0].query != variants[1].statements[expected.probes].query {
		t.Fatalf("%s changed the original statement", kind)
	}
	// Grouped runs check both plans. Only an exact selection compares timings.
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		for _, v := range variants {
			for _, stmt := range v.statements {
				stmt.plan(t, f, q)
			}
		}
		return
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
			case direct || entries == 200:
				allowed := 800 * time.Microsecond
				if direct {
					allowed = time.Millisecond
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
			plan := stmt.plan(t, f, q)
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
func (v inboxPageStatement) plan(t *testing.T, f scaleFixture, q NotificationQuery) string {
	t.Helper()
	scans := 1
	if q.PendingDesktop || strings.Contains(v.query, inboxOrderedPage) {
		scans++
	}
	if strings.Contains(v.query, inboxPageUnion) {
		scans++
	}
	return badgePostgresPlan(t, f, v.query, v.args, scans)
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
			if strings.Contains(statement, inboxSizeProbe) && (n.Index != "content_owner_idx" || (n.Rows+n.Removed+n.Recheck)*n.Loops > 1001) {
				t.Errorf("inbox probe: %s rows=%g loops=%g", name, n.Rows, n.Loops)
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
