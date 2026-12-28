package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentSearchBatchSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	docs := make([]domain.Document, 320)
	for i := range docs {
		id := fmt.Sprintf("garden-%03d", i)
		docs[i] = domain.Document{ID: id, SlugID: id, Title: "Orchard harvest", Content: "original", Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
	}
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "workspace fixture"), "documents"), workspace, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = docs
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ResetMetadataCatalogBackfill(ctx, workspace, "documents"); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
	if phase, omissions, found := scaleCatalogCheckpoint(t, f, workspace, "documents"); !found || phase != 2 || omissions != 0 {
		t.Fatal("document catalog incomplete")
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	policy, access, err := f.IssueQueryAccess(ctx, workspace, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &access}, Types: map[string]bool{"document": true}, Terms: []string{"orchard", "harvest"}, Limit: 160, SkipSharedCache: true}
	t.Run("cancel between chunks", func(t *testing.T) {
		run, cancel := context.WithCancel(t.Context())
		defer cancel()
		chunks, texts := 0, 0
		run = WithSQLStatementObserver(run, func(sql string) {
			if strings.Contains(sql, "record_key,SUBSTR(") {
				texts++
			}
		})
		run = WithSearchMetadataTiming(run, func(phase string, _ time.Duration) {
			if phase == "visibility" {
				chunks++
				cancel()
			}
		})
		_, err := view.SearchMetadata(run, policy, q)
		if !errors.Is(err, context.Canceled) || chunks != 1 || texts != 0 {
			t.Fatalf("chunks=%d text reads=%d err=%v", chunks, texts, err)
		}
	})
	for _, limit := range []int{40, 64, 65, 128, 129, 160, 192, 193, 200, 201} {
		t.Run(fmt.Sprintf("limit-%d", limit), func(t *testing.T) {
			req := q
			req.Limit = limit
			pages, branches, chunks, texts := 0, 0, 0, 0
			run := WithSQLStatementObserver(t.Context(), func(statement string) {
				if page, ok := searchCatalogPageSelection(statement); ok {
					pages++
					branches += strings.Count(page, "metadata_search_documents")
					if f.dialect == "mysql" && strings.Count(page, mysqlMetadataTermMatch) != 2 {
						t.Error("expected one MATCH per term")
					}
				}
				if strings.Contains(statement, "record_key,SUBSTR(") {
					texts++
				}
			})
			run = WithSearchMetadataTiming(run, func(phase string, _ time.Duration) {
				if phase == "visibility" {
					chunks++
				}
			})
			got, err := view.SearchMetadata(run, policy, req)
			if err != nil || len(got.Documents) != limit {
				t.Fatalf("documents=%d err=%v", len(got.Documents), err)
			}
			for i, d := range got.Documents {
				if d.ID != docs[i].ID || d.Content != "original" {
					t.Fatalf("changed document %d", i)
				}
			}
			wantChunks := (limit + 63) / 64
			wantPages := wantChunks
			if f.dialect != "sqlite" && limit <= 200 {
				wantPages = 1
			}
			if pages != wantPages || branches != 2*wantPages || chunks != wantChunks || texts != 1 {
				t.Fatalf("pages=%d want %d, term branches=%d, chunks=%d want %d, text reads=%d", pages, wantPages, branches, chunks, wantChunks, texts)
			}
		})
	}
	t.Run("peer edit", func(t *testing.T) {
		// Commit from a separate connection after the first visibility pass.
		// Both the next shell and the accepted text must use the first view.
		edited := docs[95]
		edited.Title, edited.Content = "Orchard harvest revised", "revised"
		wrote := false
		run := WithSearchMetadataTiming(t.Context(), func(phase string, _ time.Duration) {
			if phase == "visibility" && !wrote {
				putSearchFixture(t, f, "documents", edited.ID, edited)
				wrote = true
			}
		})
		for _, want := range []domain.Document{docs[95], edited} {
			got, err := view.SearchMetadata(run, policy, q)
			if err != nil || !wrote || len(got.Documents) != 160 {
				t.Fatalf("edit=%t documents=%d err=%v", wrote, len(got.Documents), err)
			}
			if d := got.Documents[95]; d.ID != want.ID || d.Title != want.Title || d.Content != want.Content {
				t.Fatalf("mixed snapshot: %q %q %q", d.ID, d.Title, d.Content)
			}
			run = t.Context()
		}
	})
}
