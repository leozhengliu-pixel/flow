package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/coder/websocket"
)

func queueDocumentFold(t *testing.T, f initiativeLinkFixture, id, author string) store.DocumentBodyDeltaHead {
	t.Helper()
	ctx, repo := t.Context(), f.repository
	if !repo.DocumentPointSaveEnabled() {
		t.Fatal("expected the SQL document writer")
	}
	if err := repo.RegisterDocumentBodyGeneration(ctx, f.key, id, id, nil); err != nil {
		t.Fatal(err)
	}
	epoch, err := repo.DocumentBodySocketEpoch(ctx, f.key)
	if err != nil {
		t.Fatal(err)
	}
	_, update := encodeBodyTestState(t, "Accepted text")
	appended, err := repo.AppendDocumentBodyDelta(ctx, f.key, id, author, epoch, store.DocumentCollaborationUpdate{
		ID: newCollaborationID(), DocumentID: id, Data: update, CreatedAt: time.Now().UTC(),
	})
	if err != nil || !appended {
		t.Fatalf("append: %t, %v", appended, err)
	}
	return store.DocumentBodyDeltaHead{Workspace: f.key, RecordID: id, CollaborationID: id}
}

func checkDocumentFold(t *testing.T, f initiativeLinkFixture, head store.DocumentBodyDeltaHead, author string) {
	t.Helper()
	if err := f.service.foldDocumentBody(t.Context(), head); err != nil {
		t.Fatal(err)
	}
	if receipts, err := f.repository.DocumentBodyDeltaReceipts(t.Context(), head); err != nil || len(receipts) != 0 {
		t.Fatalf("pending receipts: %d, %v", len(receipts), err)
	}
	checkFoldedDocument(t, f.storedDocument(t, head.RecordID), author)
}

func checkFoldedDocument(t *testing.T, doc domain.Document, author string) {
	t.Helper()
	if doc.Content != "Accepted text" || len(doc.Revisions) == 0 || doc.Revisions[0].Author.ID != author || !slices.Contains(doc.Revisions[0].AuthorIDs, author) {
		t.Fatalf("folded content %q, revisions %+v", doc.Content, doc.Revisions)
	}
}

func TestDocumentBodyFoldAfterMembershipChange(t *testing.T) {
	f := newDocumentNoticeFixture(t)
	defer f.database.sqlDB(t).Close()
	_, reader := f.join(t, "Reader", "member", f.public)
	for _, change := range []string{"removed", "suspended", "deleted"} {
		t.Run(change, func(t *testing.T) {
			client, author := f.join(t, "Writer", "member", f.public)
			d := f.document(t, f.public, reader.ID)
			head := queueDocumentFold(t, f.initiativeLinkFixture, strings.TrimPrefix(d.path, "/api/documents/"), author.ID)
			depart := f.repository.RemoveMember
			if change == "suspended" {
				depart = f.repository.SuspendMember
			}
			if err := depart(t.Context(), f.data.Workspace.ID, author.ID); err != nil {
				t.Fatal(err)
			}
			if change == "deleted" {
				// Clean up the account before simulating a missing user row.
				if err := f.repository.EraseAccount(t.Context(), author.ID); err != nil {
					t.Fatal(err)
				}
				query := "DELETE FROM auth_users WHERE id=?"
				if strings.HasPrefix(f.database.config.Driver, "postgres") {
					query = strings.Replace(query, "?", "$1", 1)
				}
				if _, err := f.database.sqlDB(t).ExecContext(t.Context(), query, author.ID); err != nil {
					t.Fatal(err)
				}
				f.resources.users = slices.DeleteFunc(f.resources.users, func(u domain.User) bool { return u.ID == author.ID })
			}
			checkDocumentFold(t, f.initiativeLinkFixture, head, author.ID)
			if !slices.ContainsFunc(f.notices(t, head.RecordID), func(n domain.Notification) bool {
				return n.Type == notificationDocumentChanges && n.Actor.ID == author.ID && n.RecipientID == reader.ID
			}) {
				t.Error("missing edit notice from the receipt author")
			}
			for _, body := range []string{`{"title":"Later"}`, `{"icon":"Document"}`, `{"subscriberIds":[]}`} {
				w := f.serve(t.Context(), client, "", http.MethodPatch, d.path, body)
				if w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
					t.Errorf("former editor: %d for %s", w.Code, body)
				}
			}
		})
	}
}

