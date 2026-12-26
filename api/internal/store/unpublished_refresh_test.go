package store

import (
	"context"
	"testing"
)

func TestBehindCopyWithMatchingRevision(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	source, err := view.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	source.behind.Store(true)
	err = view.withColdMutationStore(t.Context(), ws, func(ctx context.Context, facade *SQLiteStore) error {
		facade.writeMu.Lock()
		defer facade.writeMu.Unlock()
		if _, err := facade.refreshColdFullWriteLocked(ctx); err != nil {
			return err
		}
		if _, ok := facade.copyRevisions[ws]; ok {
			t.Error("the cold writer certified a copy marked behind")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	view.writeMu.Lock()
	err = view.reloadResidentWorkspaceLogical(t.Context(), ws, true)
	view.writeMu.Unlock()
	if err != nil || view.WorkspaceUnpublished(ws) {
		t.Fatalf("locked refresh left the copy behind: %v", err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "after locked refresh")
}
