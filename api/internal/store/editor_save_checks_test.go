package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestEditorSaveChecks(t *testing.T) {
	t.Run("save_check_fast_coverage_gap", func(t *testing.T) {

		f, view, ws := coldIncrementalFixture(t)
		ctx := t.Context()
		stamp, err := readMetadataStamp(ctx, f.db, ws)
		if err != nil {
			t.Fatal(err)
		}
		// Insert an uncovered external dirty row (tx_id='') so coverage fails.
		if _, err := f.db.ExecContext(ctx, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('',?,'projects','orphan-gap','workspace_metadata_records')`, ws); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = f.db.ExecContext(context.Background(), `DELETE FROM record_journal_dirty WHERE tx_id='' AND workspace_key=? AND record_key='orphan-gap'`, ws)
		})
		tx, err := view.db.BeginTx(ctx, view.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		edit := &residentDocumentEdit{
			store:     view,
			workspace: ws,
			saveFence: &documentSaveFence{stamp: stamp},
		}
		_, err = edit.readSaveCheck(ctx, tx)
		if !errors.Is(err, ErrRecordJournalCoverage) {
			t.Fatalf("readSaveCheck with uncovered gap err=%v, want ErrRecordJournalCoverage", err)
		}
	})

	t.Run("save_session_duration_legacy_default", func(t *testing.T) {

		f, _, ws := coldIncrementalFixture(t)
		ctx := t.Context()
		_, token, err := f.createSession(ctx, f.data.Viewer)
		if err != nil {
			t.Fatal(err)
		}
		// Backdate session by 10 days: valid under 30-day default, expired under 1 day.
		if err := f.BackdateSessionForTesting(ctx, token, 10*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Legacy default cachedDays=0 must default to 30 days identically to SQL.
		deadline, err := lockSessionLifetimeCached(ctx, tx, ws, token, f.data.Viewer.ID, 0, true)
		if err != nil || !time.Now().Before(deadline) {
			t.Fatalf("legacy default 0: deadline=%v err=%v", deadline, err)
		}
		// If cachedDays=1 computes expired, must fall back to SQL (where setting is 30) and NOT falsely expire!
		deadline, err = lockSessionLifetimeCached(ctx, tx, ws, token, f.data.Viewer.ID, 1, true)
		if err != nil || !time.Now().Before(deadline) {
			t.Fatalf("sql fallback before expiry: deadline=%v err=%v", deadline, err)
		}
		_ = tx.Rollback()

		// External raw SQL writing sessionDurationDays under triggers must bump
		// both metadata_field_versions('workspaceSettings') and workspace_authz_epochs.
		if f.RecordJournalCapture() == RecordJournalCaptureTriggers {
			var verBefore int64
			if err := f.db.QueryRowContext(ctx, `SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='workspaceSettings'`, ws).Scan(&verBefore); err != nil {
				t.Fatal(err)
			}
			epochBefore, err := readAuthzEpoch(ctx, f.db, f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			rawExec := rewriteSQL(`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'workspaceSettings','sessionDurationDays',0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, f.db.dialect)
			if _, err := f.db.DB.ExecContext(ctx, rawExec, ws, []byte("7")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = f.db.ExecContext(context.Background(), `DELETE FROM record_journal_dirty WHERE tx_id='' AND workspace_key=?`, ws)
			})
			var verAfter int64
			if err := f.db.QueryRowContext(ctx, `SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='workspaceSettings'`, ws).Scan(&verAfter); err != nil {
				t.Fatal(err)
			}
			epochAfter, err := readAuthzEpoch(ctx, f.db, f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			if verAfter <= verBefore || epochAfter == epochBefore {
				t.Fatalf("external SQL sessionDurationDays write did not bump fences: ver %d->%d epoch %q->%q", verBefore, verAfter, epochBefore, epochAfter)
			}
		}
	})
}
