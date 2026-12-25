package store

import (
	"strings"
	"testing"
)

func TestIssueCreateCountLockOrder(t *testing.T) {
	for _, action := range []string{"session", "workflow"} {
		t.Run(action, func(t *testing.T) {
			f, p := projectIssueFixture(t)
			ws := p.data.Workspace.URLKey
			if _, err := f.db.ExecContext(t.Context(), "INSERT INTO issue_collection_counts(workspace_key,total) VALUES(?,0) ON CONFLICT(workspace_key) DO NOTHING", ws); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.ExecContext(t.Context(), "INSERT INTO issue_number_sequences(workspace_key,last_number) VALUES(?,0) ON CONFLICT(workspace_key) DO NOTHING", ws); err != nil {
				t.Fatal(err)
			}
			var statements, counts int
			defer func() { t.Logf("%s: statements=%d total writes=%d", action, statements, counts) }()
			observe := func(q string) {
				statements++
				if strings.HasPrefix(q, "INSERT INTO issue_collection_counts") {
					counts++
				}
			}
			first := epochRow(f)
			ctx := WithSQLStatementObserver(p.bind(t), observe)
			write := func() error { _, err := p.create(ctx, projectIssueCallback); return err }
			if action == "workflow" {
				first = rowLock{"SELECT last_number FROM issue_number_sequences WHERE workspace_key=?", []any{ws}}
				write = func() error {
					tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
					if err != nil {
						return err
					}
					defer tx.Rollback()
					if err := writeIssueStats(ctx, tx, ws, nil); err != nil {
						return err
					}
					if err := writeWorkflowRunIssueTotals(ctx, tx, ws, 1); err != nil {
						return err
					}
					return tx.Commit()
				}
			}
			if f.dialect == "sqlite" {
				if err := write(); err != nil {
					t.Fatal(err)
				}
			} else {
				requireLockOrder(t, f, first, rowLock{"SELECT total FROM issue_collection_counts WHERE workspace_key=?", []any{ws}}, write)
			}
			var stored, actual int
			if err := f.db.QueryRowContext(t.Context(), "SELECT total,(SELECT COUNT(*) FROM issue_records WHERE workspace_key=?) FROM issue_collection_counts WHERE workspace_key=?", ws, ws).Scan(&stored, &actual); err != nil || stored != actual {
				t.Fatalf("stored=%d actual=%d err=%v", stored, actual, err)
			}
			if counts != 1 {
				t.Fatalf("collection total written %d times", counts)
			}
		})
	}
}
