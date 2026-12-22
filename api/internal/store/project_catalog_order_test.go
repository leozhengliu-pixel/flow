package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSummaryCatalogOrder(t *testing.T) {
	for _, large := range []bool{false, true} {
		name := "inline"
		if large {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			if large {
				project := documentPointStoredProject(t, f, summaryProjectID)
				project.Description = strings.Repeat("x", 2*metadataRecordChunkBytes)
				project.ProgressHistory = []domain.ProjectProgressHistoryPoint{{Date: project.CreatedAt, Value: 12}}
				tx := beginFenceTx(t, f.SQLiteStore)
				journalScalePut(t, tx, ws, "projects", project.ID, project)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				view = coldIncrementalReloadedView(t, f, ws)
			}

			// Exercise the portable journal on SQLite as well.
			hook := recordJournalCommitHook(func(context.Context, *sqlTx, string, []RecordDelta) error { return nil })
			f.db.journalCommitHook.Store(&hook)
			defer f.db.journalCommitHook.Store(nil)
			var order []string
			chunks := 0
			ctx := WithSQLStatementArgsObserverForTesting(summaryEditContext(t.Context(), f.data.Viewer), func(q string, args []any) {
				switch {
				case len(order) > 0 && strings.HasPrefix(q, "SELECT SUBSTR(") && strings.Contains(q, "FROM workspace_metadata_records") && len(args) == 5 && args[3] == "projects" && args[4] == summaryProjectID:
					if order[len(order)-1] != "input" {
						t.Error("canonical chunk read under the collection checkpoint")
					}
					chunks++
				case strings.Contains(q, "UPDATE metadata_catalog_collections SET revision=? WHERE workspace_key=? AND field=?") && len(args) == 3 && args[2] == "projects":
					order = append(order, "checkpoint")
				case strings.Contains(q, "FROM workspace_metadata_records") && strings.Contains(q, "collection_order") && strings.Contains(q, "LENGTH(") && len(args) >= 3 && args[len(args)-1] == summaryProjectID && args[len(args)-2] == "projects":
					order = append(order, "input")
				case strings.Contains(q, "SELECT omitted FROM metadata_catalog WHERE") && len(args) == 3 && args[2] == summaryProjectID:
					order = append(order, "omitted")
				case strings.Contains(q, "INSERT INTO metadata_catalog(") && len(args) > 2 && args[1] == "projects" && args[2] == summaryProjectID:
					order = append(order, "write")
				}
			})
			if err := editSummary(ctx, view, ws, "directory-order", nil); err != nil {
				t.Fatal(err)
			}
			var raw []byte
			if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, summaryProjectID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var version string
			var n int
			if err := f.db.QueryRowContext(t.Context(), "SELECT version,body_bytes FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?", ws, summaryProjectID).Scan(&version, &n); err != nil {
				t.Fatal(err)
			}
			if version != metadataFingerprint(raw) || n != len(raw) {
				t.Fatal("catalog does not match the complete canonical record")
			}
			t.Logf("project catalog order=%v bytes=%d chunks=%d", order, n, chunks)
			if large && (chunks < 2 || n <= metadataRecordChunkBytes*2) {
				t.Fatal("fixture did not exercise streamed input")
			}
			if !large && chunks != 0 {
				t.Fatal("small record read twice")
			}
			if strings.Join(order, ",") != "input,checkpoint,omitted,write" {
				t.Fatal("expected one input before taking the collection checkpoint and an omission recheck afterwards")
			}
			// An error after the catalog write must roll back the checkpoint,
			// record and derived row atomically.
			var revision string
			const checkpoint = "SELECT revision FROM metadata_catalog_collections WHERE workspace_key=? AND field='projects'"
			if err := f.db.QueryRowContext(t.Context(), checkpoint, ws).Scan(&revision); err != nil {
				t.Fatal(err)
			}
			injected := errors.New("after projection")
			fail := recordJournalCommitHook(func(_ context.Context, _ *sqlTx, _ string, deltas []RecordDelta) error {
				for _, d := range deltas {
					if d.Key.Kind == "projects" && d.Key.ID == summaryProjectID {
						return injected
					}
				}
				return nil
			})
			f.db.journalCommitHook.Store(&fail)
			if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), view, ws, "must roll back", nil); !errors.Is(err, injected) {
				t.Fatalf("expected injected error: %v", err)
			}
			f.db.journalCommitHook.Store(nil)
			var after, afterVersion string
			if err := f.db.QueryRowContext(t.Context(), checkpoint, ws).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if err := f.db.QueryRowContext(t.Context(), "SELECT version FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?", ws, summaryProjectID).Scan(&afterVersion); err != nil {
				t.Fatal(err)
			}
			if after != revision || afterVersion != version || documentPointStoredProject(t, f, summaryProjectID).Summary != "directory-order" {
				t.Fatal("partial catalog transaction")
			}
		})
	}
}

// Reordering two projects across a page boundary must invalidate the
// original cursor even when neither the key set nor omissions changed.
func TestProjectSummaryCatalogCursor(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	for i := 0; i < 10; i++ {
		progress, err := view.BackfillMetadataCatalog(t.Context(), ws, "projects")
		if err != nil {
			t.Fatal(err)
		}
		if progress.Complete {
			break
		}
	}
	q := PageRequest{Kind: "projects", Order: "updatedAt", Limit: 1}
	before, err := view.ReadMetadataCatalogPage(t.Context(), ws, q)
	if err != nil || len(before.Items) != 1 || before.Next == "" || before.Items[0].Key.ID == summaryProjectID {
		t.Fatalf("missing page boundary: %v", err)
	}
	if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), view, ws, "reorder", nil); err != nil {
		t.Fatal(err)
	}
	after, err := view.ReadMetadataCatalogPage(t.Context(), ws, q)
	if err != nil || len(after.Items) != 1 || after.Items[0].Key.ID != summaryProjectID || after.Revision == before.Revision {
		t.Fatalf("new first page missing edit: %v", err)
	}
	q.Cursor = before.Next
	if _, err := view.ReadMetadataCatalogPage(t.Context(), ws, q); !errors.Is(err, ErrMetadataCursor) {
		t.Fatalf("old cursor silently skipped an edited project: %v", err)
	}
}