func TestDocumentBodyFoldAfterRestore(t *testing.T) {
	for _, route := range []string{"document", "trash"} {
		t.Run(route, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			ctx := t.Context()
			id := f.document(t, map[string]any{"title": "Notes"})
			path := f.host.URL + "/api/documents/" + id
			socket := liveEditSocket(t, f.scalePlatformFixture, f.host, nil)
			joinBodyDeltas(t, socket, id, "")
			_, update := encodeBodyTestState(t, "Accepted text")
			updateID := newCollaborationID()
			writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, id, updateID, update))
			assertUpdateFrame(t, socket, id, updateID, update)
			before := f.storedDocument(t, id)
			if before.Content != "" {
				t.Fatalf("already folded: %q", before.Content)
			}
			head := store.DocumentBodyDeltaHead{Workspace: f.key, RecordID: id, CollaborationID: id}
			now := time.Now().Add(3 * time.Second)
			idle := now.Add(-2 * time.Second)
			due, err := f.repository.DueDocumentBodyDeltas(ctx, idle, time.Time{})
			if err != nil || !slices.Contains(due, head) {
				t.Fatalf("acknowledged edit missing from fold queue: %v", err)
			}
			authRequest[any](t, f.admin, http.MethodDelete, path, nil, f.key, http.StatusNoContent)
			if route == "document" {
				err = f.service.foldDueDocumentBodies(ctx, now)
			} else {
				// A worker can already have selected this head before deletion.
				err = f.service.foldDocumentBody(ctx, head)
			}
			if err != nil {
				t.Fatal(err)
			}
			checkDocumentReceiptState(t, f, updateID, 2)
			due, err = f.repository.DueDocumentBodyDeltas(ctx, idle, time.Time{})
			if err != nil || slices.Contains(due, head) {
				t.Errorf("parked document in fold queue: %t, %v", slices.Contains(due, head), err)
			}
			restore := path + "/restore"
			if route == "trash" {
				restore = f.restoreURL(t, id)
			}
			restored := authRequest[domain.Document](t, f.admin, http.MethodPost, restore, nil, f.key, http.StatusOK)
			if restored.Content != "Accepted text" {
				t.Errorf("restore returned %q", restored.Content)
			}
			if receipts, err := f.repository.DocumentBodyDeltaReceipts(ctx, head); err != nil || len(receipts) != 0 {
				t.Fatalf("pending after restore: %d, %v", len(receipts), err)
			}
			checkFoldedDocument(t, f.storedDocument(t, id), before.Creator.ID)
		})
	}
}

func checkDocumentReceiptState(t *testing.T, f initiativeLinkFixture, updateID string, want int) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	db := rtSQL(t, config)
	defer db.Close()
	query := "SELECT pending FROM document_body_delta_receipts WHERE update_id=?"
	if strings.HasPrefix(config.Driver, "postgres") {
		query = strings.Replace(query, "?", "$1", 1)
	}
	var got int
	if err := db.QueryRowContext(t.Context(), query, updateID).Scan(&got); err != nil || got != want {
		t.Fatalf("receipt state %d, want %d: %v", got, want, err)
	}
}

func TestDocumentBodyFoldSweepQuery(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	var query string
	ctx := store.WithSQLStatementObserver(t.Context(), func(sql string) {
		if strings.Contains(sql, "document_body_delta_receipts") {
			query = strings.Join(strings.Fields(sql), " ")
		}
	})
	if _, err := f.repository.DueDocumentBodyDeltas(ctx, time.Now(), time.Time{}); err != nil {
		t.Fatal(err)
	}
	const want = "SELECT workspace_key,record_id,collaboration_id FROM document_body_delta_receipts WHERE pending=1 GROUP BY workspace_key,record_id,collaboration_id HAVING MAX(created_at)<=? OR MIN(created_at)<=? ORDER BY MIN(created_at) LIMIT 16"
	if query != want {
		t.Fatalf("fold sweep SQL: %s", query)
	}
}

