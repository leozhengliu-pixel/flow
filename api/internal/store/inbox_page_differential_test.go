package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Keep the original statement and paging loop independent of the PostgreSQL
// plan choice, including the spare rows and the upper bound on source checks.
func (s *SQLiteStore) originalInboxRows(ctx context.Context, q NotificationQuery, size int, count bool) (page []notificationRow, unread int, sources []domain.Notification, err error) {
	rows := s.notificationRows(q)
	where, args, err := s.notificationPageWhere(q)
	if err != nil {
		return nil, 0, nil, err
	}
	statement := rows.prefix + "SELECT ROW_NUMBER() OVER (ORDER BY p.created_at DESC,p.id DESC) AS listed,p.id,p.created_at,p.judged,p.data FROM (SELECT n.id,n.created_at," + notificationJudged + " AS judged,n.data" + rows.from + where + rows.open() + " ORDER BY n.created_at DESC,n.id DESC LIMIT ?) p"
	args = slices.Concat(rows.prefixArgs, args, rows.args, []any{size})
	if count {
		where, unreadArgs := s.notificationWhere(q, "readAt")
		statement += " UNION ALL SELECT 0,n.id,n.created_at," + notificationJudged + "," + notificationSource + rows.from + where + rows.open()
		args = slices.Concat(args, unreadArgs, rows.args)
	}
	result, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, 0, nil, err
	}
	defer result.Close()
	for result.Next() {
		var row notificationRow
		var raw []byte
		if err := result.Scan(&row.listed, &row.cursor.ID, &row.cursor.Date, &row.judged, &raw); err != nil {
			return nil, 0, nil, err
		}
		if row.listed > 0 {
			if row.item, err = decodeListedNotification(raw, q.UserID); err != nil {
				return nil, 0, nil, err
			}
			page = append(page, row)
		} else if !row.judged {
			unread++
		} else {
			source, err := notificationSourceOf(row.cursor.ID, raw)
			if err != nil {
				return nil, 0, nil, err
			}
			sources = append(sources, source)
		}
	}
	// A union keeps no order. The database's own is kept, because the cursor
	// is compared there: it can sort IDs in another way than Go.
	slices.SortFunc(page, func(a, b notificationRow) int { return a.listed - b.listed })
	return page, unread, sources, result.Err()
}

func (s *SQLiteStore) originalInboxPage(ctx context.Context, q NotificationQuery) (NotificationPage, error) {
	result := NotificationPage{Notifications: []domain.Notification{}}
	limit := q.pageSize()
	size, open := limit+1+notificationPageSpare, []notificationRow{}
	var last contentCursor
	for read := 1; ; read++ {
		count := read == 1 && !q.SkipUnreadCount
		page, unread, sources, err := s.originalInboxRows(ctx, q, size, count)
		if err != nil {
			return result, err
		}
		unreadSources := len(sources)
		for _, row := range page {
			if row.judged {
				sources = append(sources, row.item)
			}
		}
		closed, err := q.Judge(ctx, sources)
		if err != nil {
			return result, err
		}
		if count {
			result.UnreadCount = unread
			for _, source := range sources[:unreadSources] {
				if !closed[source.ID] {
					result.UnreadCount++
				}
			}
		}
		for _, row := range page {
			if last = row.cursor; !row.judged || !closed[row.item.ID] {
				open = append(open, row)
			}
		}
		if len(open) > limit || len(page) < size {
			break
		}
		if read == notificationPageReads {
			result.HasMore, result.NextCursor = true, last.encode()
			break
		}
		q.Cursor, size = last.encode(), notificationPageStep
	}
	if len(open) > limit {
		open = open[:limit]
		result.HasMore, result.NextCursor = true, open[limit-1].cursor.encode()
	}
	for _, row := range open {
		result.Notifications = append(result.Notifications, row.item)
	}
	return result, s.currentNotificationActors(ctx, q.Workspace, result.Notifications)
}

const (
	inboxSizeProbe   = "LIMIT 1001"
	inboxOrderedPage = "CROSS JOIN LATERAL"
	inboxPageUnion   = " UNION ALL SELECT 0,n.id,n.created_at,"
)

type inboxStatements struct {
	probes, ordered, originals, combined int
}

func expectedInboxStatements(f scaleFixture, q NotificationQuery, ordered bool) inboxStatements {
	want := inboxStatements{originals: 1}
	if f.dialect == "postgres" && q.ID == "" && !q.PendingDesktop {
		want.probes = 1
		if ordered {
			want.ordered, want.originals = 1, 0
		}
	}
	if !q.SkipUnreadCount {
		want.combined = 1
	}
	return want
}

