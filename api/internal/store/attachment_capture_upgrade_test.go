package store

import (
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestDocumentAttachmentDuringTriggerSwitchback(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL application capture")
	}
	for name, kept := range map[string]bool{"reinstalled": false, "overlap": true} {
		t.Run(name, func(t *testing.T) {
			config, f, view := applicationDocumentFixture(t, kept)
			if kept {
				// Pause the replacement after creating the second UPDATE
				// trigger, as in journal_schema.go's ensureMySQLRecordJournalTrigger.
				installed := false
				for _, spec := range recordJournalTriggerSpecs("mysql") {
					if spec.table == "workspace_metadata_records" && spec.event == "UPDATE" {
						spec.name += mysqlJournalTriggerSwapSuffix
						if err := f.installRecordJournalTrigger(t.Context(), spec); err != nil {
							t.Fatal(err)
						}
						installed = true
					}
				}
				if !installed {
					t.Fatal("missing metadata update trigger")
				}
			} else {
				peer := openCaptureStore(t, config, RecordJournalCaptureTriggers)
				defer peer.Close()
				if peer.RecordJournalCapture() != RecordJournalCaptureTriggers {
					t.Fatal("expected trigger capture on the second server")
				}
			}
			ws := f.data.Workspace.URLKey
			checked := false
			ctx := WithSQLStatementObserver(ContextWithActor(t.Context(), f.data.Viewer), func(q string) {
				if strings.Contains(q, "SELECT m.generation,v.version FROM record_versions") {
					checked = true
				}
			})
			err := view.AppendDocumentAttachment(ctx, ws, fencedAttachmentID, "file", func(data *domain.Bootstrap) error {
				return appendFencedFile(t, data, "file")
			})
			if err != nil {
				t.Fatalf("attachment append (checked stored version=%t): %v", checked, err)
			}
			doc := readFencedAttachment(t, f, ws, fencedAttachmentID)
			if doc.Content != "Original" || len(doc.Attachments) != 1 || doc.Attachments[0].ID != "file" {
				t.Fatal("expected the original body and one appended file")
			}
		})
	}
}