func TestDocumentBodyFoldRestoreRace(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	ctx := t.Context()
	id := f.document(t, map[string]any{"title": "Notes"})
	author := f.storedDocument(t, id).Creator.ID
	head := queueDocumentFold(t, f, id, author)
	path := f.host.URL + "/api/documents/" + id
	authRequest[any](t, f.admin, http.MethodDelete, path, nil, f.key, http.StatusNoContent)
	// Stop one fold after its missing-document read. A peer parks first.
	receipts, err := f.repository.DocumentBodyDeltaReceipts(ctx, head)
	if err != nil || len(receipts) != 1 {
		t.Fatalf("receipt before park: %+v, %v", receipts, err)
	}
	if current, err := f.service.documentBodyHead(ctx, f.key, id, "", nil); err != nil || current.collaboration != "" {
		t.Fatalf("expected missing document: %+v, %v", current, err)
	}
	if err := f.peers.servers[1].foldDocumentBody(ctx, head); err != nil {
		t.Fatal(err)
	}
	checkDocumentReceiptState(t, f, receipts[0].ID, 2)
	// Publication runs after commit and before the restore handler can fold.
	// Resume the stale fold there, while the original edit is still pending.
	var parkErr error
	f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.restored" {
			checkDocumentReceiptState(t, f, receipts[0].ID, 1)
			parkErr = f.peers.stores[1].ParkDocumentBodyDeltas(ctx, head, receipts[0])
			checkDocumentReceiptState(t, f, receipts[0].ID, 1)
		}
	})
	w := f.serve(ctx, f.admin, "", http.MethodPost, "/api/documents/"+id+"/restore", "")
	if w.Code != http.StatusOK || !errors.Is(parkErr, sql.ErrNoRows) {
		t.Fatalf("restore %d, stale park: %v", w.Code, parkErr)
	}
	checkDocumentReceiptState(t, f, receipts[0].ID, 0)
	checkFoldedDocument(t, f.storedDocument(t, id), author)
}

func parkDocumentEdit(t *testing.T, f initiativeLinkFixture, id, author string) store.DocumentBodyDeltaReceipt {
	t.Helper()
	head := queueDocumentFold(t, f, id, author)
	receipts, err := f.repository.DocumentBodyDeltaReceipts(t.Context(), head)
	if err != nil || len(receipts) != 1 {
		t.Fatalf("queued receipts: %d, %v", len(receipts), err)
	}
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/documents/"+id, nil, f.key, http.StatusNoContent)
	if err := f.service.foldDocumentBody(t.Context(), head); err != nil {
		t.Fatal(err)
	}
	checkDocumentReceiptState(t, f, receipts[0].ID, 2)
	return receipts[0]
}

func TestDocumentBodyFoldAfterWorkspaceErasure(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, writer := f.join(t, "Writer", "member", f.public)
	other, err := f.repository.CreateWorkspace(store.ContextWithActor(t.Context(), writer), "Elsewhere", idgen.New("elsewhere-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
	id := f.document(t, map[string]any{"title": "Notes"})
	receipt := parkDocumentEdit(t, f, id, writer.ID)
	erase := f.host.URL + "/api/workspaces/" + f.key + "/members/" + writer.ID + "/erase"
	result := authRequest[map[string]string](t, f.admin, http.MethodPost, erase, map[string]string{"confirmation": writer.Email}, f.key, http.StatusOK)
	account, err := f.repository.UserByID(t.Context(), writer.ID)
	if result["scope"] != "workspace" || err != nil || account.Deleted || account.Email != writer.Email {
		t.Fatalf("expected workspace-only erasure, got %q, %v", result["scope"], err)
	}
	checkDocumentReceiptState(t, f, receipt.ID, 2)
	restored := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents/"+id+"/restore", nil, f.key, http.StatusOK)
	for _, doc := range []domain.Document{restored, f.storedDocument(t, id)} {
		checkFoldedDocument(t, doc, writer.ID)
		if !jsonEqual(doc.Revisions[0].Author, domain.DeletedUserIdentity(writer.ID)) {
			t.Error("expected the workspace's deleted user identity on the restored revision")
		}
	}
}

func foldWithChangeBeforeSave(t *testing.T, f initiativeLinkFixture, head store.DocumentBodyDeltaHead, change func() error) domain.Document {
	t.Helper()
	epoch := f.epoch(t)
	authorRead, changed := false, false
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		// The save reads its stamp after head validation and the author lookup,
		// before opening the transaction that reads the document.
		if strings.Contains(query, "FROM auth_users WHERE id=?") {
			authorRead = true
		}
		if authorRead && !changed && strings.Contains(query, "FROM workspace_states CROSS JOIN record_journal_mode m") {
			changed = true
			if err := change(); err != nil {
				t.Fatal(err)
			}
			if f.epoch(t) == epoch {
				t.Fatal("expected a new workspace epoch before the save")
			}
		}
	})
	if err := f.service.foldDocumentBody(ctx, head); err != nil || !changed {
		t.Fatalf("changed before save=%t, fold: %v", changed, err)
	}
	if receipts, err := f.repository.DocumentBodyDeltaReceipts(t.Context(), head); err != nil || len(receipts) != 0 {
		t.Fatalf("pending receipts: %d, %v", len(receipts), err)
	}
	reader := &scaleDatabase{config: platformDatabaseFixtureScaleDatabaseConfig(t)}
	defer reader.sqlDB(t).Close()
	doc, _ := canonicalDocument(t, reader, f.repository, f.key, head.RecordID)
	return doc
}

