package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestImportIssuesSequenceBeforeTotal(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, nil, nil)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	ws := f.data.Workspace.URLKey
	issue.ID, issue.Identifier, issue.Number = "import-order", "P21-42", 42
	var done chan struct{}
	var workflowErr error
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if done != nil || !strings.HasPrefix(query, "INSERT INTO issue_number_sequences") {
			return
		}
		// Pause the import at its sequence write. Let the workflow take
		// the sequence and reach the queued total at commit.
		peer := beginFenceTx(t, f.SQLiteStore)
		if err := writeWorkflowRunIssueTotals(t.Context(), peer, ws, 1, 0); err != nil {
			t.Fatal(err)
		}
		done = make(chan struct{})
		go func() {
			defer close(done)
			workflowErr = peer.Commit()
		}()
		awaitRowLockWait(t, f.SQLiteStore, done)
	})
	importErr := f.ImportIssues(ctx, ws, []domain.Issue{issue})
	if done == nil {
		t.Fatalf("import did not reach the sequence: %v", importErr)
	}
	<-done
	if err := errors.Join(importErr, workflowErr); err != nil {
		t.Fatal(err)
	}
	var total, actual, last int
	if err := f.db.QueryRowContext(t.Context(), `SELECT total, (SELECT COUNT(*) FROM issue_records WHERE workspace_key=?), last_number
		FROM issue_collection_counts JOIN issue_number_sequences USING (workspace_key) WHERE workspace_key=?`, ws, ws).Scan(&total, &actual, &last); err != nil || total != actual || last < issue.Number {
		t.Fatalf("total=%d rows=%d last=%d err=%v", total, actual, last, err)
	}
}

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
					if err := writeWorkflowRunIssueTotals(ctx, tx, ws, 1, 0); err != nil {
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

func checkIssueDeletePair(t *testing.T, d *issueDeleteFixture, first, second rowLock) {
	t.Helper()
	ws := d.data.Workspace.URLKey
	checkWriterPair(t, scaleFixture{d.store, d.data}, first, second, func(ctx context.Context) error {
		ctx = WithIssueRecordMutations(ContextWithActor(ctx, d.data.Viewer), d.selection.ID)
		ctx, err := d.store.WithIssueDeleteSession(ctx, ws, d.data.Workspace.ID, d.token, d.selection, allowProjectFixtureMethod)
		if err != nil {
			return err
		}
		if _, ok := ctx.Value(issueDeleteSessionKey{}).(issueDeleteSession); !ok {
			return errors.New("missing delete session")
		}
		return d.remove(ctx, nil)
	})
	d.check(t, 1, 1)
}

func TestIssueDeleteCountLockOrder(t *testing.T) {
	d := newIssueDeleteFixture(t, nil)
	ws := d.data.Workspace.URLKey
	if rolloutCollectionShapes(t, d.store, ws)["trash"] != "array" {
		t.Fatal("expected record-backed trash")
	}
	if _, err := d.store.db.ExecContext(t.Context(), "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT(workspace_id) DO NOTHING", d.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	checkIssueDeletePair(t, d, epochRow(scaleFixture{d.store, d.data}), rowLock{"SELECT total FROM issue_collection_counts WHERE workspace_key=?", []any{ws}})
}

func TestIssueDeleteCountCommit(t *testing.T) {
	d := newIssueDeleteFixture(t, nil)
	ws := d.data.Workspace.URLKey
	check := func(want int) {
		t.Helper()
		var total, actual int
		if err := d.store.db.QueryRowContext(t.Context(), "SELECT total,(SELECT COUNT(*) FROM issue_records WHERE workspace_key=?) FROM issue_collection_counts WHERE workspace_key=?", ws, ws).Scan(&total, &actual); err != nil || total != want || actual != want {
			t.Fatalf("total=%d rows=%d want=%d err=%v", total, actual, want, err)
		}
	}
	check(1)
	stop := errors.New("rollback after count")
	attempts, writes := 0, 0
	prior := d.store.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[ws] == nil {
			return
		}
		attempts++
		var total int
		if err := tx.QueryRowContext(t.Context(), "SELECT total FROM issue_collection_counts WHERE workspace_key=?", ws).Scan(&total); err != nil || total != 1 {
			t.Errorf("before counter flush: total=%d err=%v", total, err)
		}
		if attempts <= 2 {
			// Roll back after the actual SQL, once to the caller and once
			// to a fresh transaction inside the writer's retry loop.
			if err := tx.flushIssueCounts(); err != nil {
				tx.writeErr = err
				return
			}
			tx.writeErr = stop
			if attempts == 2 {
				tx.writeErr = ErrConcurrentWrite
			}
		}
	}})
	defer d.store.db.commitHooks.Store(prior)
	ctx := WithSQLStatementObserver(d.ctx, func(q string) {
		if strings.HasPrefix(q, "UPDATE issue_collection_counts") {
			writes++
		}
	})
	if err := d.remove(ctx, nil); !errors.Is(err, stop) {
		t.Fatalf("rollback: %v", err)
	}
	check(1)
	d.check(t, 1, 0)
	if err := d.remove(ctx, nil); err != nil {
		t.Fatal(err)
	}
	check(0)
	d.check(t, 3, 1)
	if attempts != 3 || writes != 3 {
		t.Fatalf("attempts=%d total writes=%d", attempts, writes)
	}
}

func inlineTrashDeleteFixture(t *testing.T) *issueDeleteFixture {
	t.Helper()
	d := newIssueDeleteFixture(t, nil)
	ws := d.data.Workspace.URLKey
	// An entry without a usable record key keeps the collection inline.
	if err := d.store.MutateWorkspace(WithColdWork(t.Context(), "inline trash fixture"), ws, "test.trash", "", nil, func(data *domain.Bootstrap) error {
		data.Trash = []domain.TrashEntry{{ID: strings.Repeat("t", 192), ResourceType: "issue", ResourceID: "previous"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if rolloutCollectionShapes(t, d.store, ws)["trash"] != "" {
		t.Fatal("expected inline trash")
	}
	return d
}

func TestIssueDeleteInlineTrashLockOrder(t *testing.T) {
	d := inlineTrashDeleteFixture(t)
	ws := d.data.Workspace.URLKey
	root := rowLock{"SELECT workspace_id FROM workspace_states WHERE workspace_key=?", []any{ws}}
	checkIssueDeletePair(t, d, root, pairIssueRow(ws, d.selection.ID))
}

// Use the original session, bound before the storage change.
func TestIssueDeleteInlineTrashAfterBinding(t *testing.T) {
	d := inlineTrashDeleteFixture(t)
	before := d.coordinated
	if err := d.remove(d.ctx, func(*domain.Bootstrap) error {
		if d.coordinated-before != 2 {
			return errors.New("inline trash did not restart with the family writer")
		}
		if !d.store.writeMu.TryLock() {
			return errors.New("inline trash held the process lock during the callback")
		}
		d.store.writeMu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.check(t, 1, 1)
}

func TestInlineDeleteRootVersionOrder(t *testing.T) {
	d := inlineTrashDeleteFixture(t)
	ws := d.data.Workspace.URLKey
	version := rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", []any{ws}}
	checkIssueDeletePair(t, d, version, epochRow(scaleFixture{d.store, d.data}))
}
