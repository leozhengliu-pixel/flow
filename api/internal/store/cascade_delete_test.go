package store

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestCascadeDeleteCheckpoint(t *testing.T) {
	// Five keys fit SQLite's SQL commit. 145 force the Go flush across
	// two journal pages without a commit hook changing checkpoint reuse.
	for _, n := range []int{5, 145} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := journalScaleDatabase(t)
			ws := f.data.Workspace.URLKey
			seed := projectFixtureTx(t, f)
			keys := make([]string, n)
			for i := range keys {
				id := fmt.Sprintf("draft-%04d", i)
				keys[i] = id
				journalScalePut(t, seed, ws, "drafts", id, domain.Draft{ID: id, Type: "issue", UserID: f.data.Viewer.ID})
			}
			if err := seed.Commit(); err != nil {
				t.Fatal(err)
			}
			scaleFinish(t, f.SQLiteStore, ws, "drafts")
			q := PageRequest{Kind: "drafts", Limit: 1}
			before, err := f.ReadMetadataCatalogPage(t.Context(), ws, q)
			if err != nil || before.Revision == "" || before.Next == "" {
				t.Fatalf("missing initial checkpoint or cursor: %v", err)
			}
			q.Cursor = before.Next
			second, err := f.ReadMetadataCatalogPage(t.Context(), ws, q)
			if err != nil || len(second.Items) != 1 {
				t.Fatalf("initial continuation: %v", err)
			}
			head := scaleHead(t, f)
			stop := errors.New("stop after catalog flush")
			for _, failure := range []error{stop, nil} {
				var bound string
				var sqlCommit bool
				updates, deletes := 0, 0
				ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
					switch {
					case query == recordJournalPointCommitSQL:
						sqlCommit = true
					case strings.HasPrefix(query, "UPDATE metadata_catalog_collections SET revision=") && len(args) == 3 && args[1] == ws && args[2] == "drafts":
						updates++
						bound, _ = args[0].(string)
					case strings.HasPrefix(query, "DELETE FROM metadata_catalog_relations "), strings.HasPrefix(query, "DELETE FROM metadata_catalog "):
						if updates == 0 {
							t.Fatal("catalog delete preceded checkpoint update")
						}
						deletes++
					}
				})
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				for _, id := range keys {
					if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", ws, "drafts", id); err != nil {
						t.Fatal(err)
					}
				}
				err = tx.commitChecked(nil, func() error {
					_, revision, _, err := f.catalogPageStamp(ctx, tx, ws, "drafts")
					if err != nil || revision == "" || revision == before.Revision || revision != tx.journalToken {
						t.Fatalf("draft checkpoint does not match the flushed transaction: %v", err)
					}
					if f.dialect == "sqlite" && n == 5 {
						if !sqlCommit || updates != 0 || deletes != 0 {
							t.Fatal("expected the small SQL commit")
						}
					} else if updates != 1 || bound != revision || deletes != 2*n {
						t.Fatalf("Go flush updates=%d token matched=%t catalog deletes=%d", updates, bound == revision, deletes)
					}
					return failure
				})
				if !errors.Is(err, failure) {
					t.Fatalf("commit: got %v, want %v", err, failure)
				}
				next, err := f.ReadMetadataCatalogPage(t.Context(), ws, q)
				if failure != nil {
					if err != nil || next.Revision != before.Revision || !reflect.DeepEqual(next, second) || scaleHead(t, f) != head {
						t.Fatalf("rollback changed checkpoint, continuation or journal: %v", err)
					}
					continue
				}
				if !errors.Is(err, ErrMetadataCursor) {
					t.Fatalf("expected a stale draft cursor: %v", err)
				}
				q.Cursor = ""
				current, err := f.ReadMetadataCatalogPage(t.Context(), ws, q)
				if err != nil || current.Revision != tx.journalToken || len(current.Items) != 0 {
					t.Fatalf("committed draft checkpoint or catalog differs from flush: %v", err)
				}
			}
		})
	}
}

func TestCascadeDeleteAffectedRows(t *testing.T) {
	f, _ := userDraftsFixture(t)
	tx := projectFixtureTx(t, f)
	keys := []string{"draft-own", "draft-missing"}
	changes := []metadataRecordChange{
		{field: "drafts", key: keys[0], drop: true},
		{field: "drafts", key: keys[1], drop: true},
	}
	err := writeCascadePage(t.Context(), tx, f.data.Workspace.URLKey, "drafts", keys, issueReferences{}, changes)
	if !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("short draft delete: got %v, want concurrent write", err)
	}
}