func TestDocumentBodyFoldSignInBeforeSave(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, writer := f.join(t, "Writer", "member", f.public)
	id := f.document(t, map[string]any{"title": "Notes"})
	head := queueDocumentFold(t, f, id, writer.ID)
	doc := foldWithChangeBeforeSave(t, f, head, func() error {
		_, _, err := f.repository.Login(t.Context(), f.data.Viewer.Email, "p03-fixture-password")
		return err
	})
	checkFoldedDocument(t, doc, writer.ID)
	if doc.Revisions[0].Author.Email != writer.Email {
		t.Error("expected the original author after another member signed in")
	}
}

func TestDocumentBodyFoldErasureBeforeSave(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, writer := f.join(t, "Writer", "member", f.public)
	id := f.document(t, map[string]any{"title": "Notes"})
	head := queueDocumentFold(t, f, id, writer.ID)
	var event domain.RealtimeEvent
	f.repository.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "document.updated" && e.AggregateID == id {
			event = e
		}
	})
	doc := foldWithChangeBeforeSave(t, f, head, func() error {
		// Commit the workspace mark while the account still has its name.
		return f.repository.ErasePersonFromWorkspace(t.Context(), f.key, writer.ID)
	})
	var published struct {
		Entity domain.Document `json:"entity"`
	}
	if err := json.Unmarshal(event.Payload, &published); err != nil || event.ActorID != writer.ID {
		t.Fatalf("fold event actor %q, payload: %v", event.ActorID, err)
	}
	for _, saved := range []domain.Document{doc, published.Entity} {
		checkFoldedDocument(t, saved, writer.ID)
		if !jsonEqual(saved.Revisions[0].Author, domain.DeletedUserIdentity(writer.ID)) {
			t.Error("expected the erased author on the saved and published revision")
		}
	}
}

func TestDocumentBodyFoldAfterNewerRevision(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, writer := f.join(t, "Writer", "member", f.public)
	id := f.document(t, map[string]any{"title": "Notes"})
	receipt := parkDocumentEdit(t, f, id, writer.ID)
	path := "/api/documents/" + id
	// Save a title on the peer after restore commits and before the body folds.
	var newer domain.DocumentRevision
	f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.restored" {
			renamed := authRequest[domain.Document](t, f.admin, http.MethodPatch, f.peers.second.URL+path, map[string]string{"title": "Renamed"}, f.key, http.StatusOK)
			if len(renamed.Revisions) == 0 {
				t.Fatal("missing title revision")
			}
			newer = renamed.Revisions[0]
		}
	})
	w := f.serve(t.Context(), f.admin, "", http.MethodPost, path+"/restore", "")
	if w.Code != http.StatusOK || !newer.CreatedAt.After(receipt.CreatedAt) || newer.Author.ID == writer.ID || newer.StartedAt == nil {
		t.Fatalf("restore %d, expected a later title revision by another editor", w.Code)
	}
	doc := f.storedDocument(t, id)
	if !slices.ContainsFunc(doc.Revisions, func(r domain.DocumentRevision) bool { return jsonEqual(r, newer) }) {
		t.Error("expected the newer title revision to stay unchanged")
	}
	if doc.Title != "Renamed" || doc.Content != "Accepted text" || !slices.ContainsFunc(doc.Revisions, func(r domain.DocumentRevision) bool {
		return r.ID != newer.ID && r.Author.ID == writer.ID && r.CreatedAt.Equal(receipt.CreatedAt) && r.Content == doc.Content
	}) {
		t.Error("expected a separate text revision at the accepted edit time")
	}
}

