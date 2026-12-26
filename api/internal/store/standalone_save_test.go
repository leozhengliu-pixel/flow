package store

import (
	"context"
	"testing"

	"flow/api/internal/domain"
)

func TestStandaloneDocumentSave(t *testing.T) {
	for _, field := range []string{"title", "content", "SQL"} {
		t.Run(field, func(t *testing.T) {
			checkStandaloneWrite(t, 1, 0, func(t *testing.T, f standaloneFixture) func(context.Context) error {
				const id = "ci-doc-2"
				return func(ctx context.Context) error {
					req := DocumentUpdateWriteRequest{Ref: id, EditorSave: true, InstalledCopy: field != "SQL", EditorSessionToken: f.token,
						PrepareEditorSave: func(context.Context, domain.Bootstrap, string) error { return nil }}
					out := &residentWriteOutcome{}
					handled, err := f.view.writeResidentDocument(withMutationAggregateID(ctx, id), f.ws, "document.updated", nil, &documentUpdateImageProfile{request: req}, func(data *domain.Bootstrap) (string, error) {
						if field == "content" {
							data.Documents[0].Content = "new text"
						} else {
							data.Documents[0].Title = "new title"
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
