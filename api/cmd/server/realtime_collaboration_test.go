package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"

	"github.com/coder/websocket"

	"flow/api/internal/store"
)

func TestRealtimeOverflowCollapsesToResync(t *testing.T) {
	hub := newRealtimeHub()
	channel, unsubscribe := hub.subscribe("workspace")
	defer unsubscribe()
	for index := 0; index < 65; index++ {
		hub.publish("workspace", domain.RealtimeEvent{ID: fmt.Sprintf("event_%d", index), Type: "issue.updated", CreatedAt: time.Now().UTC()})
	}
	select {
	case event := <-channel:
		if event.Type != "workspace.resync_required" {
			t.Fatalf("overflow event = %q", event.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("overflow did not emit resync event")
	}
}

func TestRealtimeHubReplaysEventsAfterCursor(t *testing.T) {
	hub := newRealtimeHub()
	hub.publish("workspace", domain.RealtimeEvent{ID: "event_1", Type: "issue.updated"})
	hub.publish("workspace", domain.RealtimeEvent{ID: "event_2", Type: "project.updated"})
	channel, unsubscribe := hub.subscribeSince("workspace", "event_1")
	defer unsubscribe()
	select {
	case event := <-channel:
		if event.ID != "event_2" || event.Type != "project.updated" {
			t.Fatalf("replayed event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("replay did not deliver the event after the cursor")
	}
}

func TestRealtimeHubRequestsResyncWhenCursorExpired(t *testing.T) {
	hub := newRealtimeHub()
	channel, unsubscribe := hub.subscribeSince("workspace", "missing")
	defer unsubscribe()
	select {
	case event := <-channel:
		if event.Type != "workspace.resync_required" {
			t.Fatalf("expired cursor event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("expired cursor did not request a resync")
	}
}

func TestCollaborationSocketBroadcastsAndPersistsDocumentUpdates(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newHandler(service)
	server := httptest.NewServer(handler)
	defer server.Close()

	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	issue := bootstrap.Issues[0]
	documentID := "document_content_" + issue.ID
	first := dialCollaborationSocket(t, server.URL, "first")
	defer first.CloseNow()
	second := dialCollaborationSocket(t, server.URL, "second")
	defer second.CloseNow()
	joinDocument(t, first, issue.ID, documentID)
	joinDocument(t, second, issue.ID, documentID)

	payload := []byte{1, 2, 3, 4, 5}
	frame := encodeCollaborationFrame(collaborationUpdateFrame, documentID, "collab_test_update", payload)
	writeSocket(t, first, websocket.MessageBinary, frame)
	assertUpdateFrame(t, first, documentID, "collab_test_update", payload)
	assertUpdateFrame(t, second, documentID, "collab_test_update", payload)

	updates, err := repository.DocumentCollaborationUpdates(context.Background(), bootstrap.Workspace.URLKey, documentID)
	if err != nil || len(updates) != 1 || string(updates[0].Data) != string(payload) {
		t.Fatalf("persisted updates=%#v err=%v", updates, err)
	}

	requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issues/"+issue.ID, map[string]any{
		"description": "Collaborative copy", "descriptionState": `{"type":"doc","content":[{"type":"paragraph"}]}`,
		"descriptionData": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph"}}},
		"contentState":    "AQID", "documentUpdateIds": []string{"collab_test_update"},
	}, http.StatusOK)
	drainPostCommitJobs(t, service)
	updates, err = repository.DocumentCollaborationUpdates(context.Background(), bootstrap.Workspace.URLKey, documentID)
	if err != nil || len(updates) != 0 {
		t.Fatalf("compacted updates=%#v err=%v", updates, err)
	}

	writeSocket(t, first, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, documentID, "collab_delete_cleanup", []byte{9}))
	assertUpdateFrame(t, first, documentID, "collab_delete_cleanup", []byte{9})
	assertUpdateFrame(t, second, documentID, "collab_delete_cleanup", []byte{9})
	requestJSON[any](t, handler, http.MethodDelete, "/api/issues/"+issue.ID, nil, http.StatusNoContent)
	drainPostCommitJobs(t, service)
	updates, err = repository.DocumentCollaborationUpdates(context.Background(), bootstrap.Workspace.URLKey, documentID)
	if err != nil || len(updates) != 0 {
		t.Fatalf("deleted issue left collaboration updates=%#v err=%v", updates, err)
	}
}

func TestCollaborationFrameRoundTrip(t *testing.T) {
	want := []byte{9, 8, 7}
	encoded := encodeCollaborationFrame(collaborationUpdateFrame, "document_1", "collab_1", want)
	kind, documentID, updateID, payload, err := decodeCollaborationFrame(encoded)
	if err != nil || kind != collaborationUpdateFrame || documentID != "document_1" || updateID != "collab_1" || string(payload) != string(want) {
		t.Fatalf("decoded kind=%d document=%q update=%q payload=%v err=%v", kind, documentID, updateID, payload, err)
	}
}

func TestCollaborationFrameBounds(t *testing.T) {
	longID := strings.Repeat("d", math.MaxUint16)
	for _, fixture := range []struct {
		name     string
		kind     byte
		updateID string
		header   int
	}{
		{"awareness", collaborationAwarenessFrame, "", 3 + len(longID)},
		{"update", collaborationUpdateFrame, longID, 5 + 2*len(longID)},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			data := make([]byte, maxCollaborationFrameSize-fixture.header+1)
			payload := data[:len(data)-1]
			payload[len(payload)-1] = 7
			frame := encodeCollaborationFrame(fixture.kind, longID, fixture.updateID, payload)
			if len(frame) != maxCollaborationFrameSize {
				t.Fatalf("maximum frame length = %d", len(frame))
			}
			kind, documentID, updateID, decoded, err := decodeCollaborationFrame(frame)
			if err != nil || kind != fixture.kind || documentID != longID || updateID != fixture.updateID || !bytes.Equal(decoded, payload) {
				t.Fatal("maximum frame did not round-trip", err)
			}
			if encodeCollaborationFrame(fixture.kind, longID, fixture.updateID, data) != nil {
				t.Fatal("encoder accepted a frame one byte over the limit")
			}
			if _, _, _, _, err := decodeCollaborationFrame(append(frame, 0)); err == nil {
				t.Fatal("decoder accepted a frame one byte over the limit")
			}
		})
	}
	for _, ids := range [][2]string{{"", "update"}, {longID + "d", "update"}, {"doc", longID + "u"}} {
		if encodeCollaborationFrame(collaborationUpdateFrame, ids[0], ids[1], []byte{1}) != nil {
			t.Fatal("encoder accepted an invalid ID length")
		}
	}
	if encodeCollaborationFrame(collaborationUpdateFrame, "doc", "update", nil) != nil {
		t.Fatal("encoder accepted an empty payload")
	}
}

func TestCollaborationSocketStandaloneDocumentJoin(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	server := httptest.NewServer(handler)
	defer server.Close()
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if len(bootstrap.Documents) == 0 {
		t.Skip("seed workspace has no standalone documents")
	}
	connection := dialCollaborationSocket(t, server.URL, "standalone")
	defer connection.CloseNow()
	raw, _ := json.Marshal(map[string]string{"type": "document.join", "documentId": bootstrap.Documents[0].ID})
	writeSocket(t, connection, websocket.MessageText, raw)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	messageType, message, err := connection.Read(ctx)
	if err != nil || messageType != websocket.MessageText || !strings.Contains(string(message), `"type":"document.sync"`) {
		t.Fatalf("standalone join response type=%v message=%s err=%v", messageType, message, err)
	}
}

func dialCollaborationSocket(t *testing.T, serverURL, clientID string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	url := strings.Replace(serverURL, "http://", "ws://", 1) + "/api/realtime/socket?workspace=test-workspace&clientId=" + clientID
	connection, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return connection
}

func joinDocument(t *testing.T, connection *websocket.Conn, issueID, documentID string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"type": "document.join", "issueId": issueID, "documentId": documentID})
	writeSocket(t, connection, websocket.MessageText, raw)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	messageType, message, err := connection.Read(ctx)
	if err != nil || messageType != websocket.MessageText || !strings.Contains(string(message), `"type":"document.sync"`) {
		t.Fatalf("join response type=%v message=%s err=%v", messageType, message, err)
	}
}

