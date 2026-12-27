package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
	"github.com/Deln0r/ygo"
	"github.com/coder/websocket"
)

func TestDocumentCheckpointFoldWritesOnlyChangedPages(t *testing.T) {
	testDocumentPackedCheckpointFold(t, false, false)
}

func TestScaleDocumentCheckpointConvertsInlineBody(t *testing.T) {
	testDocumentPackedCheckpointFold(t, false, true)
}

func TestScaleDocumentPackedCheckpointWebhook(t *testing.T) {
	testDocumentPackedCheckpointFold(t, true, false)
}

func testDocumentPackedCheckpointFold(t *testing.T, webhook, inline bool) {
	t.Helper()
	if inline {
		// Budget the two full writes separately from the cold fold below.
		t.Setenv("FLOW_METADATA_WORK_BYTES", "1610612736")
	}
	config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	if !webhook && !inline && config.Driver != "sqlite" {
		t.Skip("SQLite WAL measurement")
	}
	if inline || config.Driver == "sqlite" {
		config.DocumentCheckpoints = new(!inline)
	}
	config.SearchIndexMaxChars = 20_000
	if inline {
		config.MaxTransactionBytes = 128 << 20
	}
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	db := newScaleDatabaseForStore(t, repo, config, true)
	server := httptest.NewServer(db.handler(t, false))
	defer func() { server.Close() }()
	client := db.login(t, server.URL, db.users[0])

	var content strings.Builder
	paragraphWords := 64 << 10
	if inline {
		paragraphWords *= 2
	}
	for index := range paragraphWords {
		fmt.Fprintf(&content, "%x Alpha beta gamma delta omega ", index)
	}
	original := content.String()
	rich := func(value string) map[string]any {
		return map[string]any{"type": "doc", "content": []any{map[string]any{
			"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": value}},
		}}}
	}
	doc := ygo.NewDoc()
	text := checkpointTestParagraph(doc)
	tx := doc.WriteTxn()
	err = text.Insert(tx, 0, original)
	tx.Commit()
	if err != nil {
		t.Fatal(err)
	}
	base := authRequest[domain.Document](t, client, http.MethodPost, server.URL+"/api/documents", map[string]any{
		"title": "Document checkpoint pages", "content": original, "contentData": rich(original),
		"contentState": base64.StdEncoding.EncodeToString(ygo.EncodeStateAsUpdate(doc)),
	}, db.key, http.StatusCreated)
	if inline {
		server.Close()
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
		if config.Driver == "sqlite" {
			config.DocumentCheckpoints = new(true)
		} else {
			config.DocumentCheckpoints = nil
		}
		repo, err = store.OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		db.repo, db.config = repo, config
		server = httptest.NewServer(db.handler(t, false))
	}
	path := server.URL + "/api/documents/" + base.ID
	raw, err := json.Marshal(rich(original))
	if err != nil {
		t.Fatal(err)
	}
	vector := ygo.EncodeStateVector(doc)
	tx = doc.WriteTxn()
	err = text.Insert(tx, uint64(len(original)), " appended")
	tx.Commit()
	if err != nil {
		t.Fatal(err)
	}
	update, err := ygo.EncodeDiff(doc, vector)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	hooks := make(chan domain.DomainEvent, 1)
	if webhook {
		if err := repo.MutateWorkspace(store.WithColdWork(t.Context(), "checkpoint webhook fixture"), db.key,
			"test.checkpoint_webhook", "", nil, func(data *domain.Bootstrap) error {
				data.Webhooks = append(data.Webhooks, domain.Webhook{
					ID: base.ID + "-hook", Name: "Document checkpoint", URL: "https://example.test/webhook", Enabled: true,
				})
				return nil
			}); err != nil {
			t.Fatal(err)
		}
	}
	authRequest[publicapi.DocumentSnapshotReceipt](t, client, http.MethodPatch, path+"/checkpoint", documentInput{
		ExpectedVersion: &base.Version, ExpectedContentVersion: &base.ContentVersion,
		SnapshotDelta: &domain.DocumentSnapshotDelta{
			Content:  &domain.DocumentSplice{Offset: len(original), Insert: " appended"},
			Data:     &domain.DocumentSplice{Offset: strings.Index(string(raw), original) + len(original), Insert: " appended"},
			DataBase: hex.EncodeToString(digest[:]), StateUpdate: base64.StdEncoding.EncodeToString(update),
		},
	}, db.key, http.StatusAccepted)
	if !webhook && !inline {
		sqlite, err := sql.Open("sqlite", config.Path)
		if err != nil {
			t.Fatal(err)
		}
		defer sqlite.Close()
		var busy, frames, checkpointed int
		if err := sqlite.QueryRowContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 {
			t.Fatalf("truncate the fixture WAL: busy=%d, error=%v", busy, err)
		}
	}
	// Use a fresh handler with no acknowledged-body or validator cache.
	cold := httptest.NewServer(db.handler(t, false))
	defer cold.Close()
	if webhook {
		repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
			if event.AggregateID == base.ID && event.Type == "document.updated" {
				hooks <- event
			}
		})
	}
	coldPath := cold.URL + "/api/documents/" + base.ID
	releaseLimit := func() {}
	if inline {
		releaseLimit = repo.SetMetadataWorkLimitForTesting(80 << 20)
		defer func() { releaseLimit() }()
	}
	summary := authRequest[scaleDocumentSummary](t, client, http.MethodGet, coldPath+"?history=summary", nil, db.key, http.StatusOK)
	current := summary.Document
	if current.Content != original+" appended" || !jsonEqual(current.ContentData, rich(current.Content)) {
		t.Fatal("canonical read lost the acknowledged edit")
	}
	if len(summary.Revisions) == 0 || !summary.Revisions[0].Current || !summary.Revisions[0].BodyOmitted {
		t.Fatal("summary lost the current revision marker")
	}
	merged := ygo.NewDoc()
	encoded, err := base64.StdEncoding.DecodeString(current.ContentState)
	if err != nil {
		t.Fatal(err)
	}
	if err := ygo.ApplyUpdate(merged, encoded); err != nil || checkpointTestText(merged) != current.Content {
		t.Fatalf("streamed collaboration state disagrees with the canonical body: %v", err)
	}
	if inline {
		if len(summary.Revisions) < 2 {
			t.Fatal("conversion did not preserve the baseline revision")
		}
		releaseLimit()
		releaseLimit = func() {}
		baseline := summary.Revisions[len(summary.Revisions)-1]
		version := authRequest[domain.DocumentRevision](t, client, http.MethodGet, coldPath+"/history/"+baseline.ID, nil, db.key, http.StatusOK)
		if version.Content != original || version.ContentState != base.ContentState || !jsonEqual(version.ContentData, rich(original)) {
			t.Fatal("conversion did not preserve the exact baseline body")
		}
		replacement := original + " full write"
		saved := authRequest[domain.Document](t, client, http.MethodPatch, coldPath+"?history=summary", documentInput{
			ExpectedVersion: &current.Version, ExpectedContentVersion: &current.ContentVersion,
			Content: &replacement, ContentData: rich(replacement),
		}, db.key, http.StatusOK)
		if saved.Content != replacement || !jsonEqual(saved.ContentData, rich(replacement)) {
			t.Fatal("the full writer did not replace the packed body")
		}
		restored := authRequest[domain.Document](t, client, http.MethodPost, coldPath+"/restore/"+baseline.ID, nil, db.key, http.StatusOK)
		if restored.Content != original || restored.ContentState != "" || restored.CollaborationID == current.CollaborationID ||
			!jsonEqual(restored.ContentData, rich(original)) {
			t.Fatal("restore did not install the baseline under a new collaboration generation")
		}
		return
	}
	if webhook {
		select {
		case event := <-hooks:
			var snapshot struct{ Entity domain.Document }
			var previous domain.Document
			if err := json.Unmarshal(event.Snapshot, &snapshot); err != nil || snapshot.Entity.Content != current.Content ||
				!jsonEqual(snapshot.Entity.ContentData, current.ContentData) || snapshot.Entity.ContentState != current.ContentState {
				t.Fatalf("packed checkpoint webhook lost the installed body: %v", err)
			}
			if err := json.Unmarshal(event.PreviousValues, &previous); err != nil || previous.Content != original ||
				!jsonEqual(previous.ContentData, base.ContentData) || previous.ContentState != base.ContentState {
				t.Fatalf("packed checkpoint webhook lost the previous body: %v", err)
			}
		default:
			t.Fatal("packed checkpoint did not publish a webhook")
		}
		return
	}
	info, err := os.Stat(config.Path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() >= 1<<20 {
		t.Fatalf("fold wrote %d WAL bytes for a nine-byte edit", info.Size())
	}
}

