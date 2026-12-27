package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Keep the original statement and its paging loop independent of the key
// window, including the spare rows and the upper bound on source checks.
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
	inboxSizeProbe = "LIMIT 1 OFFSET 1000"
	inboxUnread    = "SELECT 0,n.id,n.created_at,"
	inboxPageUnion = " UNION ALL " + inboxUnread
)

type inboxStatements struct {
	probes, windows, originals int
	combined, separate         int
}

func expectedInboxStatements(f scaleFixture, q NotificationQuery, entries, windows, fallback int) inboxStatements {
	want := inboxStatements{originals: 1}
	if f.dialect != "sqlite" && q.ID == "" && !q.PendingDesktop {
		want.probes = 1
		if entries > 1000 {
			want.windows, want.originals = windows, fallback
		}
	}
	return want.withUnread(q)
}

func (s inboxStatements) withUnread(q NotificationQuery) inboxStatements {
	if !q.SkipUnreadCount {
		if s.originals > 0 {
			s.combined = 1
		} else {
			s.separate = 1
		}
	}
	return s
}

func (s inboxStatements) transactions() int64 {
	if s.windows > 0 {
		return 1
	}
	return 0
}

func (s *inboxStatements) observe(t *testing.T, query string) {
	unread := strings.Count(query, inboxUnread)
	switch {
	case strings.Contains(query, inboxSizeProbe):
		if *s != (inboxStatements{}) || unread != 0 || !strings.Contains(query, "owner_id=?") ||
			!strings.Contains(query, "status") || !strings.Contains(query, "next_attempt_at") ||
			!strings.Contains(query, "COUNT(*) FROM (SELECT") || !strings.Contains(query, "ORDER BY n.created_at DESC,n.id DESC LIMIT ?") ||
			strings.Contains(query, "data") || strings.Contains(query, "issue_records") {
			t.Fatalf("unexpected inbox size query: %s", query)
		}
		s.probes++
	case strings.Contains(query, "ORDER BY k.created_at"):
		if unread != 0 || s.separate != 0 || s.originals != 0 {
			t.Fatal("expected a page window before counting unread")
		}
		s.windows++
	case strings.Contains(query, " AS listed,p.id"):
		if unread != 0 && (unread != 1 || s.originals != 0 || !strings.Contains(query, inboxPageUnion)) {
			t.Fatal("unexpected unread branch in original statement")
		}
		s.combined += unread
		s.originals++
	case unread == 1 && s.windows > 0 && s.originals == 0:
		s.separate++
	default:
		t.Fatalf("unexpected inbox statement: %s", query)
	}
}

func compareInboxPage(t *testing.T, f scaleFixture, q NotificationQuery, entries, windows, fallback int) NotificationPage {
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
	want, err := f.originalInboxPage(t.Context(), reference)
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int64
	ctx := WithSQLTransactionCountForTesting(t.Context(), &starts)
	expected := expectedInboxStatements(f, q, entries, windows, fallback)
	var statements inboxStatements
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "workspace_content_records") {
			statements.observe(t, query)
		}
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
		if ok != (expected.windows > 0) || reader != nil && reader != tx {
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
	if len(budgets) != 0 || starts.Load() != expected.transactions() || statements != expected {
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
	items := badgeNotifications(f, issues, "windows", 0, 1001)
	for i := 801; i < 986; i++ {
		items[i].ArchivedAt = &items[i].CreatedAt
	}
	base := seedBadgeInbox(t, f, issues[0].Team.ID, items[:1000])
	base.Limit = 49
	base.Judge = func(context.Context, []domain.Notification) (map[string]bool, error) { return nil, nil }
	t.Run("exactly-1000", func(t *testing.T) {
		compareInboxPage(t, f, base, 1000, 0, 1)
	})
	seedBadgeInbox(t, f, issues[0].Team.ID, items[1000:])
	t.Run("owner-filters", func(t *testing.T) {
		q := base
		q.Cursor = NotificationCursor(items[986])
		q.IncludeArchived = true
		compareInboxPage(t, f, q, len(items), 1, 0)
		q.Cursor, q.IncludeArchived = "", false
		read := true
		q.Read = &read
		compareInboxPage(t, f, q, len(items), 0, 1)
		read = false
		compareInboxPage(t, f, q, len(items), 1, 1)
	})
	for _, tc := range []struct {
		name               string
		cursor, id         string
		desktop, skipCount bool
		windows, originals int
	}{
		{"desktop-poll", "", "", true, true, 0, 1},
		{"single-entry", "", items[0].ID, false, true, 0, 1},
		{"visible", NotificationCursor(items[801]), "", false, true, 1, 0},
		{"visible-counted", NotificationCursor(items[801]), "", false, false, 1, 0},
		{"archived", NotificationCursor(items[986]), "", false, false, 0, 1},
		{"archived-skip-count", NotificationCursor(items[986]), "", false, true, 0, 1},
		{"below-quarter", NotificationCursor(items[1000]), "", false, false, 0, 1},
		{"quarter", "", "", false, false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := base
			q.Cursor, q.ID, q.PendingDesktop, q.SkipUnreadCount = tc.cursor, tc.id, tc.desktop, tc.skipCount
			if q.ID != "" {
				q.Limit = 1
			}
			got := compareInboxPage(t, f, q, len(items), tc.windows, tc.originals)
			if tc.name == "archived" && (got.UnreadCount != 816 || len(got.Notifications) != q.Limit || got.Notifications[0].ID != items[800].ID || !got.HasMore) {
				t.Fatalf("sparse page: unread=%d listed=%d more=%t", got.UnreadCount, len(got.Notifications), got.HasMore)
			}
		})
	}
	t.Run("snoozed-and-deleted", func(t *testing.T) {
		later := time.Now().UTC().Add(time.Hour)
		items[1000].SnoozedUntil = &later
		items[999].DeletedAt = &items[999].CreatedAt
		seedBadgeInbox(t, f, issues[0].Team.ID, items[999:])
		q := base
		compareInboxPage(t, f, q, len(items), 0, 1)
		q.IncludeSnoozed = true
		compareInboxPage(t, f, q, len(items), 0, 1)
		q.IncludeDeleted = true
		compareInboxPage(t, f, q, len(items), 1, 1)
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
					got := compareInboxPage(t, f, page, len(items), 0, 1)
					if !got.HasMore {
						break
					}
					if i >= len(items) || got.NextCursor == page.Cursor {
						t.Fatal("page did not advance")
					}
					page.Cursor = got.NextCursor
				}
			}
			// Keep the same page and unread rows when the owner crosses the threshold.
			extra := badgeNotifications(f, issues, role, 1001, 0)[len(items):]
			seedBadgeInbox(t, f, issues[0].Team.ID, extra)
			q.Cursor = NotificationCursor(extra[0])
			full := q
			full.Limit = 50
			compareInboxPage(t, f, full, len(items)+len(extra), 1, 0)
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