func writeSocket(t *testing.T, connection *websocket.Conn, messageType websocket.MessageType, message []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := connection.Write(ctx, messageType, message); err != nil {
		t.Fatal(err)
	}
}

func assertUpdateFrame(t *testing.T, connection *websocket.Conn, documentID, updateID string, payload []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	messageType, raw, err := connection.Read(ctx)
	if err != nil || messageType != websocket.MessageBinary {
		t.Fatalf("update response type=%v err=%v", messageType, err)
	}
	kind, gotDocumentID, gotUpdateID, gotPayload, err := decodeCollaborationFrame(raw)
	if err != nil || kind != collaborationUpdateFrame || gotDocumentID != documentID || gotUpdateID != updateID || string(gotPayload) != string(payload) {
		t.Fatalf("update frame kind=%d document=%q update=%q payload=%v err=%v", kind, gotDocumentID, gotUpdateID, gotPayload, err)
	}
}

func TestRealtimeResyncJoinedEditors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newTestRealtimeHub(t)
		add := func(workspace string) *realtimeSocketClient {
			client := hub.addSocket(workspace, "editor", func() { t.Error("unexpected cancellation") })
			t.Cleanup(func() { hub.removeSocket(client) })
			return client
		}
		var editors []*realtimeSocketClient
		for range 1000 {
			client := add("docs")
			client.documentAccess["collab"] = &documentSocketAccess{documentID: "record", refreshBase: true}
			hub.joinDocument(client, "collab")
			editors = append(editors, client)
		}
		revoked := add("docs")
		revoked.credentialRevoked = true
		revoked.documentAccess["collab"] = &documentSocketAccess{documentID: "record", refreshBase: true}
		hub.joinDocument(revoked, "collab")
		closing := add("docs")
		ctx, cancel := context.WithCancel(t.Context())
		closing.lifetime = ctx
		closing.documentAccess["collab"] = &documentSocketAccess{documentID: "record", refreshBase: true}
		hub.joinDocument(closing, "collab")
		legacy := add("docs")
		legacy.documentAccess["collab"] = &documentSocketAccess{documentID: "record"}
		hub.joinDocument(legacy, "collab")
		legacyRetries := 0
		legacy.cancel = func() { legacyRetries++ }
		legacy.closeForRetry = func() { t.Error("unexpected database outage for an older page") }
		fresh := add("docs")
		fresh.documentAccess["new"] = &documentSocketAccess{documentID: "new", body: documentBodySocketAccess{recordID: "new"}}
		fresh.closeForRetry = func() { t.Error("unexpected database outage for a new document") }
		hub.joinDocument(fresh, "new")
		idle := add("docs")
		issue := add("issues")
		issue.issueDocuments["description"] = "issue"
		hub.joinDocument(issue, "description")
		retries := 0
		issue.cancel = func() { retries++ }
		issue.closeForRetry = func() { t.Error("unexpected database outage for an issue") }
		cancel()
		hub.resyncAll()
		synctest.Wait()
		count := 0
		for i, client := range editors {
			if (len(client.send) == 1) != (i < 8) {
				t.Fatalf("first batch out of order at editor %d", i)
			}
			count += len(client.send)
		}
		if count == 0 || count > 8 {
			t.Fatalf("first batch refreshed %d editors", count)
		}
		// A second reconnect puts the first eight behind everyone still waiting.
		hub.resyncAll()
		time.Sleep(12400 * time.Millisecond)
		synctest.Wait()
		for _, client := range editors {
			if len(client.send) != 1 {
				t.Fatal("a waiting editor was overtaken")
			}
		}
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if len(fresh.send) != 1 {
			t.Fatal("new document did not rejoin once")
		}
		rejoin := <-fresh.send
		rejoin.release(fresh)
		var command map[string]string
		if json.Unmarshal(rejoin.data, &command) != nil || rejoin.documentID != "new" || command["type"] != "document.rejoin" || command["documentId"] != "new" {
			t.Error("expected an in-place rejoin", command)
		}
		if legacyRetries != 1 || len(legacy.send) != 0 || len(closing.send) != 0 {
			t.Fatalf("legacy retries=%d, legacy messages=%d, closing messages=%d", legacyRetries, len(legacy.send), len(closing.send))
		}
		if len(revoked.send) != 0 {
			t.Error("revoked socket received a refresh")
		}
		if retries != 1 || len(issue.send) != 0 || len(idle.send) != 0 {
			t.Fatalf("issue retries=%d, issue messages=%d, idle messages=%d", retries, len(issue.send), len(idle.send))
		}
		for i, client := range editors {
			want := 1
			if i < 8 {
				want++
			}
			if len(client.send) != want {
				t.Fatalf("got %d refreshes, want %d", len(client.send), want)
			}
			message := <-client.send
			var frame map[string]string
			err := json.Unmarshal(message.data, &frame)
			message.release(client)
			if err != nil || message.documentID != "collab" || frame["type"] != "document.refresh" || frame["documentId"] != "collab" || frame["recordId"] != "record" {
				t.Fatalf("unexpected refresh: %v", frame)
			}
		}
	})
}

