package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueIndexDeleteDifferential(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	var f scaleFixture
	if config.Driver == "mysql" {
		t.Run("automatic permission capture", func(t *testing.T) {
			checkIndexPermissionCapture(t, journalScaleDatabase(t))
		})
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
			// The two stale keys are known from the seed, independent of the diff.
			var keys []any
			for _, row := range [][]string{seed[1], seed[0]} {
				keys = append(keys, ws)
				for _, value := range row[:spec.arity] {
					keys = append(keys, value)
				}
			}
			predicate := "workspace_key=?"
			for _, column := range columns[:spec.arity] {
				predicate += " AND " + column + "=?"
			}
			single := "DELETE FROM " + spec.table + " WHERE " + predicate
			run := func(point bool) ([]string, int, string) {
				ctx := t.Context()
				tx := projectFixtureTx(t, f)
				defer tx.Rollback()
				if err := syncIssueIndexRows(ctx, tx, ws, spec.table, columns, spec.arity, ids, seed); err != nil {
					t.Fatal(err)
				}
				expect := 1
				if point || spec.table == "issue_permission_records" {
					expect = 2
				}
				var deleted []any
				calls := 0
				observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					if strings.HasPrefix(q, "DELETE FROM "+spec.table+" ") {
						calls++
						if strings.Contains(strings.ToUpper(q), "SELECT") || expect == 2 && q != single {
							t.Errorf("unexpected delete: %s", q)
						}
						deleted = append(deleted, args...)
					}
				})
				before := tx.writtenBytes
				if point {
					for args := range slices.Chunk(keys, spec.arity+1) {
						if _, err := tx.ExecContext(observe, single, args...); err != nil {
							t.Fatal(err)
						}
					}
				} else if err := syncIssueIndexRows(observe, tx, ws, spec.table, columns, spec.arity, ids, want); err != nil {
					t.Fatal(err)
				}
				cost := tx.writtenBytes - before
				if calls != expect || !reflect.DeepEqual(deleted, keys) {
					t.Fatalf("calls=%d want %d keys=%v want %v", calls, expect, deleted, keys)
				}
				got, err := sharedLookupRead(ctx, tx, "SELECT "+spec.fields+" FROM "+spec.table+" WHERE workspace_key=? ORDER BY "+spec.fields, []any{ws})
				if err != nil {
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
			if !slices.Equal(before, after) || !slices.Equal(after, slices.Concat(want...)) || cost != oldCost {
				t.Fatalf("point rows=%v charge=%d writer rows=%v charge=%d want=%v", before, oldCost, after, cost, want)
			}
		})
	}
	t.Run("identity", func(t *testing.T) {
		for _, owner := range [][2]string{{ws, "Case"}, {ws, "cáse"}, {ws, "case "}, {strings.ToUpper(ws), "case"}, {ws + " ", "case"}} {
			base := indexOwnerOutcome(t, f, owner, true)
			got := indexOwnerOutcome(t, f, owner, false)
			if !reflect.DeepEqual(got, base) {
				t.Fatalf("owner %q: grouped %v, base %v", owner, got, base)
			}
		}
	})
	t.Run("label guard", func(t *testing.T) {
		ctx, tx := t.Context(), beginFenceTx(t, f.SQLiteStore)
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
		ctx, tx := t.Context(), beginFenceTx(t, f.SQLiteStore)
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
		if calls < 2 || calls >= len(seed) || keys != len(seed) {
			t.Fatalf("calls=%d keys=%d", calls, keys)
		}
		cost := 0
		for _, key := range seed {
			cost += len("DELETE FROM issue_subscriber_records WHERE workspace_key=? AND issue_id=? AND user_id=?") + len(ws) + len(key[0]) + len(key[1])
		}
		if tx.writtenBytes-before != cost {
			t.Fatalf("charged %d, want %d", tx.writtenBytes-before, cost)
		}
		if err := syncRows(ctx, seed); err != nil {
			t.Fatal(err)
		}
		original := tx.maxTransactionBytes
		tx.maxTransactionBytes = tx.writtenBytes + cost
		if err := syncRows(ctx, nil); err != nil || tx.writtenBytes != tx.maxTransactionBytes {
			t.Fatalf("exact point allowance: %d/%d %v", tx.writtenBytes, tx.maxTransactionBytes, err)
		}
		tx.maxTransactionBytes = original
		if err := syncRows(ctx, seed); err != nil {
			t.Fatal(err)
		}
		tx.maxTransactionBytes = tx.writtenBytes + cost - 1
		if err := syncRows(ctx, nil); !errors.Is(err, ErrTransactionWriteBudget) {
			t.Fatalf("budget: %v", err)
		}
	})
	if f.dialect == "mysql" {
		t.Run("packet limits", func(t *testing.T) { checkIndexDeletePackets(t, f) })
		t.Run("application permission capture", func(t *testing.T) { checkIndexPermissionCapture(t, f) })
	}
	if f.dialect == "sqlite" {
		t.Run("attachment promotion", checkIndexDeletePromotion)
	}
	t.Run("plans", func(t *testing.T) { checkIndexDeletePlan(t, f) })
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
	for batch := range slices.Chunk(rows, 200) {
		var args []any
		for _, r := range batch {
			args = append(args, ws, r[0], r[1])
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO issue_subscriber_records(workspace_key,issue_id,user_id) VALUES "+strings.Repeat("(?,?,?),", len(batch)-1)+"(?,?,?)", args...); err != nil {
			t.Fatal(err)
		}
	}
	tables := []string{"issue_subscriber_records"}
	analyze := "ANALYZE "
	if f.dialect == "mysql" {
		analyze = "ANALYZE TABLE "
		tables = append(tables, "issue_permission_records")
		if _, err := f.db.ExecContext(ctx, `INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role)
			SELECT workspace_key,issue_id,'user',user_id,'viewer' FROM issue_subscriber_records
			WHERE workspace_key=? AND (issue_id BETWEEN 'plan-10000' AND 'plan-14999' OR issue_id='popular')`, ws); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range tables {
		if _, err := f.db.ExecContext(ctx, analyze+table); err != nil {
			t.Fatal(err)
		}
		for _, width := range []int{2, 200} {
			for _, shape := range []string{"many issues", "one issue"} {
				var ids []string
				var keep, neighbours [][]string
				for i := range width {
					ids = append(ids, issue(10001+i*2))
				}
				for _, i := range []int{10000, 10000 + width, 10000 + 2*width} {
					neighbours = append(neighbours, []string{issue(i), user(i % 800)})
				}
				if shape == "one issue" {
					ids = []string{"popular"}
					for i := range 800 {
						if i%2 == 0 || i >= 2*width {
							keep = append(keep, []string{"popular", user(i)})
						}
					}
					neighbours = [][]string{keep[0], keep[width/2], keep[width]}
				}
				run := func(t *testing.T, opts *sql.TxOptions) {
					checkIndexDeleteRange(t, f, opts, table, width, ids, keep, neighbours)
				}
				name := fmt.Sprintf("%s/%s/%d", table, shape, width)
				t.Run(name+"/write", func(t *testing.T) { run(t, f.recordTxOptions()) })
				if f.dialect != "sqlite" {
					t.Run(name+"/repeatable", func(t *testing.T) { run(t, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}) })
				}
			}
		}
	}
}

