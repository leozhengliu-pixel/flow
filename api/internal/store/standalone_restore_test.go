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
