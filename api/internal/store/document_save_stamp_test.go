package store

import (
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestDocumentSaveRootStamp(t *testing.T) {
	check := func(t *testing.T, view *SQLiteStore, ws string, source *metadataLogicalSource, inline bool, want ...bool) {
		t.Helper()
		var parses []bool
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			if !strings.Contains(q, "projects.live") {
				return
			}
			for _, part := range []string{"record_journal_coverage", "record_journal_event_pending", "workspaceSettings", "field='documents'", "projects.total"} {
				if !strings.Contains(q, part) {
					t.Errorf("stamp lost %s", part)
				}
			}
			parses = append(parses, strings.Contains(q, metadataCollectionsKey))
		})
		e := residentDocumentEdit{store: view, workspace: ws, owner: &ResourceRead{store: view, source: source}}
		save := documentSaveStamp{id: "ci-doc-0"}
		stamp, epoch, err := e.saveAccessStamp(ctx, &save)
		if err != nil || epoch == "" || (stamp != source.Stamp()) != inline || save.fields.NeedsInstalledWrite() != inline {
			t.Fatalf("stamp=%v base=%v inline=%t err=%v", stamp, source.Stamp(), save.fields.NeedsInstalledWrite(), err)
		}
		if !slices.Equal(parses, want) {
			t.Fatalf("root checks %v want %v", parses, want)
		}
	}
	for _, field := range []string{"documents", "projects", "behind"} {
		t.Run(field, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			source, err := view.retainMetadataLogicalSource(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			full := view.RecordJournalCapture() == RecordJournalCaptureApplication
			check(t, view, ws, source, false, full)
			if field == "behind" {
				source.behind.Store(true)
				check(t, view, ws, source, false, true)
				return
			}
			// Another writer moves the collection into the root after the
			// save has acquired its installed source.
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.inline", "", nil, func(data *domain.Bootstrap) error {
				if field == "documents" {
					data.Documents = append(data.Documents, data.Documents[0])
				} else {
					data.Projects = append(data.Projects, data.Projects[0])
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if full {
				check(t, view, ws, source, true, true)
			} else {
				check(t, view, ws, source, true, false, true)
			}
		})
	}
	if config := journalScaleDatabaseConfig(t); config.Driver == "mysql" {
		t.Run("application", func(t *testing.T) {
			repo := openCaptureStore(t, config, RecordJournalCaptureApplication)
			if repo.db.captureTriggers.Load() {
				t.Cleanup(func() { openCaptureStore(t, config, RecordJournalCaptureTriggers).Close() })
			}
			_, view, ws := coldIncrementalSeed(t, seedJournalScaleDatabase(t, repo))
			if view.RecordJournalCapture() != RecordJournalCaptureApplication {
				t.Fatal("expected application capture")
			}
			source, err := view.retainMetadataLogicalSource(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			check(t, view, ws, source, false, true)
		})
	}
}
