package store

import (
	"context"
	"errors"
	"testing"
)

// An UPDATE of just the owner key does not satisfy the content trigger's
// UPDATE predicate. An unchanged journal boundary cannot replace admission's
// independent reverse ownership check, even with an exact installed source.
func TestProjectSplitCompactReloadChecksUntrackedOwner(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite content trigger fixture")
	}
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	view := coldIncrementalReloadedView(t, f, ws)
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	if !base.exactProjectBase() || base.state.projectPhase != projectSplitCompact {
		t.Fatal("missing compact recovery baseline")
	}
	if prepared, err := view.prepareColdPublication(ctx, base); err != nil || prepared != nil {
		if prepared != nil {
			prepared.close()
		}
		t.Fatalf("clean source was not reusable: %v", err)
	}

	result, err := f.db.ExecContext(ctx, `UPDATE workspace_content_records SET resource_id=?
		WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`,
		"absent-project", ws, projectCommentKind, summaryProjectID, "summary-comment")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("moved %d comments: %v", n, err)
	}

	t.Cleanup(func() {
		if _, err := f.db.ExecContext(context.WithoutCancel(ctx), `UPDATE workspace_content_records SET resource_id=?
			WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`,
			summaryProjectID, ws, projectCommentKind, "absent-project", "summary-comment"); err != nil {
			t.Errorf("restore comment owner: %v", err)
		}
	})

	// Report how much the incremental checks can detect without requiring
	// future versions to keep accepting this orphan.
	func() {
		tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		stamp, err := readMetadataStamp(ctx, tx, ws)
		if err != nil {
			t.Fatal(err)
		}
		head, err := residentJournalHead(ctx, tx, stamp.workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		boundary := base.state.checkProjectBoundary(ctx, tx, base.state.journal.head)
		reuse := view.checkKnownProjectReuse(ctx, tx, stamp, base, base.source)
		audit := view.validateResidentBackfill(ctx, tx, ws)
		t.Logf("stamp equal=%t head=%d->%d boundary=%v reuse=%v audit=%v",
			stamp == base.state.stamp, base.state.journal.head, head, boundary, reuse, audit)
	}()

	if err := view.ReloadAllWorkspaces(ctx); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("expected the full admission to reject an orphan: %v", err)
	}
}