func checkIndexDeleteRange(t *testing.T, f scaleFixture, opts *sql.TxOptions, table string, width int, ids []string, keep, neighbours [][]string) {
	ws := f.data.Workspace.URLKey
	columns := []string{"issue_id", "user_id"}
	arity := 2
	if table == "issue_permission_records" {
		columns = []string{"issue_id", "subject_type", "subject_id", "role"}
		arity = 3
		keep = slices.Clone(keep)
		for i, r := range keep {
			keep[i] = []string{r[0], "user", r[1], "viewer"}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var peer *sqlTx
	lockQuery := "SELECT 1 FROM " + table + " WHERE workspace_key=? AND issue_id=? AND " + columns[arity-1] + "=?"
	if arity == 3 {
		lockQuery += " AND subject_type='user'"
	}
	lock := func(id, subject string) error {
		var n int
		return peer.QueryRowContext(ctx, lockQuery+" FOR UPDATE NOWAIT", ws, id, subject).Scan(&n)
	}
	if f.dialect != "sqlite" {
		peer, err = f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Rollback()
		if err := lock(neighbours[0][0], neighbours[0][1]); err != nil {
			t.Fatal(err)
		}
	}
	index := table + "_pkey"
	if f.dialect == "mysql" {
		index = "PRIMARY"
	}
	explain := func(q string, args []any) {
		t.Helper()
		if f.dialect == "sqlite" {
			lines, err := sharedLookupRead(ctx, tx, "EXPLAIN QUERY PLAN "+q, args)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(lines)
			for _, line := range lines {
				if strings.HasPrefix(line, "SEARCH "+table+" ") && strings.Contains(line, "workspace_key=?") &&
					strings.Contains(line, "issue_id=?") && strings.Contains(line, "user_id=?") {
					return
				}
			}
			t.Fatal("expected a composite key search of the target")
		}
		if f.dialect == "postgres" && table == "issue_subscriber_records" {
			checkPostgresSubscriberDeletePlan(t, ctx, tx, ws, q, args, len(keep))
			return
		}
		plan := scaleAssertServerPlan(t, f.SQLiteStore, tx, q, args, index)
		if f.dialect == "mysql" {
			var parts []any
			visitPlanNodes(plan, func(node map[string]any) {
				if node["table_name"] == table && node["key"] == index {
					parts, _ = node["used_key_parts"].([]any)
				}
			})
			if len(parts) != arity+1 {
				t.Fatalf("expected full primary key for %s, got %v", table, parts)
			}
		}
	}
	// Explain the first instance of each shape while the target still exists.
	var values, captured []any
	deletes, reads := 0, 0
	observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.Contains(q, " FROM issue_permission_records WHERE ") && strings.HasSuffix(q, " FOR UPDATE") {
			if reads == 0 {
				explain(q, args)
			}
			reads++
			captured = append(captured, args...)
		}
		if strings.HasPrefix(q, "DELETE FROM "+table+" ") {
			if deletes == 0 {
				explain(q, args)
			}
			deletes++
			values = append(values, args...)
		}
	})
	if err := syncIssueIndexRows(observe, tx, ws, table, columns, arity, ids, keep); err != nil {
		t.Fatal(err)
	}
	want := 1
	if table == "issue_permission_records" {
		want = width
		if reads != width || !reflect.DeepEqual(captured, values) {
			t.Fatalf("permission point reads=%d, expected the %d delete keys", reads, width)
		}
	}
	if deletes != want || len(values) != width*(arity+1) {
		t.Fatalf("deletes=%d want=%d binds=%d", deletes, want, len(values))
	}
	if f.dialect == "postgres" && table == "issue_subscriber_records" {
		// Check the exact surviving keys independently of the planner's predicates.
		where, args := bindList("issue_id", ids)
		got, err := sharedLookupRead(ctx, tx, "SELECT issue_id,user_id FROM issue_subscriber_records WHERE workspace_key=? AND "+where+" ORDER BY issue_id,user_id", append([]any{ws}, args...))
		if err != nil || !slices.Equal(got, slices.Concat(keep...)) {
			t.Fatalf("retained subscriber keys=%d want=%d: %v", len(got)/2, len(keep), err)
		}
	}
	if f.dialect == "sqlite" {
		return
	}
	for _, r := range neighbours {
		if err := lock(r[0], r[1]); err != nil {
			t.Fatalf("neighbour %v: %v", r, err)
		}
	}
	if arity == 2 {
		if _, err := peer.ExecContext(ctx, "INSERT INTO issue_subscriber_records(workspace_key,issue_id,user_id) VALUES(?,?,?)", ws, neighbours[1][0], neighbours[1][1]+"-gap"); err != nil {
			t.Fatalf("gap insert: %v", err)
		}
	}
	err = lock(values[1].(string), values[arity].(string))
	if code := DatabaseErrorCode(err); code != "mysql_3572" && code != "postgres_55P03" {
		t.Fatalf("expected selected row locked, got %v", err)
	}
}