func (s *inboxStatements) observe(t *testing.T, query string) {
	if strings.Contains(query, inboxSizeProbe) {
		if *s != (inboxStatements{}) || !strings.Contains(query, "owner_id=?") ||
			!strings.Contains(query, "status") || !strings.Contains(query, "next_attempt_at") ||
			!strings.Contains(query, "ORDER BY n.created_at DESC,n.id DESC LIMIT 1001") ||
			strings.Count(query, "workspace_content_records") != 1 || strings.Contains(query, "data") || strings.Contains(query, "issue_records") {
			t.Fatalf("unexpected inbox probe: %s", query)
		}
		s.probes++
		return
	}
	if !strings.Contains(query, " AS listed,p.id") || strings.Contains(query, "OFFSET 1000") {
		t.Fatalf("unexpected inbox statement: %s", query)
	}
	if strings.Contains(query, inboxOrderedPage) {
		s.ordered++
	} else {
		s.originals++
	}
	s.combined += strings.Count(query, inboxPageUnion)
}

// Compare every binding. Only the two calls' current snooze cutoffs move.
func checkOriginalInboxSQL(t *testing.T, want inboxPageStatement, query string, args []any, start time.Time) {
	t.Helper()
	if query != want.query || len(args) != len(want.args) {
		t.Fatal("original inbox SQL or argument count changed")
	}
	parts := strings.Split(query, "?")
	for i, arg := range args {
		if reflect.DeepEqual(arg, want.args[i]) {
			continue
		}
		if strings.HasSuffix(parts[i], "n.next_attempt_at<=") {
			old, e1 := time.Parse(issueRecordTimestamp, fmt.Sprint(want.args[i]))
			now, e2 := time.Parse(issueRecordTimestamp, fmt.Sprint(arg))
			if e1 == nil && e2 == nil && !old.Before(start) && !now.Before(old) && !now.After(time.Now()) {
				continue
			}
		}
		t.Fatalf("original inbox argument %d changed", i)
	}
}

func compareInboxPage(t *testing.T, f scaleFixture, q NotificationQuery, ordered bool) NotificationPage {
	t.Helper()
	var budgets [][]string
	reference := q
	reference.Judge = func(ctx context.Context, rows []domain.Notification) (map[string]bool, error) {
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		slices.Sort(ids)
		budgets = append(budgets, ids)
		return q.Judge(ctx, rows)
	}
	start := time.Now()
	var original []inboxPageStatement
	refCtx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
		if strings.Contains(query, " AS listed,p.id") {
			original = append(original, inboxPageStatement{query, slices.Clone(args)})
		}
	})
	want, err := f.originalInboxPage(refCtx, reference)
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int64
	ctx := WithSQLTransactionCountForTesting(t.Context(), &starts)
	expected := expectedInboxStatements(f, q, ordered)
	var statements inboxStatements
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if !strings.Contains(query, "workspace_content_records") {
			return
		}
		if starts.Load() != int64(expected.probes) {
			t.Fatal("unexpected transaction count at inbox statement")
		}
		statements.observe(t, query)
		if strings.Contains(query, inboxSizeProbe) {
			return
		}
		if len(original) == 0 {
			t.Fatal("extra inbox page statement")
		}
		if !strings.Contains(query, inboxOrderedPage) {
			checkOriginalInboxSQL(t, original[0], query, args, start)
		}
		original = original[1:]
	})
	var reader *sqlTx
	judge := q.Judge
	q.Judge = func(ctx context.Context, rows []domain.Notification) (map[string]bool, error) {
		if statements != expected {
			t.Fatalf("%s: statements=%+v want=%+v", q.UserID, statements, expected)
		}
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		slices.Sort(ids)
		if len(budgets) == 0 || !slices.Equal(ids, budgets[0]) {
			t.Fatal("source checks differ from original page")
		}
		budgets = budgets[1:]
		tx, ok := heldWorkspaceReader(ctx, f.SQLiteStore, q.Workspace)
		if ok != (expected.probes > 0) || reader != nil && reader != tx {
			t.Fatal("unexpected reader during source check")
		}
		reader = tx
		if len(budgets) > 0 {
			expected.originals++ // Continue past hidden sources with the original statement.
		}
		return judge(ctx, rows)
	}
	got, err := f.QueryNotifications(ctx, q)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s cursor=%q: got %+v err=%v want %+v", q.UserID, q.Cursor, got, err, want)
	}
	if len(original) != 0 || len(budgets) != 0 || starts.Load() != int64(expected.probes) || statements != expected {
		t.Fatalf("transactions=%d statements=%+v want=%+v", starts.Load(), statements, expected)
	}
	return got
}

