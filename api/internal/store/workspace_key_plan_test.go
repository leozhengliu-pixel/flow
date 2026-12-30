package store

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/idgen"
)

// Every admission reads the workspace by its exact key. The byte comparison
// must still find the row through the key's index, also with many workspaces.
func TestWorkspaceKeyPlan(t *testing.T) {
	f := journalScaleDatabase(t)
	prefix := idgen.New("key-plan-") + "-"
	t.Cleanup(func() {
		if _, err := f.db.ExecContext(context.WithoutCancel(t.Context()), "DELETE FROM workspace_states WHERE workspace_key LIKE ?", prefix+"%"); err != nil {
			t.Error(err)
		}
	})
	for start := 0; start < 2000; start += 200 {
		var values []string
		var args []any
		for i := start; i < start+200; i++ {
			values = append(values, "(?,?,?,?)")
			args = append(args, fmt.Sprintf("%s%d", prefix, i), fmt.Sprintf("%sid-%d", prefix, i), "{}", "2026-01-01T00:00:00Z")
		}
		if _, err := f.db.ExecContext(t.Context(), "INSERT INTO workspace_states(workspace_key,workspace_id,data,updated_at) VALUES"+strings.Join(values, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	if f.dialect == "postgres" {
		// The table's statistics can still describe the few rows it held before.
		if _, err := f.db.ExecContext(t.Context(), "ANALYZE workspace_states"); err != nil {
			t.Fatal(err)
		}
	}
	explain := map[string]string{"sqlite": "EXPLAIN QUERY PLAN ", "mysql": "EXPLAIN FORMAT=TREE ", "postgres": "EXPLAIN "}[f.dialect]
	for _, lock := range []string{"", " FOR SHARE"} {
		if lock != "" && f.dialect == "sqlite" {
			continue
		}
		rows, err := f.db.QueryContext(t.Context(), explain+"SELECT workspace_id FROM workspace_states WHERE "+f.metadataRecordKeyEquals("workspace_key", "?")+lock, prefix+"7")
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var a, b, c int
			var line string
			if f.dialect == "sqlite" {
				err = rows.Scan(&a, &b, &c, &line)
			} else {
				err = rows.Scan(&line)
			}
			if err != nil {
				t.Fatal(err)
			}
			plan = append(plan, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		text := strings.Join(plan, "\n")
		t.Logf("%s%s:\n%s", f.dialect, lock, text)
		if !strings.Contains(strings.ToLower(text), "index") || strings.Contains(text, "Table scan") || strings.Contains(text, "Index scan") || strings.Contains(text, "Seq Scan") {
			t.Errorf("the workspace key does not use its index:\n%s", text)
		}
	}
}
