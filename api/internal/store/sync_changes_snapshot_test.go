package store

import (
	"context"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestSyncChangesSnapshotSequencing(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	view := f.SQLiteStore
	if !view.BoundedMetadataEnabled() {
		var err error
		view, err = f.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
	}
	after := scaleHead(t, f)
	// Lose the writer between commit and numbering. On SQLite numbering
	// already happened in the business transaction.
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) { tx.sequencing = nil }})
	t.Cleanup(func() { f.db.commitHooks.Store(nil) })
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, workspace, "projects", "p09-project", domain.Project{ID: "p09-project", Name: "Committed"})
	event := scaleEvent(t, f, tx, []byte(`{"name":"Committed"}`))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.db.commitHooks.Store(nil)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE domain_event_sequencing SET created_ms=0 WHERE workspace_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if f.dialect != "sqlite" && f.DomainEventSeq(t.Context(), event) != 0 {
		t.Fatal("fixture did not interrupt post-commit numbering")
	}
	probe, err := view.BeginIssueReadSnapshot(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := view.SyncChangesNeedRescue(probe.Context(), workspace)
	probe.Close()
	if err != nil || needed != (f.dialect != "sqlite") {
		t.Fatalf("rescue before numbering=%v err=%v", needed, err)
	}
	for range 2 {
		if err := view.PrepareSyncChangesRead(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
	}
	if f.DomainEventSeq(t.Context(), event) == 0 {
		t.Fatal("the committed event still lacked a cursor when opening the read")
	}
	read, err := view.BeginIssueReadSnapshot(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	ctx := read.Context()
	if needed, err := view.SyncChangesNeedRescue(ctx, workspace); err != nil || needed {
		t.Fatalf("rescue after numbering=%v err=%v", needed, err)
	}
	if _, err := view.SyncChangesNeedRescue(ctx, workspace+"-other"); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Fatalf("mismatched workspace: %v", err)
	}
	if err := view.PrepareSyncChangesRead(ctx, workspace); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Fatalf("attempted to rescue sequencing inside a read transaction: %v", err)
	}
	page, err := view.ReadCommittedChanges(ctx, id, after, 1, 4096)
	if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) != 1 || page.Head == after || page.Next != page.Head || page.Transactions[0].Seq != page.Next {
		t.Fatalf("recovered page has %d transactions, next=%q head=%q err=%v", len(page.Transactions), page.Next, page.Head, err)
	}
	empty, err := view.ReadCommittedChanges(ctx, id, page.Next, 1, 4096)
	if err != nil || empty.ResyncRequired || empty.HasMore || len(empty.Transactions) != 0 || empty.Next != page.Head {
		t.Fatal("replaying the rescued cursor produced another change")
	}
	if _, err := view.ReadCommittedChanges(ctx, "other", after, 1, 4096); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Fatalf("journal escaped its workspace: %v", err)
	}
	replaced := ctx.Value(workspaceReadKey{}).(workspaceRead)
	replaced.reader = &sqlTx{database: view.db}
	wrong := context.WithValue(ctx, workspaceReadKey{}, replaced)
	if _, err := view.ReadCommittedChanges(wrong, id, after, 1, 4096); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Fatalf("journal accepted a replaced transaction: %v", err)
	}
	if _, err := read.End(); err != nil {
		t.Fatal(err)
	}
	if err := read.Validate(); err != nil {
		t.Fatal(err)
	}
}
