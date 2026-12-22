package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectCatalogTouchedKeys(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	member, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	id := summaryProjectID
	// This fixture runs alone on a disposable database. Count every catalog
	// mutation, including rewrites that leave the serialized row unchanged.
	exec := func(q string) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	cleanup := func(q string) {
		t.Helper()
		if _, err := f.db.ExecContext(context.WithoutCancel(ctx), q); err != nil {
			t.Error(err)
		}
	}
	exec("CREATE TABLE test_catalog_writes (wk TEXT,field TEXT,k TEXT,action TEXT)")
	defer cleanup("DROP TABLE test_catalog_writes")
	for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
		row := "NEW"
		if op == "DELETE" {
			row = "OLD"
		}
		insert := fmt.Sprintf("INSERT INTO test_catalog_writes VALUES (%s.workspace_key,%s.field,%s.record_key,'%s')", row, row, row, op)
		name := "test_catalog_" + op
		trigger := "CREATE TRIGGER " + name + " AFTER " + op + " ON metadata_catalog "
		drop := "DROP TRIGGER " + name
		switch f.dialect {
		case "sqlite":
			exec(trigger + "BEGIN " + insert + "; END")
		case "mysql":
			exec(trigger + "FOR EACH ROW " + insert)
		case "postgres":
			exec("CREATE FUNCTION " + name + "() RETURNS TRIGGER AS $$ BEGIN " + insert + "; RETURN " + row + "; END; $$ LANGUAGE plpgsql")
			defer cleanup("DROP FUNCTION " + name + "()")
			exec(trigger + "FOR EACH ROW EXECUTE FUNCTION " + name + "()")
			drop += " ON metadata_catalog"
		default:
			t.Fatalf("unexpected dialect %q", f.dialect)
		}
		defer cleanup(drop)
	}
	type snapshot struct {
		version     string
		size, order int
		summary     string
	}
	read := func() map[string]snapshot {
		t.Helper()
		rows, err := f.db.QueryContext(ctx, "SELECT record_key,version,body_bytes,collection_order,summary FROM metadata_catalog WHERE workspace_key=? AND field='projects'", ws)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		result := map[string]snapshot{}
		for rows.Next() {
			var key string
			var row snapshot
			if err := rows.Scan(&key, &row.version, &row.size, &row.order, &row.summary); err != nil {
				t.Fatal(err)
			}
			if _, dup := result[key]; dup {
				t.Fatal("duplicate key")
			}
			result[key] = row
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(result) < 10 || result[id].size == 0 {
			t.Fatalf("fixture catalog count=%d target bytes=%d", len(result), result[id].size)
		}
		return result
	}
	before := read()
	for _, mode := range []string{"summary", "noop", "resource", "refused", "member"} {
		exec("DELETE FROM test_catalog_writes")
		owner := summaryEditContext(ctx, f.data.Viewer)
		var err error
		want := 1
		switch mode {
		case "summary", "noop":
			err = editSummary(owner, view, ws, "catalog edit", nil)
			if mode == "noop" {
				want = 0
			}
		case "resource":
			err = pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), view, ws, id, "catalog-link", nil)
		case "refused":
			want = 0
			err = editSummary(owner, view, ws, "refused", func(*domain.Bootstrap) error { return context.Canceled })
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("refused edit %v", err)
			}
			err = nil
		case "member":
			write := WithProjectResourceSession(summaryEditContext(ctx, member), token, allowProjectFixtureMethod)
			err = editSummary(write, view, ws, "member edit", nil)
		}
		if err != nil {
			t.Fatalf("%s %v", mode, err)
		}
		after := read()
		if (after[id].version != before[id].version) != (want == 1) || after[id].order != before[id].order {
			t.Fatalf("%s target version/order mismatch", mode)
		}
		var raw []byte
		if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		if after[id].version != hex.EncodeToString(sum[:]) || after[id].size != len(raw) {
			t.Errorf("%s catalog fingerprint differs from SQL", mode)
		}
		delete(before, id)
		next := after[id]
		delete(after, id)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("%s changed other project rows", mode)
		}
		after[id] = next
		before = after
		var n, matched int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(CASE WHEN wk=? AND field='projects' AND k=? THEN 1 END) FROM test_catalog_writes", ws, id).Scan(&n, &matched); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s catalog writes=%d target=%d", mode, n, matched)
		if n != want || matched != want {
			t.Errorf("%s catalog writes=%d target=%d want=%d", mode, n, matched, want)
		}
	}
}
