package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
	"github.com/Deln0r/ygo"
)

func TestLargeDocumentFullSaveWithoutCheckpoints(t *testing.T) {
	t.Setenv("FLOW_METADATA_WORK_BYTES", "3221225472")

	const (
		size        = 24_000_000
		workspace   = "full-save"
		maxSaveWAL  = 96 << 20
		maxSaveWork = 2 << 30
	)
	path := filepath.Join(t.TempDir(), "full-save.db")
	config := store.DatabaseConfig{
		Driver: "sqlite", Path: path, MaxOpenConns: 1, SearchIndexMaxChars: 20_000,
		MaxStateBytes: 512 << 20, MaxTransactionBytes: 1 << 30,
	}
	sqlite, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	// Keep the installed schema through migration 38 and reopen as an upgrade.
	previous, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := previous.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.Exec(`DROP TABLE document_checkpoint_rollout`); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.Exec(`DELETE FROM schema_migrations WHERE version=39`); err != nil {
		t.Fatal(err)
	}

	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() || repo.DocumentCheckpointsAvailable() {
		t.Fatal("test requires bounded metadata and journal coverage with checkpoints off")
	}
	var confirmed int
	if err := sqlite.QueryRow(`SELECT confirmed FROM document_checkpoint_rollout WHERE id=1`).Scan(&confirmed); err != nil || confirmed != 0 {
		t.Fatalf("upgraded database rollout confirmation = %d, error=%v", confirmed, err)
	}
	service := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
	handler := newHandler(service)
	cleanupTestServer(t, service)
	requestJSON[any](t, handler, http.MethodPost, "/api/workspaces", map[string]any{
		"name": "Full save", "urlKey": workspace, "region": "us", "tutorial": false,
	}, http.StatusCreated)
	events, stop := service.realtime.subscribe(workspace)
	defer stop()

	const sample = "document perf benchmark sample text "
	base := strings.Repeat(sample, size/len(sample)+1)[:size-1]
	doc := ygo.NewDoc()
	paragraph := checkpointTestParagraph(doc)
	var saved struct {
		ID             string `json:"id"`
		Version        int64  `json:"version"`
		ContentVersion int64  `json:"contentVersion"`
	}
	logs := captureChatLogs(t)
	const candidateWarning = "document save candidate failed"
	var firstState, lastState string
	for edit, tail := range []string{"0", "A", "B", "C"} {
		text := base + tail
		tx := doc.WriteTxn()
		if edit != 0 {
			if err := paragraph.Delete(tx, size-1, 1); err != nil {
				t.Fatal(err)
			}
			text = tail
		}
		if err := paragraph.Insert(tx, uint64(size-len(text)), text); err != nil {
			t.Fatal(err)
		}
		tx.Commit()
		state := base64.StdEncoding.EncodeToString(ygo.EncodeStateAsUpdate(doc))
		if edit == 0 {
			firstState = state
		}
		lastState = state
		// Assemble the HTTP request without a second concatenated body buffer.
		parts := []string{
			`{"title":"Large document","content":"`, base, tail,
			`","contentData":{"content":[{"content":[{"text":"`, base, tail,
			`","type":"text"}],"type":"paragraph"}],"type":"doc"},"contentState":"`, state,
			fmt.Sprintf(`","expectedContentVersion":%d}`, saved.ContentVersion),
		}
		var readers []io.Reader
		var length int64
		for _, part := range parts {
			readers = append(readers, strings.NewReader(part))
			length += int64(len(part))
		}
		method, route, want := http.MethodPost, "/api/documents", http.StatusCreated
		if edit != 0 {
			method, route, want = http.MethodPatch, "/api/documents/"+saved.ID+"?history=summary", http.StatusOK
			var busy, frames, checkpointed int
			if err := sqlite.QueryRowContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 {
				t.Fatalf("truncate fixture WAL: busy=%d, error=%v", busy, err)
			}
		}
		request := httptest.NewRequest(method, route, io.MultiReader(readers...))
		request.ContentLength = length
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Workspace-Key", workspace)
		response := httptest.NewRecorder()
		writes := store.ResidentWriteStatsForTesting()
		prior := len(logs.records(t, candidateWarning))
		repo.MetadataWorkPeakForTesting()
		before := time.Now()
		handler.ServeHTTP(response, request)
		elapsed := time.Since(before)
		wal, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		peak, retained := repo.MetadataWorkPeakForTesting(), repo.MetadataWorkUsedForTesting()
		t.Logf("edit %d: HTTP %d, %s, WAL %d bytes, peak work %d bytes, retained work %d bytes", edit, response.Code, elapsed.Round(time.Millisecond), wal.Size(), peak, retained)
		var cause string
		for _, warning := range logs.records(t, candidateWarning)[prior:] {
			if warning["workspace"] == workspace {
				cause = fmt.Sprintf(" (save candidate: %v)", warning["error"])
			}
		}
		// A fast recovery can finish before the work sample. Each uncontended
		// save should have installed its own revision.
		for reason, count := range store.ResidentWriteStatsForTesting() {
			if strings.HasPrefix(reason, "save-unpublished.") && count > writes[reason] {
				t.Errorf("edit %d missed local publication (%s)%s", edit, reason, cause)
			}
		}
		if response.Code != want {
			t.Fatalf("edit %d: HTTP %d, want %d", edit, response.Code, want)
		}
		if err := json.Unmarshal(response.Body.Bytes(), &saved); err != nil || saved.ID == "" || saved.Version != int64(edit) || saved.ContentVersion != int64(edit) {
			t.Fatalf("edit %d: invalid save response", edit)
		}
		if retained != 0 {
			t.Fatalf("edit %d retained %d bytes of admitted work%s", edit, retained, cause)
		}
		if edit != 0 && (peak > maxSaveWork || wal.Size() > maxSaveWAL) {
			t.Fatalf("edit %d exceeded the full save bounds of %d work bytes and %d WAL bytes", edit, maxSaveWork, maxSaveWAL)
		}
		select {
		case event := <-events:
			if event.Type != "workspace.resync_required" || len(event.Payload) != 0 {
				t.Fatalf("edit %d did not deliver a live resync signal", edit)
			}
		default:
			t.Fatalf("edit %d did not deliver a live event", edit)
		}
	}
	var checkpoints int
	if err := sqlite.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM document_checkpoints`).Scan(&checkpoints); err != nil || checkpoints != 0 {
		t.Fatalf("full saves left %d checkpoint receipts, error=%v", checkpoints, err)
	}
	var packed bool
	if err := sqlite.QueryRowContext(t.Context(), `SELECT json_type(CAST(data AS TEXT), '$._documentBody') IS 'object'
		FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, saved.ID).Scan(&packed); err != nil || !packed {
		t.Fatalf("large full save did not pack the upgraded document, error=%v", err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	read, err := reopened.BeginDocumentRead(t.Context(), workspace, "", nil, store.DocumentReadRequest{Ref: saved.ID, SkipProjects: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if len(read.Data.Documents) != 1 {
		t.Fatal("cold read did not return the saved document")
	}
	loaded := read.Data.Documents[0]
	if loaded.Version != saved.Version || loaded.ContentVersion != saved.ContentVersion || len(loaded.Revisions) != 2 {
		t.Fatal("cold read lost the saved versions or history")
	}
	checkBody := func(label, markdown, state string, rich map[string]any, wantMarkdown, wantState string) {
		t.Helper()
		if markdown != wantMarkdown || state != wantState || !reflect.DeepEqual(rich, richParagraph(wantMarkdown)) {
			t.Fatalf("%s body did not match the saved Markdown, Yjs state and rich JSON", label)
		}
	}
	latest := base + "C"
	checkBody("document", loaded.Content, loaded.ContentState, loaded.ContentData, latest, lastState)
	current := loaded.Revisions[0]
	checkBody("current revision", current.Content, current.ContentState, current.ContentData, latest, lastState)
	history := slices.Clone(loaded.Revisions[1:])
	if len(history[0].Offloaded) == 0 {
		t.Fatal("cold read expanded the offloaded baseline")
	}
	if err := reopened.LoadDocumentRevisionBodies(t.Context(), workspace, history); err != nil {
		t.Fatal(err)
	}
	checkBody("baseline revision", history[0].Content, history[0].ContentState, history[0].ContentData, base+"0", firstState)
}
