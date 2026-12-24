package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A coverage marker can change without moving the metadata revision. Exercise
// the final negative read independently of the transaction's initial checks.
func TestIssueDeleteRecheck(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	if err := f.store.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	session := f.ctx.Value(issueDeleteSessionKey{}).(issueDeleteSession)
	tx, err := f.store.db.BeginTx(ctx, f.store.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	source, err := f.store.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	owner := &ResourceRead{store: f.store}
	defer owner.Close()
	a := newSmallRecordAttempt(f.store, tx, owner, ws, source.Stamp(), source)
	id := f.selection.ID
	profile := &issueDeleteImage{deleting: map[string]bool{id: true}}
	data := domain.Bootstrap{Issues: []domain.Issue{{ID: id, Creator: f.data.Viewer}}}
	check := func(want error) {
		t.Helper()
		calls := 0
		observed := WithSQLStatementObserver(ctx, func(string) { calls++ })
		if err := session.standalone(observed, a, profile, data); !errors.Is(err, want) || calls != 2 {
			t.Fatalf("recheck err=%v want=%v statements=%d want=2", err, want, calls)
		}
	}
	check(nil)
	if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, ws); err != nil {
		t.Fatal(err)
	}
	check(ErrRecordJournalCoverage)
}

// Commit the first writer after the delete has sampled its base and counted
// the target, immediately before it obtains the target lock. No sleeps or
// polling are needed. The SQL observer runs before the query is dispatched.
func TestIssueDeleteRecheckPeer(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("SQLite reserves the writer before the first read")
	}
	for _, mode := range []string{"revision", "coverage", "comment", "child"} {
		t.Run(mode, func(t *testing.T) {
			f := newIssueDeleteFixture(t, nil)
			db, ws, id := f.store.db, f.data.Workspace.URLKey, f.selection.ID
			db.SetMaxOpenConns(2)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			tx, err := db.BeginTx(ctx, f.store.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var locked string
			if err := tx.QueryRowContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND id=? FOR SHARE`, ws, id).Scan(&locked); err != nil || locked != id {
				t.Fatalf("peer lock: %v", err)
			}
			now := time.Now().UTC()
			switch mode {
			case "revision":
				tx.queueCacheRevision(ws, cacheKindMetadata)
			case "coverage":
				if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, ws); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					cleanupCtx, finish := context.WithTimeout(context.Background(), 10*time.Second)
					defer finish()
					if _, err := db.ExecContext(cleanupCtx, "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws); err != nil {
						t.Error(err)
					}
				})
			case "comment":
				err = writeContentRecord(ctx, tx, ws, "comment", id, domain.Comment{ID: "peer-comment", Version: 1, User: f.data.Viewer, Body: "peer", CreatedAt: now})
			case "child":
				err = f.store.writeIssueRecord(ctx, tx, ws, domain.Issue{ID: "peer-child", Identifier: "PEER-9001", Number: 9001, Title: "peer", ParentID: &id, Version: 1, Creator: f.data.Viewer, Team: f.data.Teams[0], State: f.data.States[0], CreatedAt: now, UpdatedAt: now})
			}
			if err != nil {
				t.Fatal(err)
			}
			committed := false
			deleteCtx, stopDelete := context.WithTimeout(f.ctx, 10*time.Second)
			defer stopDelete()
			observed := WithSQLStatementObserver(deleteCtx, func(q string) {
				q = strings.Replace(q, " FORCE INDEX (PRIMARY)", "", 1)
				if committed || !strings.HasPrefix(q, "SELECT CASE WHEN ") || !strings.Contains(q, " FROM issue_records WHERE ") || !strings.HasSuffix(q, " FOR UPDATE") {
					return
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				committed = true
			})
			// Separate a stale first attempt from a successful refresh and retry.
			stop := errors.New("observed first attempt")
			var first error
			f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error {
				f.coordinated++
				err := run()
				if f.coordinated == 1 {
					first = err
					if mode == "revision" {
						return stop
					}
				}
				return err
			}))
			err = f.remove(observed, func(data *domain.Bootstrap) error {
				switch mode {
				case "comment":
					if !slices.ContainsFunc(data.Comments[id], func(c domain.Comment) bool { return c.ID == "peer-comment" && c.Body == "peer" }) {
						return errors.New("missing committed comment")
					}
				case "child":
					if !slices.ContainsFunc(data.Issues, func(i domain.Issue) bool { return i.ID == "peer-child" && i.ParentID != nil && *i.ParentID == id }) {
						return errors.New("missing committed child")
					}
					return stop
				default:
					return errors.New("callback used stale source")
				}
				return nil
			})
			if !committed {
				t.Fatalf("did not reach target lock: %v", err)
			}
			switch mode {
			case "revision":
				if !errors.Is(first, errMutationCopyStale) || !errors.Is(err, stop) {
					t.Fatalf("first=%v err=%v", first, err)
				}
				f.check(t, 0, 0)
			case "coverage":
				if !errors.Is(err, ErrRecordJournalCoverage) {
					t.Fatalf("coverage gap: %v", err)
				}
				f.check(t, 0, 0)
			case "comment":
				if err != nil {
					t.Fatal(err)
				}
				f.check(t, 1, 1)
				var n int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?`, ws, id).Scan(&n); err != nil || n != 0 {
					t.Fatalf("comments left=%d err=%v", n, err)
				}
			case "child":
				if !errors.Is(first, errIssueDeleteComplex) || !errors.Is(err, stop) {
					t.Fatalf("first=%v err=%v", first, err)
				}
				f.check(t, 1, 0)
			}
		})
	}
}

