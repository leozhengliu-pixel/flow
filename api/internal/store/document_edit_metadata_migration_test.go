package store

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentEditMetadataMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()
	fixture := seedLegacyDocuments(t, repo)
	known, unknown, created := "doc_team_owner", "doc_team_shared", "doc_no_team"
	editor := domain.User{ID: "usr_editor", Name: "Editor", DisplayName: "Editor", AvatarURL: "https://example.test/editor"}
	if err := repo.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), accessWorkspace, "test.document_edit_metadata", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Documents {
			doc := &data.Documents[i]
			switch doc.ID {
			case known:
				doc.UpdatedAt = doc.CreatedAt.Add(time.Hour)
				doc.Revisions = []domain.DocumentRevision{{ID: "known-revision", DocumentID: doc.ID, Author: editor, CreatedAt: doc.UpdatedAt}}
			case created:
				doc.Version = 1
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Complete the earlier ACL migration before comparing the edit migration.
	if err := repo.runDataMigrations(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Revision bodies may be stored separately from the document row.
	type editMetadata struct {
		UpdatedAt   time.Time
		UpdatedBy   *domain.DocumentEditor
		Restricted  bool
		Permissions []domain.DocumentPermission
	}
	readMetadata := func(id string) editMetadata {
		t.Helper()
		var document editMetadata
		if err := json.Unmarshal(storedDocumentRecord(t, repo, "documents", id), &document); err != nil {
			t.Fatal(err)
		}
		return document
	}
	before := map[string]editMetadata{}
	for _, id := range []string{known, unknown, created} {
		before[id] = readMetadata(id)
	}
	if _, err := repo.db.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE version=?`, documentEditMetadataMigrationVersion); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	repo = reopened
	for id, want := range map[string]string{known: editor.ID, unknown: "", created: fixture.creator.ID} {
		doc := readMetadata(id)
		got := ""
		if doc.UpdatedBy != nil {
			got = doc.UpdatedBy.ID
		}
		if got != want || doc.Restricted || !doc.UpdatedAt.Equal(before[id].UpdatedAt) || !slices.Equal(doc.Permissions, before[id].Permissions) {
			t.Fatalf("migration changed access or attributed %s to %q, want %q", id, got, want)
		}
	}
	records := documentAccessRecords(t, repo)
	if err := repo.migrateDocumentEditMetadata(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !recordsEqual(records, documentAccessRecords(t, repo)) {
		t.Fatal("edit metadata migration rewrote records on a second run")
	}
}
