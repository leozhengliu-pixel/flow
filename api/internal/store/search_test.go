package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestNativeSearchRepairOutcomes(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw17-search-")
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "projects"), workspace, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		for index := range 270 {
			item := domain.Project{ID: fmt.Sprintf("%s-%03d", prefix, index), Name: "Searchable title"}
			if index == 0 {
				item.Description = strings.Repeat("complete large indexed body ", 18000) + "NeedleAtEnd"
			}
			data.Projects = append(data.Projects, item)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	source, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.releaseMetadataLogicalSources()
	hash := func() [32]byte {
		t.Helper()
		digest := sha256.New()
		if err := f.StreamMetadataRecords(t.Context(), workspace, "projects", func(key RecordKey, reader io.Reader) error {
			_, _ = io.WriteString(digest, key.ID)
			_, err := io.Copy(digest, reader)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return [32]byte(digest.Sum(nil))
	}
	before := hash()
	repair := func() {
		t.Helper()
		if err := source.migrateMetadataSearchIndex(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, completed := range []int{0, 1} {
		if _, err := f.db.ExecContext(t.Context(), `UPDATE metadata_search_documents SET content='stale body' WHERE workspace_key=? AND field='projects'`, workspace); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'projects',?,'orphan') ON CONFLICT DO NOTHING`, workspace, prefix+"-orphan"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `UPDATE metadata_search_migration_checkpoints SET completed=?,last_record_key='' WHERE workspace_key=?`, completed, workspace); err != nil {
			t.Fatal(err)
		}
		// A completed checkpoint is reconciled again only under changed rules.
		if _, err := f.db.ExecContext(t.Context(), `DELETE FROM metadata_search_index_rules WHERE workspace_key=?`, workspace); err != nil {
			t.Fatal(err)
		}
		repair()
		var mismatches, total, retainedNeedle int
		if source.dialect == "mysql" {
			// MySQL repairs write the application's text.
			mismatches = searchApplicationTextMismatches(t, f, workspace)
		} else if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_metadata_records r LEFT JOIN metadata_search_documents d
				ON d.workspace_key=r.workspace_key AND d.field=r.field AND d.record_key=r.record_key
				WHERE r.workspace_key=? AND r.field='projects' AND (d.record_key IS NULL OR d.content<>`+source.metadataSearchContent("r.data")+`)`, workspace).Scan(&mismatches); err != nil {
			t.Fatal(err)
		}
		if mismatches != 0 {
			t.Fatalf("search repair mismatches=%d", mismatches)
		}
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects'`, workspace).Scan(&total); err != nil || total != 270 {
			t.Fatalf("search repair rows=%d err=%v", total, err)
		}
		// PostgreSQL stores lowercase search copies and LIKE is case-sensitive.
		needle := "%NeedleAtEnd%"
		if source.dialect == "postgres" {
			needle = strings.ToLower(needle)
		}
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND content LIKE ?`, workspace, needle).Scan(&retainedNeedle); err != nil || retainedNeedle != 1 {
			t.Fatalf("search repair retained the large body tail in %d rows, want 1: %v", retainedNeedle, err)
		}
		if hash() != before {
			t.Fatal("search repair rewrote canonical metadata")
		}
	}
	checkpoint := prefix + "-127"
	if _, err := f.db.ExecContext(t.Context(), `DELETE FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key>?`, workspace, checkpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE metadata_search_migration_checkpoints SET completed=0,last_record_key=? WHERE workspace_key=? AND field='projects'`, checkpoint, workspace); err != nil {
		t.Fatal(err)
	}
	repair()
	var total int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects'`, workspace).Scan(&total); err != nil || total != 270 || hash() != before {
		t.Fatalf("nonzero repair checkpoint did not resume the tail: rows=%d err=%v", total, err)
	}
	if source.WorkspaceMetadataDecodes() != 0 || source.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("native SQL search repair decoded complete metadata or leaked admission")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := source.migrateMetadataSearchIndex(cancelled); !errors.Is(err, context.Canceled) ||
		source.MetadataWorkUsedForTesting() != 0 || hash() != before {
		t.Fatal("cancelled native repair changed canonical metadata or leaked admission", err)
	}
}

// searchApplicationTextMismatches counts the projects of workspace whose
// search document is missing or differs from the application's text.
func searchApplicationTextMismatches(t *testing.T, f scaleFixture, workspace string) int {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `SELECT r.data,d.content FROM workspace_metadata_records r LEFT JOIN metadata_search_documents d
		ON d.workspace_key=r.workspace_key AND d.field=r.field AND d.record_key=r.record_key
		WHERE r.workspace_key=? AND r.field='projects'`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	mismatches := 0
	for rows.Next() {
		var raw []byte
		var content *string
		if err := rows.Scan(&raw, &content); err != nil {
			t.Fatal(err)
		}
		if content == nil || *content != capSearchText(metadataSearchText(raw), f.db.searchMaxChars) {
			mismatches++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return mismatches
}
