package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestResyncFieldVersionLockOrder(t *testing.T) {
	if !strings.Contains(metadataRootVersionTrigger("postgres", "UPDATE"), "ORDER BY f.name") {
		t.Error("root update has no field order")
	}
	f, _, ws := lockOrderFixture(t)
	field := func(name string) rowLock {
		return rowLock{"SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field=?", []any{ws, name}}
	}
	for _, name := range []string{"projectStatuses", "teams"} {
		if _, err := f.db.ExecContext(t.Context(), "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,?,0) ON CONFLICT(workspace_key,field) DO NOTHING", ws, name); err != nil {
			t.Fatal(err)
		}
	}
	requireLockOrder(t, f, field("projectStatuses"), field("teams"), func() error {
		tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return tx.invalidateFieldVersions(t.Context(), "workspace_key=?", []any{ws})
	})
}

func TestExclusiveProgressCoverageQueue(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("duplicate row locks")
	}
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	updated := scaleIssuePersistenceUpdate(t, view, ws, issue, false)
	first := claimProjectProgressFixture(t, view, ws)
	estimate := float64(17)
	if _, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &updated.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Estimate: &estimate}}, func(_ *domain.Bootstrap, current *domain.Issue) error { current.Estimate = &estimate; return nil }); err != nil {
		t.Fatal(err)
	}
	second := claimProjectProgressFixture(t, view, ws)
	_, page := prepareProgressFixturePage(t, view, first)
	if _, err := f.db.ExecContext(ctx, "INSERT INTO project_progress_coverage(workspace_id,project_hash,source_seq,generation) VALUES(?,?,0,0) ON CONFLICT(workspace_id,project_hash) DO NOTHING", page.workspaceID, page.hash); err != nil {
		t.Fatal(err)
	}
	holder := beginFenceTx(t, f.SQLiteStore)
	defer holder.Rollback()
	if err := lockRows(ctx, holder, "SELECT generation FROM project_progress_coverage WHERE workspace_id=? AND project_hash=? FOR UPDATE", page.workspaceID, page.hash); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, job := range []PostCommitJob{first, second} {
		go func() { results <- view.RunProjectProgressJob(ctx, job) }()
	}
	awaitRowLockWaiters(t, f.SQLiteStore, 2, nil)
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-results, <-results); err != nil {
		t.Fatal(err)
	}
}

func TestExclusiveMissingCounterQueue(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("duplicate row locks")
	}
	for _, table := range []string{"workspace_authz_epochs", "workspace_event_seq"} {
		t.Run(table, func(t *testing.T) {
			f := journalScaleDatabase(t)
			id := f.data.Workspace.ID
			insert := "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,1)"
			if table == "workspace_event_seq" {
				id += "-new"
				insert = "INSERT INTO workspace_event_seq(workspace_id,head,pruned) VALUES(?,1,0)"
				defer func() {
					if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_event_seq WHERE workspace_id=?", id); err != nil {
						t.Error(err)
					}
				}()
			} else if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", id); err != nil {
				t.Fatal(err)
			}
			ready, release := make(chan struct{}, 2), make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			write := WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "INSERT INTO "+table+"(") {
					ready <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
			})
			results := make(chan error, 2)
			for range 2 {
				go func() {
					tx, err := f.db.BeginTx(write, f.recordTxOptions())
					if err == nil {
						if table == "workspace_event_seq" {
							_, err = tx.lockEventHead(write, id)
						} else {
							_, err = lockAuthzEpochRow(write, tx, id, authzEpochExclusive)
						}
						tx.Rollback()
					}
					results <- err
				}()
			}
			for range 2 {
				select {
				case <-ready:
				case err := <-results:
					t.Fatalf("reservation ended before insert: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			holder := beginFenceTx(t, f.SQLiteStore)
			defer holder.Rollback()
			if _, err := holder.ExecContext(ctx, insert, id); err != nil {
				t.Fatal(err)
			}
			close(release)
			awaitRowLockWaiters(t, f.SQLiteStore, 2, nil)
			if err := holder.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(<-results, <-results); err != nil {
				t.Fatal(err)
			}
		})
	}
}
