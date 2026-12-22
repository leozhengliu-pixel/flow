package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"github.com/go-sql-driver/mysql"
)

// Check the installed schema, the actual generated locking statements, and
// the rows a second transaction can still lock. LIMIT alone would not detect
// a filesort or a wider scan. Delivery IDs deliberately reverse parent order.
func TestNativeCommentMySQLNotificationLockBounds(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		t.Skip("requires MySQL row locking and EXPLAIN FORMAT=JSON")
	}
	f := openJournalScaleDatabase(t, config)
	ctx := t.Context()
	ws := idgen.New("notification-locks-")
	const table = "workspace_content_records"
	for name, columns := range map[string]string{
		"PRIMARY":            "workspace_key,kind,resource_id,id",
		"content_parent_idx": "workspace_key,kind,parent_id,id",
	} {
		var actual string
		err := f.db.QueryRowContext(ctx, `SELECT GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX)
			FROM information_schema.statistics WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND INDEX_NAME=?
			AND SUB_PART IS NULL AND COLLATION='A'`, table, name).Scan(&actual)
		if err != nil || actual != columns {
			t.Fatalf("unexpected %s index columns %q: %v", name, actual, err)
		}
	}
	const issue = "target"
	var args []any
	add := func(kind, resource, parent, id string) {
		args = append(args, ws, kind, resource, parent, id)
	}
	historyID := func(i int) string { return fmt.Sprintf("history-%03d", i) }
	parentID := func(i int) string { return fmt.Sprintf("p-%03d", i*2) }
	deliveryID := func(i, channel int) string { return fmt.Sprintf("delivery-%03d-%d", 100-i, channel) }
	for i := range 66 {
		add("notification", issue, "", historyID(i))
	}
	add("notification", "other", "", historyID(0))
	var items []domain.Notification
	for i := range 64 {
		items = append(items, domain.Notification{ID: parentID(i)})
		for channel := range 4 {
			add("delivery", "", parentID(i), deliveryID(i, channel))
		}
		add("delivery", "", fmt.Sprintf("p-%03d", i*2+1), fmt.Sprintf("unrelated-%03d", i))
	}
	// Two additional channels on the last parent force the overflow probe.
	add("delivery", "", parentID(63), deliveryID(63, 4))
	add("delivery", "", parentID(63), deliveryID(63, 5))
	slices.Reverse(items)
	for i := range 4 {
		add("delivery", "", "valid", deliveryID(64, i))
	}
	add("delivery", "", "race", "race-original")
	// Two parents, nine allowed rows including the probe. The first
	// branch alone exceeds the bound, so the second must never start.
	for i := range 10 {
		add("delivery", "", "early-a", fmt.Sprintf("early-%d", i))
	}
	add("delivery", "", "early-b", "early-later")
	const tuple = "(?,?,?,?,?,'','{}')"
	_, err := f.db.ExecContext(ctx, "INSERT INTO "+table+"(workspace_key,kind,resource_id,parent_id,id,created_at,data) VALUES "+
		strings.Repeat(tuple+",", len(args)/5-1)+tuple, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.db.ExecContext(ctx, "DELETE FROM "+table+" WHERE workspace_key=?", ws); err != nil {
			t.Error(err)
		}
	}()
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows := f.newIssueMutationRows(tx, ws)
	defer rows.Close()
	type statement struct {
		query string
		args  []any
	}
	var captured []statement
	observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, values []any) {
		if strings.Contains(q, " FOR UPDATE") || strings.Contains(q, "kind='delivery'") {
			captured = append(captured, statement{q, slices.Clone(values)})
		}
	})
	history := map[string]bool{}
	if err := selectCommentHistory(observe, tx, ws, issue, history, rows.owner); !errors.Is(err, errCommentAudienceChanged) || len(history) != 65 {
		t.Fatalf("history probe count=%d err=%v", len(history), err)
	}
	if _, err := lockNativeDeliveries(observe, rows, items); !errors.Is(err, errCommentAudienceChanged) {
		t.Fatalf("expected delivery overflow, got %v", err)
	}
	early := []domain.Notification{{ID: "early-b"}, {ID: "early-a"}}
	if _, err := lockNativeDeliveries(observe, rows, early); !errors.Is(err, errCommentAudienceChanged) {
		t.Fatalf("expected early overflow, got %v", err)
	}
	if len(captured) != 3 {
		t.Fatalf("overflow should stop after discovery, got %d queries", len(captured))
	}
	checkNativeCommentPlan(t, ctx, tx, captured[0].query, captured[0].args, "PRIMARY", "resource_id", 1)
	for i, bound := range []string{" LIMIT 257", " LIMIT 9"} {
		c := captured[i+1]
		if !strings.HasSuffix(c.query, bound) || strings.Contains(c.query, "FOR UPDATE") {
			t.Fatalf("unexpected discovery %q", c.query)
		}
		checkNativeCommentPlan(t, ctx, tx, c.query, c.args, "content_parent_idx", "parent_id", 1)
	}
	if len(captured[1].args) != len(items)+1 {
		t.Fatalf("unexpected parent keys %d", len(captured[1].args))
	}
	for i := range items {
		if captured[1].args[i+1] != parentID(i) {
			t.Fatal("parent order", i)
		}
	}
	peer, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Rollback()
	probe := func(kind, resource, id string, held bool) {
		t.Helper()
		var got string
		err := peer.QueryRowContext(ctx, `SELECT id FROM workspace_content_records FORCE INDEX (PRIMARY)
			WHERE workspace_key=? AND kind=? AND resource_id=? AND id=? FOR UPDATE NOWAIT`, ws, kind, resource, id).Scan(&got)
		var conflict *mysql.MySQLError
		if held && (!errors.As(err, &conflict) || conflict.Number != 3572) || !held && (err != nil || got != id) {
			t.Fatalf("unexpected lock for %s/%s/%s, want held=%t, err=%v", kind, resource, id, held, err)
		}
	}
	probe("notification", issue, historyID(0), true)
	probe("notification", issue, historyID(64), true)
	probe("notification", issue, historyID(65), false)
	probe("notification", "other", historyID(0), false)
	probe("delivery", "", deliveryID(0, 0), false)
	probe("delivery", "", deliveryID(63, 4), false)
	probe("delivery", "", deliveryID(63, 5), false)
	probe("delivery", "", "unrelated-030", false)
	probe("delivery", "", "early-8", false)
	probe("delivery", "", "early-9", false)
	probe("delivery", "", "early-later", false)
	if err := peer.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Replace the overflowing parent. Now all 256 keys must be locked.
	items[0].ID = "valid"
	keys, err := lockNativeDeliveries(observe, rows, items)
	if err != nil || len(keys) != 256 || len(captured) != 6 {
		t.Fatalf("keys=%d statements=%d err=%v", len(keys), len(captured), err)
	}
	lock := captured[4]
	if !strings.HasSuffix(lock.query, " ORDER BY id FOR UPDATE") || len(lock.args) != 321 ||
		captured[3].query != captured[5].query || !slices.Equal(captured[3].args, captured[5].args) {
		t.Fatal("expected discovery, ordered key locks, and identical recheck")
	}
	checkNativeCommentPlan(t, ctx, tx, lock.query, lock.args, "PRIMARY", "resource_id", 1)
	peer, err = f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Rollback()
	for i := range 65 {
		for channel := range 4 {
			id := deliveryID(i, channel)
			if keys[id] != (i != 63) {
				t.Fatal("unexpected key set", id)
			}
			probe("delivery", "", id, i != 63)
		}
	}
	probe("delivery", "", "unrelated-030", false)
	if err := peer.Rollback(); err != nil {
		t.Fatal(err)
	}

	inserted := false
	race := WithSQLStatementObserver(ctx, func(q string) {
		if !inserted && strings.Contains(q, " FOR UPDATE") {
			inserted = true
			if _, e := f.db.ExecContext(ctx, "INSERT INTO "+table+"(workspace_key,kind,resource_id,parent_id,id,created_at,data) VALUES "+tuple, ws, "delivery", "", "race", "race-added"); e != nil {
				t.Fatal(e)
			}
		}
	})
	if _, err := lockNativeDeliveries(race, rows, []domain.Notification{{ID: "race"}}); !inserted || !errors.Is(err, errCommentAudienceChanged) {
		t.Fatalf("concurrent insertion accepted: %v", err)
	}

	selected, err := tx.QueryContext(ctx, lock.query, lock.args...)
	if err != nil {
		t.Fatal(err)
	}
	ordered := sortedKeys(keys)
	defer selected.Close()
	count := 0
	for selected.Next() {
		var id string
		if err := selected.Scan(&id); err != nil {
			t.Fatal(err)
		}
		if count >= len(ordered) || id != ordered[count] {
			t.Fatalf("unexpected delivery %d: %q", count, id)
		}
		count++
	}
	if err := selected.Err(); err != nil || count != 256 {
		t.Fatalf("delivery order probe count=%d err=%v", count, err)
	}
}