// SQLite reserves its only writer up front. Check the same read ordering on
// all dialects, including the callback boundary and the successful commit.
func TestIssueDeleteRecheckOrder(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	var steps []string
	ctx := WithSQLStatementObserver(f.ctx, func(q string) {
		if f.callbacks != 0 {
			return
		}
		q = strings.Replace(q, " FORCE INDEX (PRIMARY)", "", 1)
		switch {
		case strings.HasPrefix(q, "SELECT CASE WHEN ") && strings.Contains(q, ",collection_order,") && strings.Contains(q, " FROM issue_records WHERE workspace_key=? AND id IN "):
			if f.store.dialect != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE") {
				t.Error("unlocked target")
			}
			steps = append(steps, "target")
		case strings.HasPrefix(q, "SELECT id FROM issue_records WHERE workspace_key=? AND parent_id IN "):
			if f.store.dialect != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE NOWAIT") {
				t.Error("child probe must lock without waiting")
			}
			steps = append(steps, "children")
		case strings.Contains(q, "discussion_selection") && strings.Contains(q, "resource_id IN "):
			if len(steps) == 0 || steps[len(steps)-1] != "content" {
				steps = append(steps, "content")
			}
		case strings.HasPrefix(q, "SELECT 1 FROM issue_permission_records WHERE workspace_key=? AND issue_id=? LIMIT 1"):
			steps = append(steps, "permissions")
		case len(steps) > 0 && strings.HasPrefix(q, "SELECT "+metadataStampColumns) && strings.Contains(q, "record_journal_coverage"):
			steps = append(steps, "coverage")
		}
	})
	if err := f.remove(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(steps, []string{"target", "children", "content", "permissions", "coverage"}) {
		t.Fatalf("delete read order: %v", steps)
	}
	f.check(t, 1, 1)
}

func TestStandaloneIssueDeleteContentOrder(t *testing.T) {
	f := newIssueDeleteFixture(t, func(data *domain.Bootstrap) error {
		issue := data.Issues[len(data.Issues)-1]
		data.Notifications = []domain.Notification{{ID: "notice", RecipientID: data.Viewer.ID, IssueID: issue.ID, SourceID: issue.ID, CreatedAt: issue.CreatedAt}}
		data.NotificationDeliveries = []domain.NotificationDelivery{{ID: "outbound", NotificationID: "notice", RecipientID: data.Viewer.ID, CreatedAt: issue.CreatedAt}}
		return nil
	})
	ws := f.data.Workspace.URLKey
	var locks []string
	var standalone, deleted bool
	ctx := WithSQLStatementArgsObserverForTesting(f.ctx, func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT 1 FROM issue_permission_records WHERE workspace_key=? AND issue_id=? LIMIT 1") {
			standalone = true
		}
		if !deleted && strings.HasPrefix(q, "SELECT id FROM workspace_content_records") && strings.HasSuffix(q, "FOR UPDATE") && len(args) >= 2 {
			locks = append(locks, args[1].(string))
		}
		if strings.HasPrefix(q, "DELETE FROM issue_") || strings.HasPrefix(q, "DELETE FROM workspace_content_records") {
			deleted = true
		}
	})
	remove := func() error {
		return f.remove(ctx, func(data *domain.Bootstrap) error {
			if len(data.Notifications) != 1 || len(data.NotificationDeliveries) != 1 {
				return errors.New("expected both the notification and its delivery")
			}
			data.Notifications, data.NotificationDeliveries = nil, nil
			return nil
		})
	}
	if f.store.dialect == "sqlite" {
		if err := remove(); err != nil {
			t.Fatal(err)
		}
	} else {
		const row = "SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?"
		requireLockOrder(t, scaleFixture{SQLiteStore: f.store, data: f.data},
			rowLock{row, []any{ws, "delivery", "", "outbound"}},
			rowLock{row, []any{ws, "notification", f.selection.ID, "notice"}}, remove)
		if !slices.Equal(locks, []string{"activity", "comment", "delivery", "notification"}) {
			t.Fatalf("content locks before deletion = %v", locks)
		}
	}
	if !standalone || !deleted || f.coordinated != 1 {
		t.Fatalf("standalone=%t deleted=%t attempts=%d", standalone, deleted, f.coordinated)
	}
	f.check(t, 1, 1)
}