const checkpointHTTPBase = "checkpoint base"

type checkpointHTTPFixture struct {
	db            *scaleDatabase
	address       string
	owner, viewer *http.Client
	state         string
	first, second domain.DocumentSnapshotDelta
}

func newCheckpointHTTPFixture(t *testing.T) *checkpointHTTPFixture {
	t.Helper()
	config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.DocumentCheckpoints = new(true)
	}
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	db := newScaleDatabaseForStore(t, repo, config, true)
	address := httptest.NewServer(db.handler(t, false))
	t.Cleanup(address.Close)
	text := ygo.NewDoc()
	ytext := checkpointTestParagraph(text)
	insert := func(offset uint64, value string) {
		t.Helper()
		tx := text.WriteTxn()
		err := ytext.Insert(tx, offset, value)
		tx.Commit()
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(0, checkpointHTTPBase)
	state := base64.StdEncoding.EncodeToString(ygo.EncodeStateAsUpdate(text))
	makeDelta := func(value, suffix string) domain.DocumentSnapshotDelta {
		t.Helper()
		vector := ygo.EncodeStateVector(text)
		insert(uint64(len(value)), suffix)
		update, err := ygo.EncodeDiff(text, vector)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(checkpointHTTPRich(value))
		digest := sha256.Sum256(data)
		return domain.DocumentSnapshotDelta{
			Content:     &domain.DocumentSplice{Offset: len(value), Insert: suffix},
			Data:        &domain.DocumentSplice{Offset: strings.Index(string(data), value) + len(value), Insert: suffix},
			DataBase:    hex.EncodeToString(digest[:]),
			StateUpdate: base64.StdEncoding.EncodeToString(update),
		}
	}
	return &checkpointHTTPFixture{
		db: db, address: address.URL, owner: db.login(t, address.URL, db.users[0]), viewer: db.login(t, address.URL, db.users[1]),
		state: state, first: makeDelta(checkpointHTTPBase, " first"), second: makeDelta(checkpointHTTPBase+" first", " second"),
	}
}

func checkpointHTTPRich(value string) map[string]any {
	return map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]string{"type": "text", "text": value}}}}}
}

func (f *checkpointHTTPFixture) create(t *testing.T, title string) domain.Document {
	t.Helper()
	return authRequest[domain.Document](t, f.owner, http.MethodPost, f.address+"/api/documents", map[string]any{
		"title": title, "content": checkpointHTTPBase, "contentData": checkpointHTTPRich(checkpointHTTPBase), "contentState": f.state,
	}, f.db.key, http.StatusCreated)
}

func (f *checkpointHTTPFixture) path(id string) string {
	return f.address + "/api/documents/" + id
}

func (f *checkpointHTTPFixture) grant(t *testing.T, doc domain.Document, role string) domain.Document {
	t.Helper()
	authRequest[any](t, f.owner, http.MethodPut, f.path(doc.ID)+"/permissions", map[string]any{"permissions": []map[string]string{
		{"subjectType": "user", "subjectId": f.db.users[1].ID, "role": role},
	}}, f.db.key, http.StatusOK)
	return authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(doc.ID), nil, f.db.key, http.StatusOK)
}

