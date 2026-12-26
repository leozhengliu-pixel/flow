package store

import (
	"context"
	"testing"

	"flow/api/internal/domain"
)

func TestStandaloneDocumentRestore(t *testing.T) {
	checkStandaloneWrite(t, 1, 9, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		_, view, ws := seedRestoreFixture(t, f.scaleFixture, f.ws, false)
		return func(ctx context.Context) error {
			return view.RestorePortfolioDocument(ctx, ws, restorePeerEntryID, func(data *domain.Bootstrap, doc *domain.Document) error {
				if len(data.Trash) != 1 || doc == nil || doc.ID != restorePeerDocumentID {
					t.Fatal("wrong restore source")
				}
				doc.Version++
				data.Documents = []domain.Document{*doc}
				data.Trash = nil
				return nil
			})
		}
	})
}

func TestStandaloneRestoreBlobTombstone(t *testing.T) {
	f := newStandaloneFixture(t)
	if f.dialect != "sqlite" {
		return
	}
	_, view, ws := seedRestoreFixture(t, f.scaleFixture, f.ws, false)
	ctx := f.actor(t)
	if _, err := f.db.ExecContext(ctx, "INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,'documents',?,7,1)", ws, []byte(restorePeerDocumentID)); err != nil {
		t.Fatal(err)
	}
	f.db.SetMaxIdleConns(0)
	defer f.db.SetMaxIdleConns(1)
	before := f.db.Stats().MaxIdleClosed
	calls := 0
	err := view.RestorePortfolioDocument(ctx, ws, restorePeerEntryID, func(data *domain.Bootstrap, doc *domain.Document) error {
		calls++
		doc.Version++
		data.Documents = []domain.Document{*doc}
		data.Trash = nil
		return nil
	})
	if turns := f.db.Stats().MaxIdleClosed - before; err != nil || calls != 1 || turns != 1 {
		t.Fatalf("restore calls=%d writer checkouts=%d err=%v", calls, turns, err)
	}
}