func checkDocumentGenerationRows(t *testing.T, head store.DocumentBodyDeltaHead, want int) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	db := rtSQL(t, config)
	defer db.Close()
	for _, table := range []string{"document_body_delta_receipts", "document_body_generations"} {
		query := "SELECT COUNT(*) FROM " + table + " WHERE workspace_key=? AND record_id=? AND collaboration_id=?"
		var got int
		if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(config.Driver, query), head.Workspace, head.RecordID, head.CollaborationID).Scan(&got); err != nil || got != want {
			t.Errorf("%s for %s: got %d, want %d: %v", table, head.CollaborationID, got, want, err)
		}
	}
}

func TestDocumentBodyDiscardAfterVersionRestore(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	ctx := t.Context()
	id := f.document(t, map[string]any{"title": "Notes"})
	author := f.storedDocument(t, id).Creator.ID
	old := queueDocumentFold(t, f, id, author)
	updates, err := f.repository.DocumentCollaborationUpdates(ctx, f.key, id)
	if err != nil || len(updates) != 1 {
		t.Fatalf("original updates: %d, %v", len(updates), err)
	}
	checkDocumentFold(t, f, old, author)
	revision := f.storedDocument(t, id).Revisions[0]
	path := f.host.URL + "/api/documents/" + id + "/restore/" + revision.ID
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, path, nil, f.key, http.StatusOK)
	if doc.CollaborationID == "" || doc.CollaborationID == id {
		t.Fatal("expected a new generation")
	}
	// A peer can accept and finish edits before picking up the discard.
	peer := f.peers.stores[1]
	live := store.DocumentBodyDeltaHead{Workspace: f.key, RecordID: id, CollaborationID: doc.CollaborationID}
	if err := peer.RegisterDocumentBodyGeneration(ctx, f.key, id, live.CollaborationID, updates[0].Data); err != nil {
		t.Fatal(err)
	}
	epoch, err := peer.DocumentBodySocketEpoch(ctx, f.key)
	if err != nil {
		t.Fatal(err)
	}
	edit := store.DocumentCollaborationUpdate{ID: newCollaborationID(), DocumentID: live.CollaborationID, Data: updates[0].Data, CreatedAt: time.Now()}
	if created, err := peer.AppendDocumentBodyDelta(ctx, f.key, id, author, epoch, edit); !created || err != nil {
		t.Fatalf("new generation append: %t, %v", created, err)
	}
	if err := peer.CompleteDocumentBodyDeltas(ctx, live, []string{edit.ID}); err != nil {
		t.Fatal(err)
	}
	checkDocumentGenerationRows(t, old, 1)
	drainPostCommitJobs(t, f.peers.servers[1])
	checkDocumentGenerationRows(t, old, 0)
	checkDocumentGenerationRows(t, live, 1)
	if seed, err := f.repository.DocumentBodyFoldSeed(ctx, live); err != nil || !slices.Equal(seed, updates[0].Data) {
		t.Fatalf("live seed changed: %v", err)
	}
	if created, err := f.repository.AppendDocumentBodyDelta(ctx, f.key, id, author, epoch, edit); created || err != nil {
		t.Fatalf("live retry: %t, %v", created, err)
	}
	if _, err := f.repository.AppendDocumentBodyDelta(ctx, f.key, id, author, epoch, updates[0]); !errors.Is(err, store.ErrDocumentBodyGeneration) {
		t.Fatalf("retired retry: %v", err)
	}
}