func TestInboxPageStatements(t *testing.T) {
	f := journalScaleDatabase(t)
	issues := issueSearchProjectionIssues(f.data, 1)
	if err := f.ImportIssues(t.Context(), f.data.Workspace.URLKey, issues); err != nil {
		t.Fatal(err)
	}
	// The first 90 keys yield exactly 15 of the 60 requested rows. A
	// cursor one row later in the ordering leaves only 14 eligible keys.
	items := badgeNotifications(f, issues, "ordered", 0, 1301)
	for i := 1101; i < 1286; i++ {
		items[i].ArchivedAt = &items[i].CreatedAt
	}
	base := seedBadgeInbox(t, f, issues[0].Team.ID, items[:1000])
	base.Limit = 49
	base.Judge = func(context.Context, []domain.Notification) (map[string]bool, error) { return nil, nil }
	t.Run("exactly-1000", func(t *testing.T) {
		compareInboxPage(t, f, base, false)
	})
	seedBadgeInbox(t, f, issues[0].Team.ID, items[1000:1001])
	t.Run("exactly-1001", func(t *testing.T) {
		compareInboxPage(t, f, base, true)
	})
	seedBadgeInbox(t, f, issues[0].Team.ID, items[1001:])
	t.Run("owner-filters", func(t *testing.T) {
		q := base
		q.Cursor = NotificationCursor(items[1286])
		q.IncludeArchived = true
		compareInboxPage(t, f, q, true)
		q.Cursor, q.IncludeArchived = "", false
		read := true
		q.Read = &read
		compareInboxPage(t, f, q, false)
		read = false
		compareInboxPage(t, f, q, true)
	})
	for _, tc := range []struct {
		name               string
		cursor, id         string
		desktop, skipCount bool
		ordered            bool
	}{
		{"desktop-poll", "", "", true, true, false},
		{"single-entry", "", items[0].ID, false, true, false},
		{"visible", NotificationCursor(items[1101]), "", false, true, true},
		{"visible-counted", NotificationCursor(items[1101]), "", false, false, true},
		{"archived", NotificationCursor(items[1286]), "", false, false, false},
		{"archived-skip-count", NotificationCursor(items[1286]), "", false, true, false},
		{"below-quarter", NotificationCursor(items[1300]), "", false, false, false},
		{"quarter", "", "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := base
			q.Cursor, q.ID, q.PendingDesktop, q.SkipUnreadCount = tc.cursor, tc.id, tc.desktop, tc.skipCount
			if q.ID != "" {
				q.Limit = 1
			}
			got := compareInboxPage(t, f, q, tc.ordered)
			if tc.name == "archived" && (got.UnreadCount != 1116 || len(got.Notifications) != q.Limit || got.Notifications[0].ID != items[1100].ID || !got.HasMore) {
				t.Fatalf("sparse page: unread=%d listed=%d more=%t", got.UnreadCount, len(got.Notifications), got.HasMore)
			}
		})
	}
	t.Run("snoozed-and-deleted", func(t *testing.T) {
		later := time.Now().UTC().Add(time.Hour)
		items[1300].SnoozedUntil = &later
		items[1299].DeletedAt = &items[1299].CreatedAt
		seedBadgeInbox(t, f, issues[0].Team.ID, items[1299:])
		q := base
		compareInboxPage(t, f, q, false)
		q.IncludeSnoozed = true
		compareInboxPage(t, f, q, false)
		q.IncludeDeleted = true
		compareInboxPage(t, f, q, true)
	})
}