func checkPostgresSubscriberDeletePlan(t *testing.T, ctx context.Context, tx *sqlTx, ws, q string, args []any, retained int) {
	t.Helper()
	// ANALYZE reports rows discarded by filters. Undo its delete and locks
	// before the writer runs the statement for the peer lock checks.
	if _, err := tx.ExecContext(ctx, "SAVEPOINT subscriber_plan"); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+q, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT subscriber_plan"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT subscriber_plan"); err != nil {
		t.Fatal(err)
	}
	var plan any
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	t.Log(string(raw))

	for key := range slices.Chunk(args, 3) {
		if len(key) != 3 || key[0] != ws {
			t.Fatalf("unexpected subscriber key: %v", key)
		}
	}
	// A single issue can use one index range and filter its retained
	// subscribers. In the many-issue fixture every selected issue has
	// exactly one subscriber, so there are no retained rows to discard.
	var matched, discarded float64
	indexed := false
	visitPlanNodes(plan, func(node map[string]any) {
		kind, _ := node["Node Type"].(string)
		if strings.Contains(kind, "Seq Scan") || strings.Contains(kind, "Sort") || node["Relation Name"] == "workspace_metadata_records" {
			t.Fatalf("unexpected %s on %v", kind, node["Relation Name"])
		}
		removed, _ := node["Rows Removed by Filter"].(float64)
		rechecked, _ := node["Rows Removed by Index Recheck"].(float64)
		loops, _ := node["Actual Loops"].(float64)
		discarded += (removed + rechecked) * loops
		if node["Relation Name"] == "issue_subscriber_records" && strings.Contains(kind, "Scan") {
			rows, _ := node["Actual Rows"].(float64)
			matched += rows * loops
		}
		index, ok := node["Index Name"].(string)
		if !ok && !strings.Contains(kind, "Index") {
			return
		}
		if index != "issue_subscriber_records_pkey" && index != "issue_subscribers_user_idx" {
			t.Fatalf("unexpected subscriber index %q on %s", index, kind)
		}
		cond, _ := node["Index Cond"].(string)
		if cond == "" {
			t.Fatalf("unbounded subscriber index scan on %s", index)
		}
		indexed = true
	})
	if !indexed || matched != float64(len(args)/3) || discarded > float64(retained) {
		t.Fatalf("subscriber index=%t matched=%g want=%d discarded=%g limit=%d", indexed, matched, len(args)/3, discarded, retained)
	}
}

