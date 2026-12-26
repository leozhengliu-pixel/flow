package store

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// A summary committed immediately after the editor measured its base must
// survive the save, including when the save renames another project's link.
func TestSavePredecessor(t *testing.T) {
	for _, mode := range []string{"after", "resources"} {
		t.Run(mode, func(t *testing.T) {
			f := newKeptIndexFixture(t)
			ctx, view, ws := t.Context(), f.view, f.ws
			if view.dialect == "sqlite" {
				t.Skip("SQLite serializes writers after the document lock")
			}
			ref := "ci-doc-2"
			if mode == "resources" {
				ref = "ci-doc-1"
			}
			prepareMetadataShards(t, ctx, f.db, ws)
			write := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
			hooks := &commitHooks{metadataShard: func(tx *sqlTx, _ string) int {
				if tx.checkEditorDeadline == nil {
					return 11
				}
				return 3
			}}
			defer f.db.commitHooks.Store(f.db.commitHooks.Swap(hooks))
			var crossed bool
			hooks.afterMetadataStamps = func(tx *sqlTx) {
				if tx.checkEditorDeadline == nil {
					return
				}
				c := tx.metadataCommitStamps[ws]
				crossed = c.missedPeer && c.ownAdvance == 1 && c.value.revision == c.base.revision+2
			}
			// The observer runs before each statement. The next one follows Scan.
			read, changed := false, false
			write = WithSQLStatementObserver(write, func(q string) {
				if read && !changed {
					changed = true
					if err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "first summary", nil); err != nil {
						t.Fatal(err)
					}
				}
				if strings.HasPrefix(q, "SELECT "+metadataStampColumns+", (") {
					read = true
				}
			})
			out := &residentWriteOutcome{}
			request := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: true}
			handled, err := view.writeResidentDocument(write, ws, "document.updated", nil, &documentUpdateImageProfile{request: request}, func(data *domain.Bootstrap) (string, error) {
				data.Documents[0].Title = "title after summary"
				for _, p := range data.Projects {
					for i, r := range p.Resources {
						if r.ID == ref {
							p.Resources[i].Title = data.Documents[0].Title
						}
					}
				}
				return ref, nil
			}, false, out)
			if err != nil || !handled || !out.written || !changed || !crossed {
				t.Fatalf("save handled=%t written=%t crossed=%t err=%v", handled, out.written, crossed, err)
			}
			if view.WorkspaceUnpublished(ws) {
				t.Fatal("expected direct installation")
			}
			checkSavedSummary(t, f, ref)
		})
	}
}

func checkSavedSummary(t *testing.T, f *keptIndexFixture, ref string) {
	t.Helper()
	coldIncrementalAssertExact(t, f.scaleFixture, f.view, f.ws, "summary and document")
	sql := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	doc, ok := f.view.DocumentByID(f.ws, ref)
	wantDoc, exists := sql.DocumentByID(f.ws, ref)
	if !ok || !exists || doc.Title != "title after summary" || !reflect.DeepEqual(doc, wantDoc) {
		t.Fatal("document read differs from SQL reload")
	}
	project, ok := f.view.ProjectByID(f.ws, summaryProjectID)
	wantProject, exists := sql.ProjectByID(f.ws, summaryProjectID)
	if !ok || !exists || project.Summary != "first summary" || !reflect.DeepEqual(project, wantProject) {
		t.Fatal("project read differs from SQL reload")
	}
}