func (f *checkpointHTTPFixture) patch(t *testing.T, client *http.Client, base domain.Document, delta domain.DocumentSnapshotDelta, status int) publicapi.DocumentSnapshotReceipt {
	t.Helper()
	receipt := authRequest[publicapi.DocumentSnapshotReceipt](t, client, http.MethodPatch, f.path(base.ID)+"/checkpoint", documentInput{
		ExpectedVersion: &base.Version, ExpectedContentVersion: &base.ContentVersion, SnapshotDelta: &delta,
	}, f.db.key, status)
	if status == http.StatusAccepted && receipt.Receipt == "" {
		t.Fatal("accepted patch has no receipt")
	}
	return receipt
}

func (f *checkpointHTTPFixture) seed(t *testing.T, title string) (domain.Document, publicapi.DocumentSnapshotReceipt) {
	t.Helper()
	doc := f.create(t, title)
	return doc, f.patch(t, f.owner, doc, f.first, http.StatusAccepted)
}

func TestMCPDocumentCheckpointBeforeWrite(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	s := &server{store: f.db.repo}
	actor := mcpActor{WorkspaceKey: f.db.key, User: f.db.users[0], APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	for _, name := range []string{"save_document", "save_document_permissions", "restore_document_version"} {
		t.Run(name, func(t *testing.T) {
			doc, _ := f.seed(t, "Pending edit")
			tool, ok := flowToolByName(name)
			if !ok {
				t.Fatal("missing tool")
			}
			call := func() map[string]any {
				t.Helper()
				ctx, _ := store.WithInteractiveWrite(mcpRouteContext(t.Context(), actor), time.Time{}, s.store)
				ctx, _, end := store.WithLegacyViewBusyRecorder(ctx)
				defer end()
				args := map[string]any{"id": doc.ID, "title": "Requested title", "idempotencyKey": doc.ID}
				w := httptest.NewRecorder()
				s.callMCPPublicTool(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil), 1, ctx, actor, tool, args)
				return decodeRecorder[map[string]any](t, w, http.StatusOK)
			}
			t.Run("lost reply", func(t *testing.T) {
				s.store.SetWriteCommitForTesting(t, true, nil, loseUploadReply, false)
				message := mcpToolErrorText(t, call())
				if !strings.Contains(message, "did not run") || strings.Contains(message, writeUnconfirmedMessage) {
					t.Errorf("unexpected checkpoint answer: %s", message)
				}
			})
			head, err := s.store.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
			if err != nil || head.Receipt != "" {
				t.Fatal("expected the checkpoint to have committed", err)
			}
			if name == "save_document" {
				if current := authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(doc.ID), nil, f.db.key, http.StatusOK); current.Title != doc.Title {
					t.Fatal("title changed before retry")
				}
				if result := mcpSuccessfulReceipt(t, call()); result["title"] != "Requested title" || result["unchanged"] == true {
					t.Fatal("same-key retry did not save the title")
				}
			}
		})
	}
}