func checkNativeCommentPlan(t *testing.T, ctx context.Context, tx *sqlTx, statement string, args []any, index, third string, expected int) {
	t.Helper()
	var raw []byte
	if err := tx.QueryRowContext(ctx, "EXPLAIN FORMAT=JSON "+statement, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan any
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	seeks := 0
	var visit func(any)
	visit = func(value any) {
		switch node := value.(type) {
		case map[string]any:
			if node["using_filesort"] == true || node["using_temporary_table"] == true || node["materialized_from_subquery"] != nil {
				t.Fatalf("sort or materialization in locking read for %s: filesort=%v temporary=%v", index, node["using_filesort"], node["using_temporary_table"])
			}
			if node["table_name"] == "workspace_content_records" {
				parts, _ := node["used_key_parts"].([]any)
				if node["key"] != index || (node["access_type"] != "ref" && node["access_type"] != "range") ||
					len(parts) < 3 || parts[0] != "workspace_key" || parts[1] != "kind" || parts[2] != third {
					t.Fatalf("expected %s seek by %s, got key=%v access=%v parts=%v", index, third, node["key"], node["access_type"], parts)
				}
				if strings.Contains(statement, "kind='delivery'") && index == "PRIMARY" && (len(parts) != 4 || parts[3] != "id") {
					t.Fatalf("expected exact delivery keys, got %v", parts)
				}
				seeks++
			}
			for _, child := range node {
				visit(child)
			}
		case []any:
			for _, child := range node {
				visit(child)
			}
		}
	}
	visit(plan)
	if seeks != expected {
		t.Fatalf("expected %d %s seeks by %s, got %d", expected, index, third, seeks)
	}
}
