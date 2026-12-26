package store

import (
	"context"
	"errors"
	"strings"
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

func TestStandaloneRestoreDuplicateVersions(t *testing.T) {
	for _, phase := range []string{"preparation", "commit"} {
		t.Run(phase, func(t *testing.T) {
			f := newStandaloneFixture(t)
			if f.dialect != "sqlite" {
				return
			}
			_, view, ws := seedRestoreFixture(t, f.scaleFixture, f.ws, false)
			insert := func(key any) {
				t.Helper()
				if _, err := f.db.ExecContext(t.Context(), "INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,'documents',?,7,1)", ws, key); err != nil {
					t.Fatal(err)
				}
			}
			insert(restorePeerDocumentID)
			want := 1
			if phase == "preparation" {
				insert([]byte(restorePeerDocumentID))
				want = 0
			}
			var preparations, callbacks, commits int
			ctx := WithSQLStatementObserver(f.actor(t), func(q string) {
				if strings.Contains(q, "v.tombstone") {
					preparations++
				} else if strings.Contains(q, "COUNT(*),MAX(CASE WHEN deleted=1 THEN version END) FROM record_versions") {
					commits++
				}
			})
			err := view.RestorePortfolioDocument(ctx, ws, restorePeerEntryID, func(data *domain.Bootstrap, doc *domain.Document) error {
				callbacks++
				if phase == "commit" && callbacks == 1 {
					insert([]byte(restorePeerDocumentID))
				}
				doc.Version++
				data.Documents = []domain.Document{*doc}
				data.Trash = nil
				return nil
			})
			if !errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, ErrConcurrentWrite) || preparations != 1 || callbacks != want || commits != want {
				t.Fatalf("preparations=%d callbacks=%d commit checks=%d err=%v", preparations, callbacks, commits, err)
			}
		})
	}
}
