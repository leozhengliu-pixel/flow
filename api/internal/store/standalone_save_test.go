package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestStandaloneDocumentSave(t *testing.T) {
	for _, field := range []string{"title", "content", "SQL", "linked"} {
		t.Run(field, func(t *testing.T) {
			checkStandaloneWrite(t, 1, 0, func(t *testing.T, f standaloneFixture) func(context.Context) error {
				id := "ci-doc-2"
				if field == "linked" {
					id = "document_standalone_link"
					projectLinkWrite(t, projectLinkCreate(f.view, f.ws, id, []string{summaryProjectID}, time.Now().UTC()))
					f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
				}
				if f.view.standaloneSQLite() && (field == "SQL" || field == "linked") {
					f.holdSnapshot(t, t.Context())
					f.holdSnapshot(t, t.Context())
				}
				return func(ctx context.Context) error {
					req := DocumentUpdateWriteRequest{Ref: id, EditorSave: true, InstalledCopy: field != "SQL" && field != "linked", EditorSessionToken: f.token,
						PrepareEditorSave: func(context.Context, domain.Bootstrap, string) error { return nil }}
					out := &residentWriteOutcome{}
					handled, err := f.view.writeResidentDocument(withMutationAggregateID(ctx, id), f.ws, "document.updated", nil, &documentUpdateImageProfile{request: req}, func(data *domain.Bootstrap) (string, error) {
						if field == "content" {
							data.Documents[0].Content = "new text"
						} else {
							data.Documents[0].Title = "new title"
						}
						if field == "linked" {
							found := false
							for i := range data.Projects {
								for j, resource := range data.Projects[i].Resources {
									if data.Projects[i].ID == summaryProjectID && resource.ID == id {
										data.Projects[i].Resources[j].Title = data.Documents[0].Title
										found = true
									}
								}
							}
							if !found {
								t.Fatal("missing linked project resource")
							}
						}
						return id, nil
					}, false, out)
					if err == nil && (!handled || !out.written) {
						t.Fatal("save did not commit")
					}
					return err
				}
			})
		})
	}
}