func TestDocumentBodyFoldAfterTrashPurge(t *testing.T) {
	for _, state := range []string{"pending", "parked", "expired"} {
		t.Run(state, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			id := f.document(t, map[string]any{"title": "Notes"})
			head := queueDocumentFold(t, f, id, f.storedDocument(t, id).Creator.ID)
			authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/documents/"+id, nil, f.key, http.StatusNoContent)
			receipts, err := f.repository.DocumentBodyDeltaReceipts(t.Context(), head)
			if err != nil || len(receipts) != 1 {
				t.Fatalf("receipts before purge: %+v, %v", receipts, err)
			}
			if state == "parked" {
				if err := f.service.foldDocumentBody(t.Context(), head); err != nil {
					t.Fatal(err)
				}
				checkDocumentReceiptState(t, f, receipts[0].ID, 2)
			}
			checkDocumentGenerationRows(t, head, 1)
			if state == "expired" {
				ctx := f.service.coldWorkerContext(t.Context())
				if n, err := f.service.purgeExpiredTrash(ctx, f.key, time.Now().Add(trashRetention+time.Hour)); err != nil || n != 1 {
					t.Fatalf("expired documents: %d, %v", n, err)
				}
			} else {
				authRequest[any](t, f.admin, http.MethodDelete, strings.TrimSuffix(f.restoreURL(t, id), "/restore"), nil, f.key, http.StatusNoContent)
			}
			drainPostCommitJobs(t, f.service)
			checkDocumentGenerationRows(t, head, 0)
			if receipts, err := f.repository.DocumentBodyDeltaReceipts(t.Context(), head); err != nil || len(receipts) != 0 {
				t.Fatalf("pending after purge: %+v, %v", receipts, err)
			}
			if updates, err := f.repository.DocumentCollaborationUpdates(t.Context(), f.key, id); err != nil || len(updates) != 0 {
				t.Fatalf("updates after purge: %d, %v", len(updates), err)
			}
		})
	}
}

func TestDocumentBodyFoldWithInlineCollections(t *testing.T) {
	for _, field := range []string{"projects", "documents"} {
		t.Run(field, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			defer db.Close()
			id := f.document(t, map[string]any{"title": "Before"})
			author := f.storedDocument(t, id).Creator.ID
			head := queueDocumentFold(t, f, id, author)
			inlineCollections(t, f, db, "repeated", field)
			if due, err := f.repository.DueDocumentBodyDeltas(t.Context(), time.Now().Add(time.Second), time.Time{}); err != nil || !slices.Contains(due, head) {
				t.Fatalf("inline document missing from fold queue: %v", err)
			}
			checkDocumentFold(t, f, head, author)
			storedInline(t, f, db, field)
		})
	}
}

// Archiving a destination changes who can open the document. A fold
// still installs the text accepted before the archive.
func TestDocumentBodyFoldAfterArchiveAndDeparture(t *testing.T) {
	for _, target := range []string{"team", "project"} {
		t.Run(target, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			client, author := f.join(t, "Writer", "member", f.private)
			input := map[string]any{"title": "Before", "teamIds": []string{f.private}}
			var project string
			if target == "project" {
				project = f.project(t, "Destination", f.private)
				input = map[string]any{"title": "Before", "projectIds": []string{project}}
			}
			doc := authRequest[domain.Document](t, client, http.MethodPost, f.host.URL+"/api/documents", input, f.key, http.StatusCreated)
			head := queueDocumentFold(t, f, doc.ID, author.ID)
			if err := f.repository.RemoveMember(t.Context(), f.data.Workspace.ID, author.ID); err != nil {
				t.Fatal(err)
			}
			if target == "project" {
				f.patch(t, "/api/projects/"+project, map[string]any{"archived": true})
				checkDocumentFold(t, f, head, author.ID)
				return
			}
			workspace := f.host.URL + "/api/workspaces/" + f.key
			authRequest[any](t, f.admin, http.MethodDelete, workspace+"/teams/"+f.private, nil, "", http.StatusNoContent)
			if err := f.service.foldDocumentBody(t.Context(), head); err != nil {
				t.Fatal(err)
			}
			if receipts, err := f.repository.DocumentBodyDeltaReceipts(t.Context(), head); err != nil || len(receipts) != 0 {
				t.Fatalf("pending receipts: %d, %v", len(receipts), err)
			}
			authRequest[any](t, f.admin, http.MethodPost, workspace+"/deleted-teams/"+f.private+"/restore", nil, "", http.StatusOK)
			checkFoldedDocument(t, f.storedDocument(t, doc.ID), author.ID)
		})
	}
}
