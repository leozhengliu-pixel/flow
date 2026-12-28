package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestIssueIndexDeleteDifferential(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	var f scaleFixture
	if config.Driver == "mysql" {
		f = seedJournalScaleDatabase(t, openApplicationFixture(t, config))
	} else {
		f = openJournalScaleDatabase(t, config)
	}
	ws := f.data.Workspace.URLKey
	for _, spec := range []struct {
		table, fields string
		arity         int
	}{
		{"issue_search_documents", "issue_id,content", 1},
		{"issue_attachment_records", "issue_id,url_hash", 2},
		{"issue_label_records", "issue_id,label_id", 2},
		{"issue_subscriber_records", "issue_id,user_id", 2},
		{"issue_permission_records", "issue_id,subject_type,subject_id,role", 3},
		{"issue_identifier_aliases", "issue_id,identifier", 2},
		{"issue_attribute_records", "issue_id,field,value", 2},
	} {
		t.Run(spec.table, func(t *testing.T) {
			columns := strings.Split(spec.fields, ",")
			row := func(id, key string) []string {
				if spec.arity == 3 {
					return []string{id, "user", key, "viewer"}
				}
				if len(columns) == 3 {
					return []string{id, key, "value"}
				}
				return []string{id, key}
			}
			seed := [][]string{row("b", "x"), row("a", "y"), row("c", "z")}
			want := [][]string{row("c", "z")}
			if spec.arity > 1 {
				keep := [][]string{row("a", "x"), row("b", "y")}
				if spec.arity == 3 {
					keep = append(keep, []string{"a", "team", "y", "editor"})
				}
				seed = append(seed, keep...)
				want = append(want, keep...)
			}
			ids := []string{"b", "c", "a"}
			run := func(point bool) ([][]string, int, string) {
				ctx := t.Context()
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				syncRows := func(ctx context.Context, desired [][]string) {
					t.Helper()
					if err := syncIssueIndexRows(ctx, tx, ws, spec.table, columns, spec.arity, ids, desired); err != nil {
						t.Fatal(err)
					}
				}
				syncRows(ctx, seed)
				if point {
					ctx = WithSingleIssueIndexDeletesForTesting(ctx)
				}
				var deleted []any
				calls := 0
				observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					if strings.HasPrefix(q, "DELETE FROM "+spec.table+" ") {
						calls++
						if strings.Contains(strings.ToUpper(q), "SELECT") {
							t.Errorf("unexpected subquery: %s", q)
						}
						deleted = append(deleted, args...)
					}
				})
				before := tx.writtenBytes
				syncRows(observe, want)
				cost := tx.writtenBytes - before
				expect := 1
				if point {
					expect = 2
				}
				var keys []any
				for _, r := range [][]string{seed[1], seed[0]} {
					keys = append(keys, ws)
					for _, v := range r[:spec.arity] {
						keys = append(keys, v)
					}
				}
				if calls != expect || !reflect.DeepEqual(deleted, keys) {
					t.Fatalf("calls=%d keys=%v want %v", calls, deleted, keys)
				}
				rows, err := tx.QueryContext(ctx, "SELECT "+spec.fields+" FROM "+spec.table+" WHERE workspace_key=? ORDER BY "+spec.fields, ws)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var got [][]string
				for rows.Next() {
					values := make([]string, len(columns))
					dest := make([]any, len(columns))
					for i := range values {
						dest[i] = &values[i]
					}
					if err := rows.Scan(dest...); err != nil {
						t.Fatal(err)
					}
					got = append(got, values)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				epoch, err := readAuthzEpoch(ctx, tx, f.data.Workspace.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got, cost, epoch
			}
			before, oldCost, oldEpoch := run(true)
			after, cost, epoch := run(false)
			if epoch != oldEpoch {
				t.Fatal("authorization epoch differs from point deletes")
			}
			slices.SortFunc(want, slices.Compare[[]string])
			if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(after, want) || cost != oldCost {
				t.Fatalf("point rows=%v charge=%d grouped rows=%v charge=%d want=%v", before, oldCost, after, cost, want)
			}
		})
	}
	t.Run("identity", func(t *testing.T) {
		// Seed the retained key first. Only distinct owners can both
		// store "keep" under the table's primary key collation.
		for _, other := range []string{"Case", "cáse", "case "} {
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			syncRows := func(ids []string, rows [][]string) {
				if err := syncIssueIndexRows(t.Context(), tx, ws, "issue_subscriber_records", []string{"issue_id", "user_id"}, 2, ids, rows); err != nil {
					tx.Rollback()
					t.Fatal(err)
				}
			}
			syncRows([]string{"case", other}, [][]string{{"case", "drop1"}, {"case", "drop2"}, {other, "keep"}})
			if _, err := tx.ExecContext(t.Context(), "INSERT INTO issue_subscriber_records(workspace_key,issue_id,user_id) VALUES(?,?,?) ON CONFLICT DO NOTHING", ws, "case", "keep"); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			syncRows([]string{"case"}, nil)
			var id, user string
			var count int
			err = tx.QueryRowContext(t.Context(), "SELECT COUNT(*),MIN(issue_id),MIN(user_id) FROM issue_subscriber_records WHERE workspace_key=?", ws).Scan(&count, &id, &user)
			tx.Rollback()
			if err != nil || count != 1 || id != other || user != "keep" {
				t.Fatalf("retained %q/%q for %q: %v", id, user, other, err)
			}
		}
	})
	t.Run("label guard", func(t *testing.T) {
		ctx := t.Context()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := tombstoneIssueLabels(ctx, tx, ws, []string{"removed"}); err != nil {
			t.Fatal(err)
		}
		syncRows := func(rows [][]string) error {
			return syncIssueIndexRowsGuarded(ctx, tx, ws, "issue_label_records", []string{"issue_id", "label_id"}, 2, []string{"a"}, rows, issueIndexGuard{labelID: func(s string) string { return s }})
		}
		if err := syncRows([][]string{{"a", "x"}, {"a", "y"}}); err != nil {
			t.Fatal(err)
		}
		if err := syncRows([][]string{{"a", "removed"}}); !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("label guard: %v", err)
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_label_records WHERE workspace_key=? AND issue_id='a'", ws).Scan(&n); err != nil || n != 2 {
			t.Fatalf("prior labels=%d err=%v", n, err)
		}
	})
	t.Run("text and budget", func(t *testing.T) {
		ctx := t.Context()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var seed [][]string
		for i := range 200 {
			seed = append(seed, []string{"long", fmt.Sprintf("%03d", i) + strings.Repeat("界", 180)})
		}
		syncRows := func(ctx context.Context, desired [][]string) error {
			return syncIssueIndexRows(ctx, tx, ws, "issue_subscriber_records", []string{"issue_id", "user_id"}, 2, []string{"long"}, desired)
		}
		if err := syncRows(ctx, seed); err != nil {
			t.Fatal(err)
		}
		var calls, keys int
		observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if !strings.HasPrefix(q, "DELETE FROM issue_subscriber_records ") {
				return
			}
			size := len(q)
			for _, v := range args {
				size += len(v.(string))
			}
			if size > 64<<10 || len(args) > 600 || len(args)%3 != 0 {
				t.Errorf("bytes=%d arguments=%d", size, len(args))
			}
			calls++
			keys += len(args) / 3
		})
		before := tx.writtenBytes
		if err := syncRows(observe, nil); err != nil {
			t.Fatal(err)
		}
		if calls < 2 || keys != len(seed) {
			t.Fatalf("calls=%d keys=%d", calls, keys)
		}
		cost := tx.writtenBytes - before
		if err := syncRows(ctx, seed); err != nil {
			t.Fatal(err)
		}
		tx.maxTransactionBytes = tx.writtenBytes + cost - 1
		if err := syncRows(ctx, nil); !errors.Is(err, ErrTransactionWriteBudget) {
			t.Fatalf("budget: %v", err)
		}
	})
	if f.dialect != "sqlite" {
		t.Run("plans", func(t *testing.T) { checkIndexDeletePlan(t, f) })
	}
}

