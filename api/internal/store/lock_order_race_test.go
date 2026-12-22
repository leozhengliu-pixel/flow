package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPointFencesLockEpochLast(t *testing.T) {
	const project, document = "ci-project-05", "lock-order-document"
	root := func(workspace string) rowLock {
		return rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", []any{workspace}}
	}
	t.Run("journal mode before resource epoch", func(t *testing.T) {
		f, view, workspace := lockOrderFixture(t)
		ctx := ContextWithActor(t.Context(), f.data.Viewer)
		requireLockOrder(t, f, rowLock{"SELECT id FROM record_journal_mode WHERE id=?", []any{1}}, epochRow(f), func() error {
			return pointProjectAdd(ctx, view, workspace, project, "ordered", nil)
		})
	})
	t.Run("session before summary epoch", func(t *testing.T) {
		f, _, workspace := lockOrderFixture(t)
		actor, token := rotationMember(t, f, true)
		view := coldIncrementalReloadedView(t, f, workspace)
		ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
		requireLockOrder(t, f, rowLock{"SELECT token_hash FROM auth_sessions WHERE token_hash=?", []any{tokenHash(token)}}, epochRow(f), func() error {
			return editSummary(ctx, view, workspace, "ordered", nil)
		})
	})
	t.Run("field version before summary epoch", func(t *testing.T) {
		f, _, workspace := lockOrderFixture(t)
		actor, token := rotationMember(t, f, true)
		view := coldIncrementalReloadedView(t, f, workspace)
		ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
		requireLockOrder(t, f, rowLock{"SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'", []any{workspace}}, epochRow(f), func() error {
			return editSummary(ctx, view, workspace, "ordered", nil)
		})
	})
	t.Run("version before create epoch", func(t *testing.T) {
		f, view, workspace := lockOrderFixture(t)
		ctx := ContextWithActor(t.Context(), f.data.Viewer)
		requireLockOrder(t, f, root(workspace), epochRow(f), func() error {
			return pointProjectCreate(ctx, view, workspace, "ordered-project", nil)
		})
	})
	t.Run("row before archive version", func(t *testing.T) {
		f, view, workspace, snapshot, now := archiveProjectFixture(t, 2)
		id := snapshot.Projects[0].ID
		requireLockOrder(t, f,
			rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", []any{workspace, id}},
			rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=?", []any{workspace, id}},
			func() error { return view.ArchiveStaleProjects(t.Context(), workspace, snapshot, now) })
	})
	t.Run("version before document epoch", func(t *testing.T) {
		f, view, workspace := lockOrderFixture(t)
		create := projectLinkCreate(view, workspace, document, nil, time.Now().UTC())
		requireLockOrder(t, f, root(workspace), epochRow(f), func() error {
			return create(scaleResourceOutputContext(t))
		})
	})
}

// A fence and a writer whose journal capture follows its canonical row take
// the same two locks. An absent key must not be reserved ahead of a present
// key that sorts before it either.
func TestRecordFenceLockOrder(t *testing.T) {
	f, _, workspace, source := fenceFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	a, absent := RecordKey{"projects", "ci-project-00"}, RecordKey{"projects", "ci-project-000"}
	row := func(tx *sqlTx) error {
		_, err := lockRecordRows(t.Context(), tx, workspace, []RecordKey{a}, true)
		return err
	}
	version := func(tx *sqlTx) error {
		_, err := tx.lockRecordVersions(workspace, []RecordKey{a}, true)
		return err
	}
	fence := func(tx *sqlTx) error { return fenceRecords(tx, workspace, nil, []RecordKey{absent, a}, source) }
	t.Run("row before version", func(t *testing.T) {
		crossRowLocks(t, f.SQLiteStore, [2]func(*sqlTx) error{row, version}, [2]func(*sqlTx) error{fence, row})
	})
	t.Run("absent key in order", func(t *testing.T) {
		reserve := func(tx *sqlTx) error {
			_, err := tx.reserveAndLockVersions(workspace, []RecordKey{absent}, []RecordKey{absent}, true)
			return err
		}
		crossRowLocks(t, f.SQLiteStore, [2]func(*sqlTx) error{version, reserve}, [2]func(*sqlTx) error{fence, func(*sqlTx) error { return nil }})
	})
}

// Two writers queue behind a third for a counter neither has seen. If the
// insert shared the existing row, both would then wait for the other to let
// go before raising the lock.
func TestExclusiveReservationsQueue(t *testing.T) {
	f, view, workspace := lockOrderFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,'users',0) ON CONFLICT(workspace_key,field) DO NOTHING", workspace); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		held    rowLock
		reserve func(context.Context, *sqlTx) error
	}{
		{"field version", rowLock{"SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'", []any{workspace}},
			func(_ context.Context, tx *sqlTx) error {
				err := lockFieldVersions(tx, workspace, []string{"users"}, nil, "users")
				if errors.Is(err, errFieldVersionConflict) {
					return nil // The counter had moved before this test.
				}
				return err
			}},
		{"epoch", epochRow(f), func(ctx context.Context, tx *sqlTx) error {
			a := &smallRecordAttempt{store: view, tx: tx, base: copyStamp{workspaceID: f.data.Workspace.ID}, lock: " FOR UPDATE"}
			if err := a.reserveAuthorizationEpoch(ctx, true); err != nil {
				return err
			}
			_, err := a.authorizationEpoch(ctx, a.lock)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			holder := beginFenceTx(t, f.SQLiteStore)
			if err := lockRows(ctx, holder, test.held.query+" FOR UPDATE", test.held.args...); err != nil {
				t.Fatal(err)
			}
			results := make(chan error, 2)
			for range 2 {
				go func() {
					tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
					if err == nil {
						err = errors.Join(test.reserve(ctx, tx), tx.Rollback())
					}
					results <- err
				}()
			}
			awaitRowLockWaiters(t, f.SQLiteStore, 2, nil)
			if err := holder.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(<-results, <-results); err != nil {
				t.Fatal(err)
			}
		})
	}
}
