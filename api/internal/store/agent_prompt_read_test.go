package store

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A stored document can keep its body packed in another record, or let its
// current version refer to the document's body. An agent prompt reads both.
func TestAgentPromptReadsStoredDocumentBodies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prompt.db")
	for _, packed := range []bool{false, true} {
		name := map[bool]string{false: "version refers to the document", true: "packed"}[packed]
		t.Run(name, func(t *testing.T) {
			config := DatabaseConfig{Driver: "sqlite", Path: path, FixtureProfile: "test", FixturePassword: "test-password", DocumentCheckpoints: new(packed), SearchIndexMaxChars: 1000}
			if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "" && driver != "sqlite" {
				config.Driver, config.URL, config.MaxOpenConns = driver, os.Getenv("FLOW_TEST_DATABASE_URL"), 4
				if packed {
					config.DocumentCheckpoints = nil
				}
			}
			repo, err := OpenDatabase(config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })
			id := idgen.New("prompt-doc-")
			workspace := strings.ReplaceAll(id, "_", "-")
			policy, err := repo.CreateWorkspace(t.Context(), "Agent prompt", workspace, "us")
			if err != nil {
				t.Fatal(err)
			}
			content, history := strings.Repeat("current body ", 20_000), strings.Repeat("earlier body ", 20_000)
			if packed {
				content = strings.Repeat("current body ", packedDocumentMin/10)
			}
			if err := repo.MutateWorkspace(WithColdWork(t.Context(), "agent prompt fixture"), workspace, "document.created", id, nil, func(data *domain.Bootstrap) error {
				data.Documents = append(data.Documents, domain.Document{
					ID: id, SlugID: id + "-slug", Title: "Brief", Content: content, ContentState: "AAA=", Version: 1, ContentVersion: 1, Creator: data.Viewer,
					Revisions: []domain.DocumentRevision{{ID: id + "-current", Content: content, ContentState: "AAA=", Title: "Brief"}, {ID: id + "-old", Content: history}},
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var raw []byte
			if err := repo.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if isPackedDocumentRecord("documents", raw) != packed || !packed && !bytes.Contains(raw, documentMarkerBytes) {
				t.Fatalf("the document is stored in another form: %.200s", raw)
			}
			for _, selection := range []AgentPromptSelection{{Documents: []string{id}}, {DocumentLinks: []string{id + "-slug"}}} {
				selection.Unrestricted = true
				read, err := repo.ReadAgentPromptRecords(context.Background(), policy, selection)
				if err != nil {
					t.Fatalf("%+v: %v", selection, err)
				}
				if len(read.Data.Documents) != 1 {
					t.Fatalf("%+v returned %d documents", selection, len(read.Data.Documents))
				}
				doc := read.Data.Documents[0]
				if doc.ID != id || doc.Content != content || len(doc.Revisions) != 2 || doc.Revisions[0].Content != content || doc.Revisions[1].Offloaded["body"].Key == "" {
					t.Errorf("%+v lost the body or the history", selection)
				}
				read.Close()
			}
		})
	}
}
