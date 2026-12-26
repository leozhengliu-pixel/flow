package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestScaleDocumentUnpackResumesAndPreservesHistory(t *testing.T) {
	config := DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "unpack.db")}
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "" && driver != "sqlite" {
		// Unpack visits the whole database, including rows from other workspaces.
		config = preparationDatabase(t)
	}
	if config.Driver == "mysql" {
		config.RecordJournalCapture = RecordJournalCaptureApplication
	}
	config.DocumentCheckpoints = new(false)
	ctx := t.Context()
	repo, err := OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if repo != nil {
			_ = repo.Close()
		}
	})
	user, _, err := repo.Register(ctx, "Unpack owner", idgen.New("unpack-")+"@example.test", "unpack-test-password")
	if err != nil {
		t.Fatal(err)
	}
	workspace := idgen.New("unpack-")
	created, err := repo.CreateWorkspace(ContextWithActor(ctx, user), "Document unpack", workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := repo.db.BeginTx(ctx, repo.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	before := map[string]json.RawMessage{
		"content":      json.RawMessage(`"Before \u8ba1\u5212"`),
		"contentData":  json.RawMessage(`{"type":"doc","content":[{"text":"before"}]}`),
		"contentState": json.RawMessage(`"AAABAgM="`),
	}
	after := json.RawMessage(`"After \u8ba1\u5212"`)
	revision, err := writePackedDocumentBody(ctx, tx, workspace, before)
	if err != nil {
		t.Fatal(err)
	}
	current, err := writePackedDocumentBody(ctx, tx, workspace, map[string]json.RawMessage{
		"content": after, "contentData": before["contentData"], "contentState": before["contentState"],
	})
	if err != nil {
		t.Fatal(err)
	}
	documentID, trashID, eventID := idgen.New("doc-"), idgen.New("trash-"), idgen.New("evt-")
	raw := []byte(`{"_documentBody":` + mustDocumentUnpackJSON(t, current) + `,"id":"` + documentID +
		`","title":"fixture","content":"prefix","revisions":[{"id":"current","_offloaded":{"body":"document"}},{"id":"older","_offloaded":{"body":` +
		mustDocumentUnpackJSON(t, revision) + `}}]}`)
	trash := []byte(`{"id":"` + trashID + `","resourceType":"document","payload":` + string(raw) + `}`)
	for _, row := range []struct {
		field, id string
		data      []byte
	}{{"documents", documentID, raw}, {"trash", trashID, trash}} {
		if err := writeMetadataRecordRow(ctx, tx, workspace, metadataRecordKey{row.field, row.id}, metadataRecord{data: row.data}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := insertDomainEvent(ctx, tx, domainEventRow{
		ID: eventID, Type: "document.updated", AggregateID: documentID,
		WorkspaceID: created.Workspace.ID, CreatedAt: formatStoredTime(time.Now()), Payload: []byte(`{}`), PreviousValues: raw,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_checkpoints(workspace_key,document_id,sequence_no,receipt,payload,total_bytes,first_at,updated_at)
		VALUES(?,?,1,'unpack-test',?,2,0,0)`, workspace, documentID, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo = nil

	reports := func(check bool) DocumentUnpackReport {
		t.Helper()
		report, err := UnpackDocuments(ctx, config, check, nil)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	if check := reports(true); !check.PendingCheckpoints || check.PackedRecords != 3 {
		t.Fatalf("check with a pending receipt = %+v", check)
	}
	if refused := reports(false); !refused.PendingCheckpoints || refused.ConvertedRecords != 0 {
		t.Fatalf("unpack crossed a pending receipt = %+v", refused)
	}
	repo, err = OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `DELETE FROM document_checkpoints WHERE workspace_key=? AND document_id=?`, workspace, documentID); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo = nil

	interrupted, stop := context.WithCancel(ctx)
	defer stop()
	partial, err := UnpackDocuments(interrupted, config, false, func(DocumentUnpackReport) { stop() })
	if !errors.Is(err, context.Canceled) || partial.ConvertedRecords != 1 {
		t.Fatalf("interrupted conversion = %+v, %v", partial, err)
	}
	if check := reports(true); check.PackedRecords != 2 {
		t.Fatalf("check after interruption = %+v", check)
	}
	if resumed := reports(false); resumed.ConvertedRecords != 2 {
		t.Fatalf("conversion did not resume = %+v", resumed)
	}
	for _, check := range []bool{true, false} {
		if again := reports(check); again != (DocumentUnpackReport{}) {
			t.Fatalf("repeated conversion or check changed rows = %+v", again)
		}
	}
	repo, err = OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []documentUnpackRow{{workspace: workspace, field: "documents", id: documentID},
		{workspace: workspace, field: "trash", id: trashID}, {field: "document.updated", id: eventID, event: true}} {
		table, column, predicate, args := row.source()
		var got []byte
		if err := repo.db.QueryRowContext(ctx, `SELECT `+column+` FROM `+table+` WHERE `+predicate, args...).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(got, []byte(packedDocumentKey)) || bytes.Contains(got, []byte(packedDocumentMarker)) ||
			!bytes.Contains(got, []byte(`"body":"document"`)) {
			t.Fatalf("%s did not use only legacy representations", row.field)
		}
		if row.field == "trash" {
			var entry domain.TrashEntry
			if err := json.Unmarshal(got, &entry); err != nil {
				t.Fatal(err)
			}
			got = entry.Payload
		}
		got, err = resolveDocumentMarkers("documents", got)
		if err != nil {
			t.Fatal(err)
		}
		var document domain.Document
		if err := json.Unmarshal(got, &document); err != nil || document.Content != "After \u8ba1\u5212" ||
			document.ContentState != "AAABAgM=" || len(document.Revisions) != 2 || document.Revisions[0].Content != document.Content ||
			document.Revisions[1].Offloaded["body"].Key == "" {
			t.Fatalf("%s current body or revision header changed: %v", row.field, err)
		}
		ref := document.Revisions[1].Offloaded["body"]
		var body bytes.Buffer
		if err := repo.StreamOffloadedBody(ctx, workspace, ref, &body); err != nil {
			t.Fatal(err)
		}
		if body.String() != `{"content":`+string(before["content"])+`,"contentData":`+string(before["contentData"])+
			`,"contentState":`+string(before["contentState"])+`}` || !strings.HasPrefix(ref.Key, "document-revisions/") {
			t.Fatalf("%s original revision was not preserved", row.field)
		}
	}
}

func mustDocumentUnpackJSON(t *testing.T, ref domain.ContentRef) string {
	t.Helper()
	raw, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSQLiteUnpackBeforeEventMigration(t *testing.T) {
	ctx := t.Context()
	config := DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "unpack.db"), DocumentCheckpoints: new(false)}
	repo, err := OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if repo != nil {
			_ = repo.Close()
		}
	}()
	user, _, err := repo.Register(ctx, "Owner", idgen.New("owner-")+"@example.test", "unpack-test-password")
	if err != nil {
		t.Fatal(err)
	}
	ws := idgen.New("unpack-")
	if _, err := repo.CreateWorkspace(ContextWithActor(ctx, user), "Unpack", ws, "us"); err != nil {
		t.Fatal(err)
	}
	tx, err := repo.db.BeginTx(ctx, repo.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	body, err := writePackedDocumentBody(ctx, tx, ws, map[string]json.RawMessage{"content": json.RawMessage(`"Before"`)})
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"id":"packed","title":"fixture","_documentBody":` + mustDocumentUnpackJSON(t, body) + `}`)
	if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"documents", "packed"}, metadataRecord{data: raw}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !repo.RecordJournalReady() {
		t.Fatal("journal disabled")
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo = nil
	err = withDocumentMaintenanceDatabase(ctx, config, "unpack fixture", func(s *SQLiteStore) error {
		if _, err := s.db.ExecContext(ctx, "ALTER TABLE domain_events DROP COLUMN aggregate_field"); err != nil {
			return err
		}
		_, err := s.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version=54")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if report, err := UnpackDocuments(ctx, config, false, nil); err != nil || report.ConvertedRecords != 1 {
		t.Errorf("documents: %+v err=%v", report, err)
	}
	if report, err := UnpackProjectProgress(ctx, config, false, nil); err != nil || report.Converted != 0 {
		t.Errorf("progress: %+v err=%v", report, err)
	}
}