func TestDocumentRefreshAccessRetry(t *testing.T) {
	hub := newTestRealtimeHub(t)
	s := &server{realtime: hub}
	for _, failure := range []error{store.ErrMetadataWorkBudget, store.ErrColdMetadataBusy, store.ErrDatabaseWriteBusy, store.ErrRecordSpoolContended, store.ErrResourceAccessChanged, store.ErrAuthForbidden, store.ErrDocumentBodyGeneration, store.ErrDatabaseUnavailable} {
		t.Run(failure.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := hub.addSocket("docs", "editor", cancel)
			defer hub.removeSocket(client)
			client.lifetime = ctx
			client.documentAccess["doc"] = &documentSocketAccess{documentID: "record", body: documentBodySocketAccess{recordID: "record"}}
			client.checkBodyAccess = func(context.Context, string) (documentBodySocketAccess, error) {
				return documentBodySocketAccess{}, failure
			}
			hub.joinDocument(client, "doc")
			if err := s.socketMessageAccessError(client, documentRefreshMessage("doc", "record")); err != failure {
				t.Fatal("access check lost its error", err)
			}
			// A denial or conflict has its own notice. The writer handles connection loss.
			wantCancel := failure != store.ErrAuthForbidden && failure != store.ErrDocumentBodyGeneration && failure != store.ErrDatabaseUnavailable
			if (ctx.Err() != nil) != wantCancel {
				t.Errorf("canceled = %t, want %t", ctx.Err() != nil, wantCancel)
			}
		})
	}
}