func TestScaleDocumentCheckpointHTTP(t *testing.T) {

	run := func(name string, test func(*testing.T, *checkpointHTTPFixture)) {
		t.Run(name, func(t *testing.T) {
			test(t, newCheckpointHTTPFixture(t))
		})
	}
	const original = checkpointHTTPBase
	rich := checkpointHTTPRich
	run("PermissionsAndIncompleteUpdates", func(t *testing.T, f *checkpointHTTPFixture) {
		base := f.grant(t, f.create(t, "Checkpoint permissions"), "viewer")
		f.patch(t, f.viewer, base, f.first, http.StatusForbidden)
		base = f.grant(t, base, "editor")
		bad := f.first
		bad.StateUpdate = f.second.StateUpdate
		f.patch(t, f.owner, base, bad, http.StatusUnprocessableEntity)
		if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, base.ID); err != nil || head.Receipt != "" {
			t.Fatalf("incomplete Yjs update was committed: %+v, %v", head, err)
		}
		f.patch(t, f.viewer, base, f.first, http.StatusAccepted)
	})
	run("FormerMemberReadReleasesWork", func(t *testing.T, f *checkpointHTTPFixture) {
		base := f.create(t, "Checkpoint former members")
		repo := f.db.repo
		if err := repo.SuspendMember(t.Context(), f.db.workspaceID, f.db.users[1].ID); err != nil {
			t.Fatal(err)
		}
		f.patch(t, f.owner, base, f.first, http.StatusUnprocessableEntity)

		raw, err := json.Marshal(documentInput{
			ExpectedVersion: &base.Version, ExpectedContentVersion: &base.ContentVersion, SnapshotDelta: &f.first,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pageReached := false
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			// The page read follows admission for the former-member map.
			if strings.Contains(query, " sw16_former ORDER BY ") {
				pageReached = true
				cancel()
			}
		})
		ctx = context.WithValue(ctx, authUserContextKey{}, f.db.users[0])
		ctx = context.WithValue(ctx, workspaceKeyContextKey{}, f.db.key)
		request := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.path(base.ID)+"/checkpoint", bytes.NewReader(raw))
		request.SetPathValue("id", base.ID)
		response := httptest.NewRecorder()
		before := repo.MetadataWorkUsedForTesting()
		(&server{store: repo}).stageDocumentSnapshot(response, request)
		if !pageReached || response.Code != http.StatusServiceUnavailable {
			t.Fatalf("checkpoint directory error: page reached=%t, status=%d", pageReached, response.Code)
		}
		if after := repo.MetadataWorkUsedForTesting(); after != before {
			t.Fatalf("failed former-member read retained %d bytes of work", after-before)
		}
		if head, err := repo.DocumentCheckpoint(t.Context(), f.db.key, base.ID); err != nil || head.Receipt != "" {
			t.Fatalf("checkpoint committed despite the former-member check: %+v, %v", head, err)
		}
	})
	run("BroadcastsAcknowledgedCheckpointToJoinedSocket", func(t *testing.T, f *checkpointHTTPFixture) {
		base := f.grant(t, f.create(t, "Checkpoint broadcast"), "editor")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		url := "ws" + strings.TrimPrefix(f.address, "http") + "/api/realtime/socket?workspace=" + f.db.key + "&clientId=checkpoint-listener"
		socket, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: f.owner})
		if err != nil {
			t.Fatal(err)
		}
		defer socket.CloseNow()
		joinStandaloneDocument(t, socket, base.ID)
		receipt := f.patch(t, f.viewer, base, f.first, http.StatusAccepted)
		kind, raw := readSocketMessage(t, socket)
		frame, documentID, updateID, data, err := decodeCollaborationFrame(raw)
		if kind != websocket.MessageBinary || err != nil || frame != collaborationUpdateFrame || documentID != base.ID ||
			updateID != receipt.Receipt || base64.StdEncoding.EncodeToString(data) != f.first.StateUpdate {
			t.Fatal("joined socket did not receive the acknowledged update")
		}
	})
	run("JoinIncludesAcknowledgedCheckpoint", func(t *testing.T, f *checkpointHTTPFixture) {
		base, _ := f.seed(t, "Join after acknowledgement")
		cursor := store.CollaborationRecoveryCursor{KnownContentVersion: &base.ContentVersion}
		page, err := f.db.repo.ReadCollaborationRecoveryPage(t.Context(), f.db.key, base.ID, "", base.ID, cursor, 4<<20)
		if err != nil {
			t.Fatal(err)
		}
		joined := ygo.NewDoc()
		originalState, err := base64.StdEncoding.DecodeString(f.state)
		if err != nil {
			t.Fatal(err)
		}
		if err := ygo.ApplyUpdate(joined, originalState); err != nil {
			t.Fatal(err)
		}
		for _, update := range page.Updates {
			if err := ygo.ApplyUpdate(joined, update.Data); err != nil {
				t.Fatal(err)
			}
		}
		if got := checkpointTestText(joined); got != original+" first" {
			t.Fatalf("joined content = %q, want the acknowledged checkpoint", got)
		}
	})
	run("PendingCheckpointRefusesEditorSaveWithoutFolding", func(t *testing.T, f *checkpointHTTPFixture) {
		base := f.grant(t, f.create(t, "Pending checkpoint title"), "viewer")
		receipt := f.patch(t, f.owner, base, f.first, http.StatusAccepted)
		path := f.path(base.ID)
		title := "New title"
		authRequest[any](t, f.viewer, http.MethodPatch, path, documentInput{Title: &title}, f.db.key, http.StatusForbidden)
		authRequest[any](t, f.owner, http.MethodPatch, path, documentInput{Title: &title}, f.db.key, http.StatusConflict)
		if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, base.ID); err != nil || head.Receipt != receipt.Receipt {
			t.Fatalf("editor save consumed the acknowledged checkpoint: %+v, %v", head, err)
		}
		folded := authRequest[domain.Document](t, f.owner, http.MethodGet, path, nil, f.db.key, http.StatusOK)
		if folded.Title != base.Title || folded.Content != original+" first" {
			t.Fatalf("folded title=%q content=%q", folded.Title, folded.Content)
		}
		saved := authRequest[domain.Document](t, f.owner, http.MethodPatch, path, documentInput{Title: &title}, f.db.key, http.StatusOK)
		if saved.Title != title || saved.Content != folded.Content || saved.Version != folded.Version+1 {
			t.Fatalf("title-only save: title=%q content=%q version=%d", saved.Title, saved.Content, saved.Version)
		}
	})
	run("RejectsNoOpYjs", func(t *testing.T, f *checkpointHTTPFixture) {
		base := f.create(t, "Divergence fixture")
		delta := f.first
		delta.StateUpdate = base64.StdEncoding.EncodeToString([]byte{0, 0})
		f.patch(t, f.owner, base, delta, http.StatusUnprocessableEntity)
	})
	run("RejectsStaleContentVersion", func(t *testing.T, f *checkpointHTTPFixture) {
		other, _ := f.seed(t, "Stale client fixture")
		stalePath := f.path(other.ID)
		stale := map[string]any{
			"expectedContentVersion": other.ContentVersion, "content": "stale replacement",
			"contentData": rich("stale replacement"), "contentState": f.state,
		}
		authRequest[any](t, f.owner, http.MethodPatch, stalePath, stale, f.db.key, http.StatusConflict)
		saved := authRequest[domain.Document](t, f.owner, http.MethodGet, stalePath, nil, f.db.key, http.StatusOK)
		if saved.Content != original+" first" || !jsonEqual(saved.ContentData, rich(saved.Content)) {
			t.Fatal("stale save replaced the acknowledged checkpoint")
		}
		authRequest[any](t, f.owner, http.MethodPatch, stalePath, stale, f.db.key, http.StatusConflict)
		replaced := authRequest[domain.Document](t, f.owner, http.MethodPatch, stalePath, map[string]any{
			"expectedContentVersion": saved.ContentVersion, "content": "intentional replacement",
		}, f.db.key, http.StatusOK)
		if replaced.Content != "intentional replacement" || replaced.ContentState != "" ||
			replaced.ContentData != nil || replaced.CollaborationID == saved.CollaborationID {
			t.Fatal("a current Markdown replacement must start a new collaboration generation")
		}
		authRequest[any](t, f.owner, http.MethodPatch, stalePath, stale, f.db.key, http.StatusConflict)
	})
	run("HistoryUsesAcknowledgementTime", func(t *testing.T, f *checkpointHTTPFixture) {
		db := f.db
		document, receipt := f.seed(t, "Acknowledged history")
		checkpointPath := f.path(document.ID)
		rows := db.query(t, `SELECT receipt FROM document_checkpoints WHERE receipt=?`, receipt.Receipt)
		rows.Close()
		query := `UPDATE document_checkpoints SET updated_at=updated_at-31000,first_at=first_at-31000 WHERE receipt=?`
		if db.config.Driver == "postgres" || db.config.Driver == "postgresql" {
			query = strings.Replace(query, "?", "$1", 1)
		}
		if _, err := db.reader.ExecContext(t.Context(), query, receipt.Receipt); err != nil {
			t.Fatal(err)
		}
		head, err := db.repo.DocumentCheckpoint(t.Context(), db.key, document.ID)
		if err != nil {
			t.Fatal(err)
		}
		folded := authRequest[domain.Document](t, f.owner, http.MethodGet, checkpointPath, nil, db.key, http.StatusOK)
		if len(folded.Revisions) != 2 || !folded.Revisions[0].CreatedAt.Equal(time.UnixMilli(head.UpdatedAt)) {
			t.Fatalf("history used fold time: %+v", folded.Revisions)
		}
		folded = f.grant(t, folded, "editor")
		f.patch(t, f.viewer, folded, f.second, http.StatusAccepted)
		revisions := authRequest[domain.Document](t, f.owner, http.MethodGet, checkpointPath, nil, db.key, http.StatusOK).Revisions
		if len(revisions) != 3 || revisions[0].Author.ID != db.users[1].ID || revisions[1].Author.ID != db.users[0].ID || revisions[1].Content != original+" first" {
			t.Fatalf("distinct acknowledgement windows lost a restore point: %+v", revisions)
		}
		restored := authRequest[domain.Document](t, f.owner, http.MethodPost, checkpointPath+"/restore/"+revisions[1].ID, nil, db.key, http.StatusOK)
		if restored.Content != original+" first" || !jsonEqual(restored.ContentData, rich(restored.Content)) {
			t.Fatal("restored checkpoint does not match its acknowledged body")
		}
	})
	run("MCPResolvesTitleAndURLBeforeFold", func(t *testing.T, f *checkpointHTTPFixture) {
		db := f.db
		service := &server{store: db.repo}
		actor := mcpActor{User: db.users[0], WorkspaceKey: db.key}
		for _, kind := range []string{"title", "url"} {
			document, _ := f.seed(t, "Checkpoint lookup by "+kind)
			ref := document.Title
			if kind == "url" {
				ref = f.address + "/" + db.key + "/document/" + document.SlugID
			}
			result, err := service.runFlowTool(t.Context(), actor, "get_document", map[string]any{"id": ref})
			if err != nil {
				t.Fatal(err)
			}
			if got := result.(domain.Document).Content; got != original+" first" {
				t.Errorf("MCP lookup by %s has content %q", kind, got)
			}
		}
	})
	run("FoldPublishesReceiptWithoutRepersistingBody", func(t *testing.T, f *checkpointHTTPFixture) {
		db := f.db
		base := f.grant(t, f.create(t, "Checkpoint recovery"), "editor")
		receipt := f.patch(t, f.viewer, base, f.first, http.StatusAccepted)
		f.patch(t, f.viewer, base, f.first, http.StatusConflict)
		second := f.second
		second.ParentReceipt = receipt.Receipt
		last := f.patch(t, f.viewer, base, second, http.StatusAccepted)
		want := original + " first second"
		point := f.path(base.ID) + "?history=summary&checkpoint=latest"
		pending := authRequest[struct {
			domain.Document
			Receipt string `json:"checkpointReceipt"`
		}](t, f.viewer, http.MethodGet, point, nil, db.key, http.StatusOK)
		if pending.Content != want || !jsonEqual(pending.ContentData, rich(want)) || pending.Version != base.Version || pending.Receipt != last.Receipt {
			t.Fatalf("editor read did not use the pending state: %+v", pending)
		}
		if head, err := db.repo.DocumentCheckpoint(t.Context(), db.key, base.ID); err != nil || head.Receipt != last.Receipt {
			t.Fatalf("editor read consumed a receipt: %+v, %v", head, err)
		}
		if err := db.repo.SuspendMember(t.Context(), db.workspaceID, db.users[1].ID); err != nil {
			t.Fatal(err)
		}
		authRequest[any](t, f.viewer, http.MethodGet, point, nil, db.key, http.StatusForbidden)

		// Recover through a fresh handler with acceptance disabled.
		recoveryConfig := db.config
		recoveryConfig.DocumentCheckpoints = new(false)
		recoveryStore, err := store.OpenDatabase(recoveryConfig)
		if err != nil {
			t.Fatal(err)
		}
		defer recoveryStore.Close()
		recovery := &server{store: recoveryStore, uploadPath: t.TempDir()}
		restarted := httptest.NewServer(newHandler(recovery))
		defer restarted.Close()
		webhooks := make(chan domain.DomainEvent, 1)
		recoveryStore.SetWebhookSink(func(_ string, event domain.DomainEvent) {
			if event.AggregateID == base.ID && event.Type == "document.updated" {
				select {
				case webhooks <- event:
				default:
					t.Error("fold delivered a duplicate webhook")
				}
			}
		})
		readPath := restarted.URL + "/api/documents/" + base.ID
		reader := db.login(t, restarted.URL, db.users[0])
		saved := authRequest[domain.Document](t, reader, http.MethodGet, readPath, nil, db.key, http.StatusOK)
		merged := ygo.NewDoc()
		raw, err := base64.StdEncoding.DecodeString(saved.ContentState)
		if err != nil {
			t.Fatal(err)
		}
		if err := ygo.ApplyUpdate(merged, raw); err != nil {
			t.Fatal(err)
		}
		if saved.Content != want || !jsonEqual(saved.ContentData, rich(want)) || checkpointTestText(merged) != want ||
			saved.Version != base.Version+1 || len(saved.Revisions) != 2 {
			t.Fatalf("unexpected recovered state or history: %+v", saved)
		}
		events, err := recoveryStore.Events(t.Context(), base.ID)
		if err != nil || !slices.ContainsFunc(events, func(event domain.DomainEvent) bool { return event.Type == "document.updated" }) {
			t.Fatalf("fold did not publish the document update: %v, %v", len(events), err)
		}
		for _, event := range events {
			if event.Type != "document.updated" {
				continue
			}
			var payload publicapi.DocumentSnapshotReceipt
			if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.Receipt != last.Receipt {
				t.Fatalf("checkpoint event did not identify its receipt: %v", err)
			}
			if len(event.Payload) > 128 {
				t.Fatalf("checkpoint event wrote %d input bytes", len(event.Payload))
			}
		}
		select {
		case event := <-webhooks:
			var snapshot struct{ Entity domain.Document }
			if err := json.Unmarshal(event.Snapshot, &snapshot); err != nil || snapshot.Entity.Content != want ||
				event.ActorID != db.users[1].ID || !jsonEqual(snapshot.Entity.ContentData, rich(want)) {
				t.Fatalf("checkpoint webhook lost the acknowledged entity or actor: %v", err)
			}
		default:
			t.Fatal("checkpoint did not publish a webhook")
		}
		recoveryStore.SetWebhookSink(nil)
		old := authRequest[domain.DocumentRevision](t, reader, http.MethodGet, readPath+"/history/"+saved.Revisions[1].ID, nil, db.key, http.StatusOK)
		if old.Content != original || old.ContentState != f.state || !jsonEqual(old.ContentData, rich(original)) {
			t.Fatal("the original revision lost a projection")
		}
		restored := authRequest[domain.Document](t, reader, http.MethodPost, readPath+"/restore/"+old.ID, nil, db.key, http.StatusOK)
		if restored.Content != original || !jsonEqual(restored.ContentData, rich(original)) {
			t.Fatal("restore lost a projection")
		}
		legacy := authRequest[domain.Document](t, reader, http.MethodPatch, readPath, map[string]string{"content": "Legacy replacement"}, db.key, http.StatusOK)
		if legacy.Content != "Legacy replacement" {
			t.Fatal("legacy write failed after draining checkpoints")
		}
		authRequest[any](t, reader, http.MethodDelete, readPath, nil, db.key, http.StatusNoContent)
	})
	run("ExistingExportIncludesCheckpoint", func(t *testing.T, f *checkpointHTTPFixture) {
		job := authRequest[domain.ExportJob](t, f.owner, http.MethodPost, f.address+"/api/exports", map[string]string{"format": "json"}, f.db.key, http.StatusAccepted)
		jobPath := f.address + "/api/exports/" + job.ID
		for deadline := time.Now().Add(5 * time.Second); job.Status != "completed"; {
			if time.Now().After(deadline) {
				t.Fatal("export job did not complete")
			}
			time.Sleep(20 * time.Millisecond)
			job = authRequest[domain.ExportJob](t, f.owner, http.MethodGet, jobPath, nil, f.db.key, http.StatusOK)
		}
		document, _ := f.seed(t, "Export checkpoint fixture")
		exported := authRequest[struct{ Documents []domain.Document }](t, f.owner, http.MethodGet, jobPath+"/download", nil, f.db.key, http.StatusOK)
		if !slices.ContainsFunc(exported.Documents, func(doc domain.Document) bool {
			return doc.ID == document.ID && doc.Content == original+" first"
		}) {
			t.Fatal("existing JSON export omitted the acknowledged body")
		}
	})
	run("LegacySyncIncludesCheckpoint", func(t *testing.T, f *checkpointHTTPFixture) {
		before := authRequest[changesResponse](t, f.owner, http.MethodGet, f.address+"/api/realtime/changes", nil, f.db.key, http.StatusOK).Head
		document, _ := f.seed(t, "Legacy sync checkpoint fixture")
		changes := authRequest[changesResponse](t, f.owner, http.MethodGet, fmt.Sprintf("%s/api/realtime/changes?since=%d", f.address, before), nil, f.db.key, http.StatusOK)
		if !slices.ContainsFunc(changes.Events, func(event domain.RealtimeEvent) bool {
			return event.Type == "document.updated" && event.AggregateID == document.ID
		}) {
			t.Fatal("legacy sync omitted the checkpoint event")
		}
	})
	run("WorkspaceReadersHandleNineCheckpoints", func(t *testing.T, f *checkpointHTTPFixture) {
		var ids [9]string
		for i := range ids {
			document, _ := f.seed(t, fmt.Sprintf("Search backlog %d", i))
			ids[i] = document.ID
		}
		// Exercise an incomplete reconciliation without depending on fold speed.
		head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, ids[len(ids)-1])
		if err != nil || head.Receipt == "" {
			t.Fatalf("expected a pending checkpoint: %v", err)
		}
		if err := f.db.repo.DeferDocumentCheckpoint(t.Context(), head, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		result := authRequest[domain.SearchResponse](t, f.owner, http.MethodGet, f.address+"/api/search?types=document&q=checkpoint+base+first", nil, f.db.key, http.StatusOK)
		for i, id := range ids {
			if !slices.ContainsFunc(result.Results, func(result domain.SearchResult) bool {
				return result.Type == "document" && result.ID == id
			}) {
				t.Fatalf("search omitted acknowledged checkpoint %d of %d", i+1, len(ids))
			}
		}
		for i := range 9 {
			f.seed(t, fmt.Sprintf("Export backlog %d", i))
		}
		authRequest[domain.ExportJob](t, f.owner, http.MethodPost, f.address+"/api/exports", map[string]string{"format": "json"}, f.db.key, http.StatusAccepted)
	})
	run("DeferredFoldDoesNotBlockTheNextDocument", func(t *testing.T, f *checkpointHTTPFixture) {
		db := f.db
		repo := db.repo
		service := &server{store: repo}
		stuck := f.create(t, "Unrecoverable checkpoint fixture")
		read, err := repo.BeginDocumentRead(t.Context(), db.key, "", nil, store.DocumentReadRequest{
			Ref: stuck.ID, AuthorizationOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = repo.StageDocumentCheckpoint(t.Context(), read, stuck.ID, "", []byte("bad record"), store.DocumentCollaborationUpdate{
			DocumentID: stuck.ID, Data: []byte{0, 0},
		})
		read.Close()
		if err != nil {
			t.Fatal(err)
		}
		good, _ := f.seed(t, "Checkpoint behind bad record")
		now := time.Now().Add(time.Minute)
		if head, err := service.drainDocumentCheckpoint(t.Context(), now); head.DocumentID != stuck.ID || err == nil {
			t.Fatalf("first drain did not fail on the first document: %+v, %v", head, err)
		}
		if head, err := service.drainDocumentCheckpoint(t.Context(), now.Add(time.Second)); head.DocumentID != good.ID || err != nil {
			t.Fatalf("second drain did not install the next document: %+v, %v", head, err)
		}
		for _, path := range []string{"/api/search", "/api/search/semantic"} {
			authRequest[any](t, f.owner, http.MethodGet, f.address+path+"?types=issue&q=checkpoint", nil, db.key, http.StatusOK)
			authRequest[any](t, f.owner, http.MethodGet, f.address+path+"?types=document&q=checkpoint", nil, db.key, http.StatusInternalServerError)
		}
	})
}

func checkpointTestParagraph(doc *ygo.Doc) *ygo.XmlText {
	root := ygo.NewXmlFragment(doc, "prosemirror")
	tx := doc.WriteTxn()
	txt := root.InsertXmlElement(tx, 0, "paragraph").InsertXmlText(tx, 0)
	tx.Commit()
	return txt
}

func checkpointTestText(doc *ygo.Doc) string {
	return ygo.NewXmlFragment(doc, "prosemirror").Get(0).(*ygo.XmlElement).Get(0).(*ygo.XmlText).String()
}

func TestScaleDocumentCheckpointFoldBudget(t *testing.T) {
	t.Setenv("FLOW_METADATA_WORK_BYTES", "402653184")
	config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.DocumentCheckpoints = new(true)
	}
	config.MaxTransactionBytes = 128 << 20
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	db := newScaleDatabaseForStore(t, repo, config, true)
	address := httptest.NewServer(db.handler(t, false))
	defer address.Close()
	owner := db.login(t, address.URL, db.users[0])
	original := strings.Repeat("body ", 600_000)
	doc := ygo.NewDoc()
	text := checkpointTestParagraph(doc)
	rich := func(value string) map[string]any {
		return map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]string{"type": "text", "text": value}}}}}
	}
	insert := func(offset uint64, value string) {
		t.Helper()
		tx := doc.WriteTxn()
		err := text.Insert(tx, offset, value)
		tx.Commit()
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(0, original)
	base := authRequest[domain.Document](t, owner, http.MethodPost, address.URL+"/api/documents", map[string]any{
		"title": "Bounded checkpoint fold", "content": original, "contentData": rich(original),
		"contentState": base64.StdEncoding.EncodeToString(ygo.EncodeStateAsUpdate(doc)),
	}, db.key, http.StatusCreated)
	path := address.URL + "/api/documents/" + base.ID
	checkpointDB := rtSQL(t, config)
	defer checkpointDB.Close()
	setAcknowledgedAt := `UPDATE document_checkpoints SET first_at=?,updated_at=? WHERE receipt=?`
	if config.Driver == "postgres" || config.Driver == "postgresql" {
		setAcknowledgedAt = `UPDATE document_checkpoints SET first_at=$1,updated_at=$2 WHERE receipt=$3`
	}
	for i, suffix := range []string{"A", "B"} {
		vector := ygo.EncodeStateVector(doc)
		insert(uint64(len(base.Content)), suffix)
		update, err := ygo.EncodeDiff(doc, vector)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(rich(base.Content))
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(data)
		input := documentInput{ExpectedVersion: &base.Version, ExpectedContentVersion: &base.ContentVersion, SnapshotDelta: &domain.DocumentSnapshotDelta{
			Content:     &domain.DocumentSplice{Offset: len(base.Content), Insert: suffix},
			Data:        &domain.DocumentSplice{Offset: strings.Index(string(data), base.Content) + len(base.Content), Insert: suffix},
			DataBase:    hex.EncodeToString(digest[:]),
			StateUpdate: base64.StdEncoding.EncodeToString(update),
		}}
		receipt := authRequest[publicapi.DocumentSnapshotReceipt](t, owner, http.MethodPatch, path+"/checkpoint", input, db.key, http.StatusAccepted)
		editor := authRequest[struct {
			Receipt string `json:"checkpointReceipt"`
		}](t, owner, http.MethodGet, path+"?history=summary&checkpoint=latest", nil, db.key, http.StatusOK)
		if editor.Receipt != receipt.Receipt {
			t.Fatal("editor did not read the acknowledged receipt")
		}
		// Model two acknowledgements one second apart even when the large
		// canonical fold and full read take longer than the history window.
		at := base.CreatedAt.Add(time.Duration(i+1) * time.Second).UnixMilli()
		if _, err := checkpointDB.ExecContext(t.Context(), setAcknowledgedAt, at, at, receipt.Receipt); err != nil {
			t.Fatal(err)
		}
		saved := authRequest[domain.Document](t, owner, http.MethodGet, path+"?history=summary", nil, db.key, http.StatusOK)
		if saved.Version != base.Version+1 || saved.Content != base.Content+suffix || !jsonEqual(saved.ContentData, rich(saved.Content)) {
			t.Fatal("canonical fold changed the acknowledged content")
		}
		if len(saved.Revisions) != 2 {
			t.Fatalf("within-window folds left %d revisions, want 2", len(saved.Revisions))
		}
		if !saved.Revisions[0].CreatedAt.Equal(time.UnixMilli(at)) {
			t.Fatal("fold did not use the checkpoint acknowledgement time")
		}
		full := authRequest[domain.Document](t, owner, http.MethodGet, path, nil, db.key, http.StatusOK)
		if full.Content != saved.Content || len(full.Revisions) != 2 || full.Revisions[0].Content != saved.Content ||
			full.Revisions[1].Content != original || full.Revisions[1].ContentState == "" ||
			!jsonEqual(full.Revisions[1].ContentData, rich(original)) {
			t.Fatal("full read did not hydrate the folded version and its baseline")
		}
		base = saved
	}
}

