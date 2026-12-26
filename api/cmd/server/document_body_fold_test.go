package main

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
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

func TestDocumentBodyFoldAfterTrashPurge(t *testing.T) {
	for _, state := range []string{"pending", "parked"} {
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
			authRequest[any](t, f.admin, http.MethodDelete, strings.TrimSuffix(f.restoreURL(t, id), "/restore"), nil, f.key, http.StatusNoContent)
			drainPostCommitJobs(t, f.service)
			checkDocumentReceiptState(t, f, receipts[0].ID, 0)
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
