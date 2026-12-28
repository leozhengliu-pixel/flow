package store

import (
	"context"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestDocumentDirectoryPinnedSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, userID := f.data.Workspace.URLKey, f.data.Viewer.ID
	seed := func(t *testing.T, content string) {
		t.Helper()
		err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.document_snapshot", "", nil, func(data *domain.Bootstrap) error {
			data.Documents = []domain.Document{{ID: "document", Title: "Snapshot", Content: content, Creator: data.Viewer, Revisions: []domain.DocumentRevision{{ID: "revision", Content: "history", Author: data.Viewer}}}}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	seed(t, "installed")
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	for _, content := range []string{"installed", "committed"} {
		t.Run(content, func(t *testing.T) {
			if content == "committed" {
				seed(t, content)
			}
			read, err := view.BeginIssueReadSnapshot(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			ctx := read.Context()
			before := view.MetadataWorkUsedForTesting()
			held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
			if len(held.metadata.Documents) != 0 {
				t.Fatal("policy unexpectedly contains documents")
			}
			filtered, err := view.BeginDocumentDirectoryRead(ctx, workspace, userID, nil, "Diary")
			if err != nil {
				t.Fatal(err)
			}
			if len(filtered.Entries) != 0 || len(filtered.nodes) != 0 || len(filtered.Data.Documents) != 0 {
				t.Error("icon filter retained an unrelated document")
			}
			filtered.Close()
			plain, err := view.BeginDocumentDirectoryRead(ctx, workspace, userID, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer plain.Close()
			if len(plain.Entries) != 1 {
				t.Fatalf("plain directory entries %d", len(plain.Entries))
			}
			body, err := plain.LoadPageItem(ctx, plain.Entries[0].Ordinal)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			if body.Document.Content != content || len(body.Document.Revisions) != 1 || body.Document.Revisions[0].Content != "history" {
				t.Fatal("directory body or revision came from the wrong source")
			}
			body.Close()
			page, err := view.BeginResourceDirectoryRead(ctx, workspace, userID, nil, "documents", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer page.Close()
			if len(page.Data.Documents) != 1 {
				t.Fatalf("connection entries %d", len(page.Data.Documents))
			}
			item, err := page.Load(ctx, ResourceDirectoryToken{Ordinal: 0, Child: -1})
			if err != nil {
				t.Fatal(err)
			}
			defer item.Close()
			if item.Document.Content != content || len(item.Document.Revisions) > 0 {
				t.Fatal("connection body or history projection is incorrect")
			}
			item.Close()
			// A caller cannot replace the SQL owner or smuggle a precomputed
			// handoff from a different revision into a pinned page.
			if got, err := view.BeginResourceDirectoryRead(ctx, workspace, userID, nil, "documents", &held.metadata); got != nil || !errors.Is(err, ErrPeerSnapshotRequired) {
				got.Close()
				t.Fatalf("accepted a caller projection: %v", err)
			}
			held.reader = &sqlTx{database: view.db}
			other := context.WithValue(ctx, workspaceReadKey{}, held)
			if got, err := view.BeginDocumentDirectoryRead(other, workspace, userID, nil); got != nil || !errors.Is(err, ErrPeerSnapshotRequired) {
				got.Close()
				t.Fatalf("accepted replaced transaction: %v", err)
			}
			if err := page.Validate(other); !errors.Is(err, ErrPeerSnapshotRequired) {
				t.Fatalf("page validated under replaced transaction: %v", err)
			}
			page.Close()
			plain.Close()
			if got := view.MetadataWorkUsedForTesting(); got != before {
				t.Fatalf("retained directory work: before=%d after=%d", before, got)
			}
			if _, err := read.End(); err != nil {
				t.Fatal(err)
			}
			if err := read.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