func TestDocumentDetailAdmitsRevisionBeforeHeaders(t *testing.T) {
	t.Setenv("FLOW_METADATA_WORK_BYTES", "402653184")
	repo, err := store.OpenDatabase(store.DatabaseConfig{
		Driver: "sqlite", Path: filepath.Join(t.TempDir(), "document.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if !repo.BoundedMetadataEnabled() {
		t.Fatal("expected bounded metadata")
	}
	s := &server{store: repo}
	w := httptest.NewRecorder()
	s.writeDocumentDetail(w, httptest.NewRequest(http.MethodGet, "/api/documents/doc_1", nil), "workspace", domain.Document{
		ID: "doc_1",
		Revisions: []domain.DocumentRevision{{
			ID: "revision_1", Offloaded: domain.OffloadedContent{"body": {Key: "blob", Size: 1 << 30}},
		}},
	}, func() error { return nil })
	if w.Code != http.StatusServiceUnavailable || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("revision budget refusal returned %d: %s", w.Code, w.Body.String())
	}
}

func TestDocumentDetailRejectsInvalidRevisionSizes(t *testing.T) {
	// A store without bounded residency cannot reject the size at admission.
	s := &server{store: &store.SQLiteStore{}}
	for _, size := range []int{-1, math.MaxInt} {
		w := httptest.NewRecorder()
		s.writeDocumentDetail(w, httptest.NewRequest(http.MethodGet, "/api/documents/doc_1", nil), "workspace", domain.Document{
			ID: "doc_1",
			Revisions: []domain.DocumentRevision{{
				ID: "revision_1", Offloaded: domain.OffloadedContent{"body": {Key: "blob", Size: size}},
			}},
		}, func() error { return nil })
		if w.Code != http.StatusServiceUnavailable || !json.Valid(w.Body.Bytes()) {
			t.Fatalf("invalid revision size %d returned status %d or a non-JSON body", size, w.Code)
		}
	}
}

func TestDocumentSnapshotDeltaValidatesRichProjection(t *testing.T) {
	repo, err := store.OpenDatabase(store.DatabaseConfig{
		Driver: "sqlite", Path: filepath.Join(t.TempDir(), "document.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := &server{store: repo}
	base := `{"attrs":{"level":2},"text":"escaped\" \u7532"}`
	digest := sha256.Sum256([]byte(base))
	body := documentSnapshot{data: base, dataDigest: digest}
	for _, tc := range []struct {
		name, before, insert string
		ok                   bool
	}{
		{"structural", `"level":2`, `"level":3`, true},
		{"escaped text", `\u7532`, `\u4e59`, true},
		{"malformed", `"level":2`, `"level":`, false},
		{"overflowing number", `"level":2`, `"level":1e400`, false},
		{"non-object", base, `[]`, false},
		{"null", base, `null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offset := strings.Index(base, tc.before)
			delta := &domain.DocumentSnapshotDelta{DataBase: hex.EncodeToString(digest[:]), Data: &domain.DocumentSplice{
				Offset: offset, Delete: len(tc.before), Insert: tc.insert,
			}}
			next, release, err := s.applySnapshotDelta(t.Context(), body, delta, true)
			if release != nil {
				defer release()
			}
			if tc.ok {
				if err != nil || next.data != strings.Replace(base, tc.before, tc.insert, 1) {
					t.Fatalf("valid splice yielded %q, %v", next.data, err)
				}
			} else if !errors.Is(err, errInvalidDocumentDelta) {
				t.Fatalf("invalid splice yielded %v", err)
			}
		})
	}
}

func TestDocumentCheckpointReplayAllocatesProjectionsOnce(t *testing.T) {
	repo, err := store.OpenDatabase(store.DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "document.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := &server{store: repo}
	content := strings.Repeat("abc def ", 384<<10)
	data := `{"content":[{"text":"` + content + `"}]}`
	body := documentSnapshot{content: content, data: data, contentWidth: int64(len(content)), dataDigest: sha256.Sum256([]byte(data))}
	edits := make([]documentCheckpointPayload, 5)
	const prefix = len(`{"content":[{"text":"`)
	middle := len(content) / 2
	for i := range edits {
		digest := sha256.Sum256([]byte(data))
		edits[i].Delta = domain.DocumentSnapshotDelta{
			Content:  &domain.DocumentSplice{Offset: middle, Insert: "x"},
			Data:     &domain.DocumentSplice{Offset: middle + prefix, Insert: "x"},
			DataBase: hex.EncodeToString(digest[:]),
		}
		data = spliceDocumentString(data, edits[i].Delta.Data)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	result, closeBody, err := s.replayCheckpointProjections(t.Context(), body, edits)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	defer closeBody()
	if result.data != data || result.content != content[:middle]+"xxxxx"+content[middle:] {
		t.Fatal("replay changed a projection")
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(2*(len(content)+len(data))) {
		t.Fatalf("replay allocated %d bytes for %d bytes of projections", allocated, len(content)+len(data))
	}
}

func TestDocumentCheckpointRichProjectionBorrowsText(t *testing.T) {
	repo, err := store.OpenDatabase(store.DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "document.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := &server{store: repo}
	text := strings.Repeat("plain paragraph ", 1<<18)
	raw := `{"content":[{"content":[{"text":"` + text + `","type":"text"}],"type":"paragraph"}],"type":"doc"}`
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	tree, release, err := s.decodeCheckpointRichData(t.Context(), raw)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	item := tree["content"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if item["text"] != text {
		t.Fatal("decoded paragraph differs")
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= uint64(len(text)) {
		t.Fatalf("allocated %d bytes for a %d byte text slice", allocated, len(text))
	}
}