func TestInboxPageDifferential(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	config.MaxOpenConns = 1
	f := openJournalScaleDatabase(t, config)
	issues := issueSearchProjectionIssues(f.data, 3)
	for i := 1; i < len(issues); i++ {
		issues[i].Team.ID = "private-inbox"
		issues[i].State.TeamID = issues[i].Team.ID
	}
	workspace := f.data.Workspace.URLKey
	if err := f.ImportIssues(t.Context(), workspace, issues); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role) VALUES(?,?,'user',?,'viewer')", workspace, issues[1].ID, "guest"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	later, earlier := now.Add(time.Hour), now.Add(-time.Hour)
	for _, role := range []string{"member", "guest", "admin"} {
		t.Run(role, func(t *testing.T) {
			items := badgeNotifications(f, issues, role, 12, 24)
			for i := range items {
				items[i].CreatedAt = items[i/4].UpdatedAt
				items[i].Actor.Name = "Old name"
			}
			items[35].ArchivedAt, items[34].DeletedAt = &earlier, &earlier
			items[33].SnoozedUntil, items[30].SnoozedUntil = &later, &earlier
			for i := 14; i < 26; i++ {
				items[i].IssueID, items[i].SourceType, items[i].SourceID = "", "project", "closed"
			}
			items[14].SourceID = "open"
			items[13].IssueID = "gone"
			q := seedBadgeInbox(t, f, issues[0].Team.ID, items)
			q.Limit = 3
			access := issueAccessFromPolicy(f.data, role, role)
			q.Issues = &access
			q.Judge = func(ctx context.Context, rows []domain.Notification) (map[string]bool, error) {
				closed := map[string]bool{}
				for _, n := range rows {
					if n.SourceID != "open" {
						closed[n.ID] = true
					}
				}
				return closed, nil
			}
			read, unread := true, false
			for _, amend := range []func(*NotificationQuery){
				func(*NotificationQuery) {},
				func(q *NotificationQuery) { q.Read = &read },
				func(q *NotificationQuery) { q.Read = &unread },
				func(q *NotificationQuery) { q.IncludeArchived = true },
				func(q *NotificationQuery) { q.IncludeDeleted = true },
				func(q *NotificationQuery) { q.IncludeSnoozed = true },
				func(q *NotificationQuery) {
					q.IncludeArchived, q.IncludeDeleted, q.IncludeSnoozed = true, true, true
					q.Limit = 50
				},
				func(q *NotificationQuery) { q.ID = items[9].ID; q.SkipUnreadCount = true },
				func(q *NotificationQuery) { q.PendingDesktop = true; q.SkipUnreadCount = true },
				func(q *NotificationQuery) {
					q.Issues = &IssueRecordAccess{Admin: true, ArchivedTeamIDs: []string{issues[1].Team.ID}}
				},
			} {
				page := q
				amend(&page)
				for i := 0; ; i++ {
					got := compareInboxPage(t, f, page, false)
					if !got.HasMore {
						break
					}
					if i >= len(items) || got.NextCursor == page.Cursor {
						t.Fatal("page did not advance")
					}
					page.Cursor = got.NextCursor
				}
			}
			// The cursor leaves only the original rows to probe.
			extra := badgeNotifications(f, issues, role, 1001, 0)[len(items):]
			seedBadgeInbox(t, f, issues[0].Team.ID, extra)
			q.Cursor = NotificationCursor(extra[0])
			full := q
			full.Limit = 50
			compareInboxPage(t, f, full, false)
			full.Cursor = ""
			compareInboxPage(t, f, full, true)
			t.Run("borrowed", func(t *testing.T) {
				want, err := f.originalInboxPage(t.Context(), q)
				if err != nil {
					t.Fatal(err)
				}
				tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: workspace, reader: tx})
				judge := q.Judge
				borrowed := q
				borrowed.Judge = func(ctx context.Context, sources []domain.Notification) (map[string]bool, error) {
					if reader, ok := heldWorkspaceReader(ctx, f.SQLiteStore, workspace); !ok || reader != tx {
						t.Fatal("source check replaced the caller's reader")
					}
					visible, err := f.VisibleIssueRecordIDs(ctx, IssueRecordQuery{Workspace: workspace, Access: q.Issues}, []string{issues[1].ID})
					if err != nil || role == "guest" && !visible[issues[1].ID] {
						t.Fatalf("shared issue lookup: %v, %v", visible, err)
					}
					return judge(ctx, sources)
				}
				if got, err := f.QueryNotifications(ctx, borrowed); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("borrowed page differs, err=%v", err)
				}
				var one int
				if err := tx.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
					t.Fatalf("caller lost its reader: %v", err)
				}
			})
			q.Cursor = "invalid"
			if _, err := f.QueryNotifications(t.Context(), q); !errors.Is(err, ErrIssueQuery) {
				t.Fatalf("invalid cursor: %v", err)
			}
			q.Cursor = ""
			q.Judge = func(context.Context, []domain.Notification) (map[string]bool, error) {
				return nil, ErrResourceAccessChanged
			}
			if _, err := f.QueryNotifications(t.Context(), q); !errors.Is(err, ErrResourceAccessChanged) {
				t.Fatalf("source recheck: %v", err)
			}
		})
	}
}