// Explain the delete emitted by the writer and take independent point locks
// on retained keys on both sides and in between while the delete is open.
func checkIndexDeletePlan(t *testing.T, f scaleFixture) {
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	issue := func(i int) string { return fmt.Sprintf("plan-%05d", i) }
	user := func(i int) string { return fmt.Sprintf("member-%03d", i) }
	var rows [][]string
	for i := range 20000 {
		rows = append(rows, []string{issue(i), user(i % 800)})
	}
	for i := range 800 {
		rows = append(rows, []string{"popular", user(i)})
	}
	for _, batch := range slices.Chunk(rows, 200) {
		var args []any
		for _, r := range batch {
			args = append(args, ws, r[0], r[1])
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO issue_subscriber_records(workspace_key,issue_id,user_id) VALUES "+strings.Repeat("(?,?,?),", len(batch)-1)+"(?,?,?)", args...); err != nil {
			t.Fatal(err)
		}
	}
	analysis, index := "ANALYZE issue_subscriber_records", "issue_subscriber_records_pkey"
	if f.dialect == "mysql" {
		analysis, index = "ANALYZE TABLE issue_subscriber_records", "PRIMARY"
	}
	if _, err := f.db.ExecContext(ctx, analysis); err != nil {
		t.Fatal(err)
	}
	for _, shape := range []string{"many issues", "one issue"} {
		t.Run(shape, func(t *testing.T) {
			var ids []string
			var keep, neighbours [][]string
			for i := range 200 {
				ids = append(ids, issue(10001+i*2))
			}
			for _, i := range []int{10000, 10200, 10400} {
				neighbours = append(neighbours, []string{issue(i), user(i % 800)})
			}
			if shape == "one issue" {
				ids = []string{"popular"}
				for i := range 800 {
					if i%2 == 0 || i >= 400 {
						keep = append(keep, []string{"popular", user(i)})
					}
				}
				neighbours = [][]string{keep[0], keep[100], keep[200]}
			}
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var statement string
			var values []any
			observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.HasPrefix(q, "DELETE FROM issue_subscriber_records ") {
					if statement != "" {
						t.Error("expected one group")
					}
					statement, values = q, slices.Clone(args)
				}
			})
			if err := syncIssueIndexRows(observe, tx, ws, "issue_subscriber_records", []string{"issue_id", "user_id"}, 2, ids, keep); err != nil {
				t.Fatal(err)
			}
			if len(values) != 600 {
				t.Fatalf("delete binds=%d", len(values))
			}
			scaleAssertPlan(t, f.SQLiteStore, statement, values, index)
			peer, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Rollback()
			for _, r := range neighbours {
				var n int
				if err := peer.QueryRowContext(ctx, "SELECT 1 FROM issue_subscriber_records WHERE workspace_key=? AND issue_id=? AND user_id=? FOR UPDATE NOWAIT", ws, r[0], r[1]).Scan(&n); err != nil || n != 1 {
					t.Fatalf("neighbour %v: %v", r, err)
				}
			}
		})
	}
}
