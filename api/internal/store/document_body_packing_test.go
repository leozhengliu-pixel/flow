package store

import (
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

func TestScalePackedDocumentCompatibility(t *testing.T) {
	config := DatabaseConfig{
		Driver: "sqlite", Path: filepath.Join(t.TempDir(), "packed.db"),
		FixtureProfile: "test", FixturePassword: "test-password",
		DocumentCheckpoints: new(true), SearchIndexMaxChars: 1000,
	}
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "" && driver != "sqlite" {
		config.Driver, config.URL, config.MaxOpenConns = driver, os.Getenv("FLOW_TEST_DATABASE_URL"), 4
		config.DocumentCheckpoints = nil
	}
	ctx := t.Context()
	open := func(config DatabaseConfig) *SQLiteStore {
		t.Helper()
		repo, err := OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}
	repo := open(config)
	activePeer := open(config)
	const state = "AAA="
	id := idgen.New("packed-doc-")
	workspace := strings.ReplaceAll(id, "_", "-")
	if _, err := repo.CreateWorkspace(ctx, "Packed fixture", workspace, "us"); err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("a", 1200) + "needle-after-old-cap " + strings.Repeat("body sample ", 100_000)
	history := content + "Previous"
	if err := repo.MutateWorkspace(WithColdWork(ctx, "packed document fixture"), workspace, "document.created", id, nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, domain.Document{
			ID: id, SlugID: id, Title: "Packed document", Content: content, ContentState: state,
			Version: 1, ContentVersion: 1, Creator: data.Viewer,
			Revisions: []domain.DocumentRevision{
				{ID: id + "-current", Content: content, ContentState: state, Title: "Packed document"},
				{ID: id + "-old", Content: history},
			},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := repo.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !isPackedDocumentRecord("documents", raw) {
		t.Fatal("fixture did not store a packed document")
	}
	t.Run("BodySizeAdmission", func(t *testing.T) {
		var header map[string]json.RawMessage
		var ref domain.ContentRef
		if err := json.Unmarshal(raw, &header); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(header[packedDocumentMarker], &ref); err != nil {
			t.Fatal(err)
		}
		LowerMetadataOperationWorkForTesting(t, 2*ref.Size-1)
		// A short reference fails before the manifest. An admissible
		// reference still needs the manifest's independent budget check.
		for wantReads, size := range []int{2, 3} {
			ref.Size = size
			header[packedDocumentMarker], _ = json.Marshal(ref)
			record, err := json.Marshal(header)
			if err != nil {
				t.Fatal(err)
			}
			reads := 0
			observed := WithSQLStatementObserver(ctx, func(string) { reads++ })
			_, err = decodePackedDocument(observed, repo.db, workspace, record, func(int) error {
				t.Fatal("admitted an invalid packed body")
				return nil
			})
			if !errors.Is(err, ErrMetadataWorkBudget) || reads != wantReads {
				t.Errorf("size %d: %v, %d reads, want work budget refusal with %d reads", size, err, reads, wantReads)
			}
		}
	})
	read := func(t *testing.T, repo *SQLiteStore) {
		t.Helper()
		doc, err := repo.BeginDocumentRead(t.Context(), workspace, "", nil, DocumentReadRequest{Ref: id, SkipProjects: true})
		if err != nil {
			t.Fatal(err)
		}
		defer doc.Close()
		if len(doc.Data.Documents) != 1 {
			t.Fatalf("read returned %d documents", len(doc.Data.Documents))
		}
		value := doc.Data.Documents[0]
		if value.Content != content || value.ContentState != state || len(value.Revisions) != 2 {
			t.Fatal("packed detail lost body or history")
		}
		revision := []domain.DocumentRevision{value.Revisions[1]}
		if err := repo.LoadDocumentRevisionBodies(t.Context(), workspace, revision); err != nil || revision[0].Content != history {
			t.Fatalf("packed revision did not load, error=%v", err)
		}
	}
	t.Run("SocketWithoutKnownVersion", func(t *testing.T) {
		page, err := activePeer.ReadCollaborationRecoveryPage(t.Context(), workspace, id, "", id, CollaborationRecoveryCursor{}, 1<<20)
		if err != nil || page.ContentState != state || page.Conflict || page.RefreshBase || page.ReusedBase {
			t.Fatalf("initial packed socket base is missing, error=%v", err)
		}
	})
	t.Run("SummaryWireFieldsAndStamp", func(t *testing.T) {
		for _, stamp := range [][2]int64{{2, 1}, {1, 2}} {
			spool, _, err := repo.SpoolPackedDocumentSummary(t.Context(), workspace, id, stamp[0], stamp[1])
			if spool != nil || !errors.Is(err, ErrDocumentCheckpointConflict) {
				t.Fatalf("wrong versions returned a body or unexpected error: %v", err)
			}
		}
		spool, current, err := repo.SpoolPackedDocumentSummary(t.Context(), workspace, id, 1, 1)
		if err != nil || spool == nil {
			t.Fatalf("packed summary did not return a spool: %v", err)
		}
		defer spool.Close()
		if _, err := spool.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.NewDecoder(spool).Decode(&fields); err != nil {
			t.Fatal(err)
		}
		if !current || len(fields) != 2 || jsonString(fields["content"]) != content || jsonString(fields["contentState"]) != state {
			t.Fatal("packed summary changed the body fields or the revision marker")
		}
		t.Setenv("FLOW_RECORD_SPOOL_MAX_BYTES", "1024")
		if spool, _, err := repo.SpoolPackedDocumentSummary(t.Context(), workspace, id, 1, 1); spool != nil || !errors.Is(err, ErrRecordSpoolBudget) {
			t.Fatalf("oversized summary did not release the spool: %v", err)
		}
	})
	t.Run("AttachmentKeepsPackedHeader", func(t *testing.T) {
		if !repo.SmallRecordWritesEnabled() {
			t.Fatal("fixture did not activate point writes")
		}
		var before map[string]json.RawMessage
		if err := json.Unmarshal(raw, &before); err != nil {
			t.Fatal(err)
		}
		const attachmentID = "small-write-attachment"
		var shared, exclusive bool
		observed := WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=") {
				shared = shared || strings.Contains(q, "FOR SHARE")
				exclusive = exclusive || strings.Contains(q, "FOR UPDATE")
			}
		})
		if err := repo.AppendDocumentAttachment(observed, workspace, id, attachmentID, func(data *domain.Bootstrap) error {
			if len(data.Documents) != 1 || data.Documents[0].Content != "" || len(data.Documents[0].Revisions) != 0 {
				t.Fatal("attachment writer decoded the body or history")
			}
			doc := &data.Documents[0]
			doc.Attachments = append(doc.Attachments, domain.Attachment{ID: attachmentID})
			doc.MarkUpdated(data.Viewer, time.Now().UTC())
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if repo.dialect != "sqlite" && (!exclusive || shared) {
			t.Error("packed attachment must hold the epoch exclusively before writing")
		}
		var stored []byte
		if err := repo.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, id).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		var after map[string]json.RawMessage
		if err := json.Unmarshal(stored, &after); err != nil {
			t.Fatal(err)
		}
		if !isPackedDocumentRecord("documents", stored) || string(before[packedDocumentMarker]) != string(after[packedDocumentMarker]) || string(before["revisions"]) != string(after["revisions"]) {
			t.Fatal("attachment changed the packed body reference or revision history")
		}
		read(t, repo)
	})
	t.Run("DetailAfterRestartWithLargerSearchCap", func(t *testing.T) {
		newConfig := config
		newConfig.DocumentCheckpoints = new(false)
		newConfig.SearchIndexMaxChars = 2000
		logs := captureSlog(t)
		peer := open(newConfig)
		if !strings.Contains(logs.String(), "level=WARN msg=\"database contains packed document records") {
			t.Fatal("disabled startup did not warn about packed records")
		}
		read(t, peer)
		var indexed string
		err := peer.db.QueryRowContext(t.Context(), `SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, id).Scan(&indexed)
		if err != nil || !strings.Contains(indexed, "needle-after-old-cap") {
			t.Fatalf("larger search cap did not restore the indexed text, error=%v", err)
		}
	})
	t.Run("LiveAndHistoricalChunksSurviveSweep", func(t *testing.T) {
		now := time.Now().Add(time.Hour)
		for _, when := range []time.Time{now, now.Add(time.Hour)} {
			if _, err := repo.SweepOffloadedContent(t.Context(), when, time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		read(t, repo)
	})
	t.Run("WorkspaceRename", func(t *testing.T) {
		before, err := repo.BeginDocumentRead(t.Context(), workspace, "", nil, DocumentReadRequest{Ref: id, SkipProjects: true, AuthorizationOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		renamed := before.Data.Workspace
		before.Close()
		renamed.URLKey = workspace + "-renamed"
		if _, err := repo.UpdateWorkspace(t.Context(), workspace, renamed); err != nil {
			t.Fatal(err)
		}
		workspace = renamed.URLKey
		read(t, repo)
	})
}