// The point control uses the original unfiltered owner lookup independently
// of the writer. The database decides which spellings compare equal.
func indexOwnerOutcome(t *testing.T, f scaleFixture, owner [2]string, base bool) []any {
	t.Helper()
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	tx := projectFixtureTx(t, f)
	defer tx.Rollback()
	issue := domain.Issue{ID: "case", Identifier: "INDEX-1", Number: 1, Title: "Index", Version: 1, Creator: f.data.Viewer, Team: f.data.Teams[0], State: f.data.States[0]}
	if err := f.writeIssueRecord(ctx, tx, ws, issue); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(q string, args ...any) []string {
		t.Helper()
		got, err := sharedLookupRead(ctx, tx, q, args)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Include a shared suffix where both physical tuples fit.
	for _, key := range [][3]string{{owner[0], owner[1], "shared"}, {ws, "case", "shared"}, {ws, "case", "first"}, {ws, "case", "second"}, {owner[0], owner[1], "other"}} {
		exec("INSERT INTO issue_subscriber_records(workspace_key,issue_id,user_id) VALUES(?,?,?) ON CONFLICT DO NOTHING", key[0], key[1], key[2])
	}
	exec("INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role) VALUES(?,?,'user','reader','viewer')", owner[0], owner[1])
	if base {
		keys := read("SELECT issue_id,user_id FROM issue_subscriber_records WHERE workspace_key=? AND issue_id IN (?)", ws, "case")
		for pair := range slices.Chunk(keys, 2) {
			exec("DELETE FROM issue_subscriber_records WHERE workspace_key=? AND issue_id=? AND user_id=?", ws, pair[0], pair[1])
		}
		for _, id := range read("SELECT issue_id FROM issue_permission_records WHERE workspace_key=? AND issue_id IN (?)", ws, "case") {
			exec("DELETE FROM issue_permission_records WHERE workspace_key=? AND issue_id=? AND subject_type=? AND subject_id=?", ws, id, "user", "reader")
		}
	} else if err := syncIssueIndexes(ctx, tx, ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	epoch, err := readAuthzEpoch(ctx, tx, f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	return []any{
		epoch,
		read("SELECT user_id FROM issue_subscriber_records WHERE workspace_key IN (?,?) ORDER BY issue_id,user_id", ws, owner[0]),
		read("SELECT issue_id FROM issue_permission_records WHERE workspace_key IN (?,?)", ws, owner[0]),
		read("SELECT p.subject_id FROM issue_records i JOIN issue_permission_records p ON p.issue_id=i.id AND p.workspace_key=i.workspace_key WHERE i.workspace_key=? AND i.id=?", ws, "case"),
		read("SELECT record_key FROM record_journal_dirty WHERE tx_id=? AND field='@authz' ORDER BY record_key", tx.journalToken),
	}
}

func checkIndexDeletePromotion(t *testing.T) {
	f := typedAttachmentSeed(t, 1)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	var seq int
	var name, path, mode string
	if err := f.db.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode=%q err=%v", mode, err)
	}
	peer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	// Reproduce the point transaction for this one-issue migration page.
	pointStep := func(ctx context.Context) error {
		tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		id := f.ids[0]
		hashes, err := queryStrings(ctx, tx, "SELECT url_hash FROM issue_attachment_records WHERE workspace_key=? AND issue_id=? ORDER BY url_hash", ws, id)
		if err != nil {
			return err
		}
		for _, hash := range hashes {
			if _, err := tx.ExecContext(ctx, "DELETE FROM issue_attachment_records WHERE workspace_key=? AND issue_id=? AND url_hash=?", ws, id, hash); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO issue_attachment_records(workspace_key,issue_id,url_hash) VALUES(?,?,?)", ws, id, attachmentKey("https://example.test/0")); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE issue_attachment_migrations SET last_id=?,complete=1 WHERE workspace_key=?", id, ws); err != nil {
			return err
		}
		return tx.Commit()
	}
	var point typedAttachmentOutcome
	for _, single := range []bool{true, false} {
		f.reset(t)
		if _, err := f.db.ExecContext(ctx, "INSERT INTO issue_attachment_records(workspace_key,issue_id,url_hash) VALUES(?,?,?)", ws, f.ids[0], attachmentKey("second")); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO issue_attachment_migrations(workspace_key,last_id,complete) VALUES(?,'',0)", ws); err != nil {
			t.Fatal(err)
		}
		before := f.outcome(t)
		before.Rows["sw16-owned-orphan"] = []string{attachmentKey("peer")}
		attempts, deletes := 0, 0
		work := WithSQLStatementObserver(ctx, func(q string) {
			if !strings.HasPrefix(q, "DELETE FROM issue_attachment_records ") {
				return
			}
			deletes++
			if deletes == 1 {
				// Both stale hashes have been read, and no migration write has run.
				if _, err := peer.ExecContext(ctx, "UPDATE issue_attachment_records SET url_hash=? WHERE workspace_key=? AND issue_id=?", attachmentKey("peer"), ws, "sw16-owned-orphan"); err != nil {
					t.Fatal(err)
				}
			}
		})
		step, want := f.probe.migrateTypedAttachmentIndex, 2
		if single {
			step, want = pointStep, 3
		}
		err := mutationAttempts(work, 2, func(ctx context.Context) error {
			attempts++
			err := step(ctx)
			if attempts == 1 {
				if !errors.Is(err, ErrConcurrentWrite) || DatabaseErrorCode(err) != "sqlite_517" {
					t.Fatalf("point=%t first write: %v", single, err)
				}
				if !reflect.DeepEqual(f.outcome(t), before) {
					t.Fatal("failed migration advanced checkpoint or changed hashes")
				}
			}
			return err
		}, nil)
		if err != nil || attempts != 2 || deletes != want {
			t.Fatalf("point=%t attempts=%d deletes=%d err=%v", single, attempts, deletes, err)
		}
		got := f.outcome(t)
		if single {
			point = got
		}
		if !reflect.DeepEqual(got, point) || got.Complete != 1 || got.Last != f.ids[0] || !slices.Equal(got.Rows[f.ids[0]], []string{attachmentKey("https://example.test/0")}) {
			t.Fatalf("retry outcome: %+v", got)
		}
		f.clean(t)
	}
}

// Check the change visible to the next transaction in each capture mode.
func checkIndexPermissionCapture(t *testing.T, f scaleFixture) {
	t.Helper()
	ctx, ws := t.Context(), f.data.Workspace
	t.Logf("capture=%s triggers=%t", f.RecordJournalCapture(), f.db.captureTriggers.Load())
	epoch := func(tx *sqlTx) int64 {
		var n int64
		if err := tx.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", ws.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ids := []string{"a", "a\x00user\x00b"}
	insert := func(tx *sqlTx, id, subject string) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role) VALUES(?,?,'user',?,'viewer')", ws.URLKey, id, subject); err != nil {
			t.Fatal(err)
		}
	}
	run := func(point bool) int64 {
		t.Helper()
		seed := projectFixtureTx(t, f)
		defer seed.Rollback()
		insert(seed, ids[0], "b\x00user\x00c")
		insert(seed, ids[1], "c")
		insert(seed, ids[0], "second")
		if point {
			insert(seed, ids[0], "keep")
		}
		if err := seed.Commit(); err != nil {
			t.Fatal(err)
		}
		head := scaleHead(t, f)
		tx := projectFixtureTx(t, f)
		defer tx.Rollback()
		before := epoch(tx)
		deletes := 0
		work := WithSQLStatementObserver(ctx, func(q string) {
			if q == "SELECT @@SESSION.max_allowed_packet" {
				t.Error("permission deletes probed the packet limit")
			}
			if strings.HasPrefix(q, "DELETE FROM issue_permission_records ") {
				deletes++
			}
		})
		if point {
			for _, key := range [][2]string{{ids[0], "b\x00user\x00c"}, {ids[0], "second"}, {ids[1], "c"}} {
				if _, err := tx.ExecContext(work, "DELETE FROM issue_permission_records WHERE workspace_key=? AND issue_id=? AND subject_type=? AND subject_id=?", ws.URLKey, key[0], "user", key[1]); err != nil {
					t.Fatal(err)
				}
			}
		} else if err := syncIssueIndexRows(work, tx, ws.URLKey, "issue_permission_records", []string{"issue_id", "subject_type", "subject_id", "role"}, 3, ids, [][]string{{ids[0], "user", "keep", "viewer"}}); err != nil {
			t.Fatal(err)
		}
		step := epoch(tx) - before
		dirty, err := queryStrings(ctx, tx, "SELECT record_key FROM record_journal_dirty WHERE tx_id=? AND workspace_key=? AND field='@authz'", tx.journalToken, ws.URLKey)
		slices.Sort(dirty)
		if err != nil || !slices.Equal(dirty, ids) || step < 3 || deletes != 3 {
			t.Fatalf("dirty=%q epoch step=%d deletes=%d err=%v", dirty, step, deletes, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		left, err := queryStrings(ctx, f.db, "SELECT subject_id FROM issue_permission_records WHERE workspace_key=?", ws.URLKey)
		if err != nil || !slices.Equal(left, []string{"keep"}) {
			t.Fatalf("committed permissions=%q err=%v", left, err)
		}
		changes, _ := readAllChanges(t, f.SQLiteStore, ws.ID, head)
		current, err := f.AuthzEpoch(ctx, ws.ID)
		if err != nil || len(changes) != 1 || changes[0].AuthzEpoch != current || !slices.Equal(changes[0].Invalidations, []string{"authz"}) {
			t.Fatalf("committed changes=%+v err=%v", changes, err)
		}
		return step
	}
	point, actual := run(true), run(false)
	if actual != point {
		t.Fatalf("epoch step writer=%d point=%d", actual, point)
	}
	if f.RecordJournalCapture() != RecordJournalCaptureApplication {
		return
	}
	// Other bulk statements keep their own per-statement capture semantics.
	bulk := func(where string, args ...any) int64 {
		tx := projectFixtureTx(t, f)
		defer tx.Rollback()
		insert(tx, "one", "x")
		insert(tx, "two", "x")
		before := epoch(tx)
		result, err := tx.ExecContext(ctx, "DELETE FROM issue_permission_records WHERE "+where, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 2 {
			t.Fatalf("deleted=%d err=%v", n, err)
		}
		return epoch(tx) - before
	}
	ordinary := bulk("workspace_key=? AND subject_id=?", ws.URLKey, "x")
	tuple := bulk("(workspace_key,issue_id,subject_type,subject_id) IN ((?,?,?,?),(?,?,?,?)) AND role='viewer'", ws.URLKey, "one", "user", "x", ws.URLKey, "two", "user", "x")
	if tuple != ordinary {
		t.Fatalf("unrelated permission deletes: epoch steps %d and %d", tuple, ordinary)
	}
}

func checkIndexDeletePackets(t *testing.T, f scaleFixture) {
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	tx := projectFixtureTx(t, f)
	defer tx.Rollback()
	syncRows := func(ctx context.Context, ids []string, rows [][]string) {
		t.Helper()
		if err := syncIssueIndexRows(ctx, tx, ws, "issue_subscriber_records", []string{"issue_id", "user_id"}, 2, ids, rows); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	for i := range 250 {
		ids = append(ids, fmt.Sprintf("%03d", i)+strings.Repeat("i", 157))
	}
	var seed [][]string
	for i := range 200 {
		seed = append(seed, []string{"packet", fmt.Sprintf("%03d", i) + strings.Repeat("'", 97)})
	}
	// Seed in small pages before simulating cached session packet limits.
	for batch := range slices.Chunk(seed, 20) {
		var args []any
		for _, r := range batch {
			args = append(args, ws, r[0], r[1])
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO issue_subscriber_records(workspace_key,issue_id,user_id) VALUES "+strings.Repeat("(?,?,?),", len(batch)-1)+"(?,?,?)", args...); err != nil {
			t.Fatal(err)
		}
	}
	var reads, probes, deletes, keys int
	work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		switch {
		case strings.HasPrefix(q, "SELECT issue_id,user_id FROM issue_subscriber_records "):
			reads++
			if reads == 1 && len(args) != len(ids)+1 {
				t.Errorf("owner binds=%d", len(args))
			}
		case q == "SELECT @@SESSION.max_allowed_packet":
			probes++
		case strings.HasPrefix(q, "DELETE FROM issue_subscriber_records "):
			deletes++
			keys += len(args) / 3
		}
	})
	tx.importPacket = 64 << 10
	syncRows(work, ids, nil)
	if reads != 1 || deletes != 0 || probes != 0 {
		t.Fatalf("unchanged read=%d deletes=%d probes=%d", reads, deletes, probes)
	}
	tx.importPacket = 16 << 10
	syncRows(work, []string{"packet"}, nil)
	if deletes != len(seed) || keys != len(seed) || probes != 0 {
		t.Fatalf("small packet deletes=%d keys=%d probes=%d", deletes, keys, probes)
	}
	tx.importPacket = 0
	for _, n := range []int{1, 2, 2} {
		syncRows(ctx, []string{"packet"}, seed[:n])
		syncRows(work, []string{"packet"}, nil)
		if n == 1 && probes != 0 {
			t.Fatal("point delete queried the packet limit")
		}
	}
	if probes != 1 || keys != len(seed)+5 {
		t.Fatalf("session probes=%d keys=%d", probes, keys)
	}
}
