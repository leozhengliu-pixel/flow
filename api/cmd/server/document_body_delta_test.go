package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/boundedcrdt"
	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/Deln0r/ygo"
	"github.com/coder/websocket"
)

func joinBodyDeltas(t *testing.T, socket *websocket.Conn, id, seed string) collaborationSyncMessage {
	t.Helper()
	command, err := json.Marshal(map[string]any{"type": "document.join", "documentId": id, "bodyDeltas": true, "bodySeed": seed})
	if err != nil {
		t.Fatal(err)
	}
	writeSocket(t, socket, websocket.MessageText, command)
	_, raw := readSocketMessage(t, socket)
	var reply collaborationSyncMessage
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Type != "document.sync" || !reply.BodyDeltas {
		t.Fatalf("body delta join: %s (%v)", raw, err)
	}
	return reply
}

func encodeBodyTestState(t *testing.T, markdown string) (string, []byte) {
	t.Helper()
	return encodeBodyTestTree(t, parseDocumentBody(markdown))
}

func encodeBodyTestTree(t *testing.T, rich map[string]any) (string, []byte) {
	t.Helper()
	doc, err := boundedcrdt.NewDoc(t.Context(), func(uint64) (func(), error) { return func() {}, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer doc.Close()
	if err := doc.ReconcileDocumentJSON(rich); err != nil {
		t.Fatal(err)
	}
	state, err := doc.EncodeState()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(state)
	if err != nil {
		t.Fatal(err)
	}
	return state, raw
}

func TestDocumentBodySocketAppendFoldAndReplay(t *testing.T) {
	repo, handler := newDocumentLifecycleServer(t)
	service := &server{store: repo, authDisabled: true, realtime: newRealtimeHub()}
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	const workspace = "test-workspace"
	doc := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Fold target"}, http.StatusCreated)
	socket := dialAuthenticatedCollaborationSocket(t, httpServer.Client(), httpServer.URL, "fold-editor")
	t.Cleanup(func() { _ = socket.CloseNow() })
	joinBodyDeltas(t, socket, doc.ID, "")
	const base = "# Summary\n\nA **bold** note with a [link](https://example.test)"
	const attachment = "::file[Report](/uploads/monthly%20report.txt){size=\"7\" type=\"text/plain\"}"
	display := firstNonEmpty(doc.Creator.DisplayName, doc.Creator.Name)
	markdown := base + "\n\nOutboxNeedle @" + display + "\n\n" + attachment
	rich := parseDocumentBody(base)
	rich["content"] = append(documentChildren(rich), documentChildren(mentionDocument(domain.User{ID: doc.Creator.ID, Name: display}, "OutboxNeedle"))...)
	rich["content"] = append(documentChildren(rich), map[string]any{"type": "file", "attrs": map[string]any{
		"src": "/uploads/monthly report.txt", "title": "Report", "size": 7, "contentType": "text/plain",
	}})
	state, update := encodeBodyTestTree(t, rich)
	const updateID = "collab_body_test"
	frame := encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, updateID, update)
	writeSocket(t, socket, websocket.MessageBinary, frame)
	assertUpdateFrame(t, socket, doc.ID, updateID, update)
	heads, err := repo.DueDocumentBodyDeltas(t.Context(), time.Now().Add(time.Second), time.Time{})
	if err != nil || len(heads) != 1 {
		t.Fatalf("durable fold heads = %+v, %v", heads, err)
	}
	receipts, err := repo.DocumentBodyDeltaReceipts(t.Context(), heads[0])
	if err != nil || len(receipts) != 1 || receipts[0].ActorID != doc.Creator.ID {
		t.Fatalf("durable actor = %+v, %v; creator %s", receipts, err, doc.Creator.ID)
	}
	if err := service.foldDocumentBody(t.Context(), heads[0], nil); err != nil {
		t.Fatal(err)
	}
	saved := requestJSON[domain.Document](t, handler, http.MethodGet, "/api/documents/"+doc.ID, nil, http.StatusOK)
	baseline := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Patch target"}, http.StatusCreated)
	patched := requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+baseline.ID, map[string]any{
		"content": markdown, "contentData": rich, "contentState": state,
	}, http.StatusOK)
	if saved.Content != patched.Content || !jsonEqual(saved.ContentData, patched.ContentData) || len(saved.Revisions) != len(patched.Revisions) ||
		!saved.UpdatedAt.Equal(receipts[0].CreatedAt) || len(saved.Revisions) == 0 || saved.Revisions[0].Author.ID != receipts[0].ActorID {
		t.Fatalf("fold = %q, patch = %q, matching rich body = %t, revisions = %d vs %d, actor/time = %+v",
			saved.Content, patched.Content, jsonEqual(saved.ContentData, patched.ContentData), len(saved.Revisions), len(patched.Revisions), receipts[0])
	}
	if saved.Revisions[0].Content != patched.Revisions[0].Content || !jsonEqual(saved.Revisions[0].ContentData, patched.Revisions[0].ContentData) {
		t.Fatal("fold and PATCH projected different history")
	}
	results := requestJSON[domain.SearchResponse](t, handler, http.MethodGet, "/api/search?q=OutboxNeedle&types=document", nil, http.StatusOK)
	for _, id := range []string{doc.ID, baseline.ID} {
		if !slices.ContainsFunc(results.Results, func(result domain.SearchResult) bool { return result.ID == id }) {
			t.Fatalf("search did not index document %s: %+v", id, results.Results)
		}
	}
	writeSocket(t, socket, websocket.MessageBinary, frame)
	assertUpdateFrame(t, socket, doc.ID, updateID, update)
	if rows, err := repo.DocumentCollaborationUpdates(t.Context(), workspace, doc.ID); err != nil || len(rows) != 0 {
		t.Fatalf("replayed batch was appended again: %d rows, %v", len(rows), err)
	}
	writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, updateID, []byte{0, 0}))
	if _, raw := readSocketMessage(t, socket); !strings.Contains(string(raw), `"type":"error"`) {
		t.Fatalf("changed bytes accepted for an existing ID: %s", raw)
	}
}

func TestDocumentBodyFoldPreservesDevelopmentMember(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("w", 32))))
	repo, handler := newDocumentLifecycleServer(t)
	service := &server{store: repo, authDisabled: true, realtime: newRealtimeHub()}
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	const workspace = "test-workspace"
	doc := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]string{"title": "Fold after profile edit"}, http.StatusCreated)
	socket := dialAuthenticatedCollaborationSocket(t, httpServer.Client(), httpServer.URL, "fold-profile-editor")
	t.Cleanup(func() { _ = socket.CloseNow() })
	joinBodyDeltas(t, socket, doc.ID, "")
	const body = "Saved before the member rename"
	_, update := encodeBodyTestState(t, body)
	const updateID = "collab_before_member_rename"
	writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, updateID, update))
	assertUpdateFrame(t, socket, doc.ID, updateID, update)

	const displayName = "Alexandra Montgomery"
	const email = "alexandra-fold@example.test"
	requestJSON[domain.WorkspaceMember](t, handler, http.MethodPatch, "/api/workspaces/"+workspace+"/members/"+doc.Creator.ID,
		map[string]string{"displayName": displayName, "email": email}, http.StatusOK)
	assertUser := func() {
		t.Helper()
		page := requestJSON[store.RecordPage](t, handler, http.MethodGet,
			"/api/resource-windows/members?workspace="+workspace+"&collection=users&q=Alexandra", nil, http.StatusOK)
		if len(page.Items) != 1 {
			t.Fatalf("search for renamed user returned %d entries, want 1", len(page.Items))
		}
		var user domain.User
		if err := json.Unmarshal(page.Items[0].Data, &user); err != nil {
			t.Fatal(err)
		}
		if user.ID != doc.Creator.ID || user.DisplayName != displayName || user.Email != email {
			t.Fatalf("user window identity = %+v, want %s (%s)", user, displayName, email)
		}
	}
	assertUser()

	head := store.DocumentBodyDeltaHead{Workspace: workspace, RecordID: doc.ID, CollaborationID: doc.ID}
	if err := service.foldDocumentBody(t.Context(), head, nil); err != nil {
		t.Fatal(err)
	}
	assertUser()
	saved := requestJSON[domain.Document](t, handler, http.MethodGet, "/api/documents/"+doc.ID, nil, http.StatusOK)
	if saved.Content != body || saved.UpdatedBy == nil || saved.UpdatedBy.ID != doc.Creator.ID || saved.UpdatedBy.DisplayName != displayName {
		t.Fatalf("folded content = %q, editor = %+v", saved.Content, saved.UpdatedBy)
	}
}

func TestCollaborationSocketRetriesBusyJoin(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "First editor"}, workspace, http.StatusCreated)
		other := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "Second editor"}, workspace, http.StatusCreated)
		dial := func() *websocket.Conn {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			socket, _, err := websocket.Dial(ctx, strings.Replace(f.host.URL, "http://", "ws://", 1)+"/api/realtime/socket?workspace="+workspace+"&clientId=busy-join", &websocket.DialOptions{HTTPClient: f.admin})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { socket.CloseNow() })
			return socket
		}
		socket := dial()
		joinBodyDeltas(t, socket, doc.ID, "")
		state, update := encodeBodyTestState(t, "First editor's text")
		const id = "collab_before_busy_join"
		writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, id, update))
		assertUpdateFrame(t, socket, doc.ID, id, update)

		// A permanent refusal leaves the existing editor connected.
		join := []byte(`{"type":"document.join","documentId":"missing"}`)
		writeSocket(t, socket, websocket.MessageText, join)
		if _, raw := readSocketMessage(t, socket); !strings.Contains(string(raw), `"type":"error"`) {
			t.Fatalf("missing document: %s", raw)
		}

		// Leave less than the initial 2 MiB for either metadata read.
		release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting() - 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		// A refused update on the already joined document stays a frame error.
		_, mention := encodeBodyTestTree(t, mentionDocument(f.data.Viewer, "Mention"))
		writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, "collab_busy_frame", mention))
		if _, raw := readSocketMessage(t, socket); !strings.Contains(string(raw), `"type":"error"`) {
			t.Fatal("busy update did not return a frame error")
		}

		second, _ := json.Marshal(map[string]any{"type": "document.join", "documentId": other.ID, "bodyDeltas": true})
		writeSocket(t, socket, websocket.MessageText, second)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, raw, err := socket.Read(ctx)
		if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
			t.Fatalf("busy join: got %s, %v, want close 1013", raw, err)
		}
		release()
		sync := joinBodyDeltas(t, dial(), doc.ID, "")
		if len(sync.Updates) != 1 || sync.Updates[0].ID != id || sync.Updates[0].Data != state {
			t.Fatal("rejoin did not recover the first editor's update once")
		}
	}
}

func TestDocumentBodySocketRevokesEditors(t *testing.T) {
	httpServer, owner, _, alice, bob, document := documentNotificationFixture(t)
	writer := dialAuthenticatedCollaborationSocket(t, alice.client, httpServer.URL, "body-writer")
	reader := dialAuthenticatedCollaborationSocket(t, bob.client, httpServer.URL, "body-reader")
	defer writer.CloseNow()
	defer reader.CloseNow()
	if joinBodyDeltas(t, writer, document.ID, "").ReadOnly || !joinBodyDeltas(t, reader, document.ID, "").ReadOnly {
		t.Fatal("body delta socket did not enforce initial roles")
	}
	_, update := encodeBodyTestState(t, "Editor update")
	writeSocket(t, reader, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, document.ID, "collab_readonly", update))
	expectSocketNotice(t, reader, "document.readonly", document.ID)
	authRequest[[]domain.DocumentPermission](t, owner, http.MethodPut, httpServer.URL+"/api/documents/"+document.ID+"/permissions", map[string]any{
		"permissions": []map[string]string{{"subjectType": "user", "subjectId": alice.user.ID, "role": "editor"}},
	}, "test-workspace", http.StatusOK)
	writeSocket(t, writer, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, document.ID, "collab_after_body_revoke", update))
	assertUpdateFrame(t, writer, document.ID, "collab_after_body_revoke", update)
	expectSocketNotice(t, reader, "document.revoked", document.ID)
}

var socketSignInPolicies = []struct {
	name    string
	tighten func(*domain.Bootstrap)
}{
	{"single sign-on", func(data *domain.Bootstrap) {
		data.WorkspaceSettings.DisableAdminBypass = true
		data.IdentityProviders = []domain.IdentityProvider{{ID: "idp", Issuer: "https://sso.example.test", Enabled: true, Enforced: true}}
	}},
	{"second factor", func(data *domain.Bootstrap) { data.WorkspaceSettings.RequireTwoFactor = true }},
	{"session duration", func(data *domain.Bootstrap) { data.WorkspaceSettings.SessionDurationDays = 7 }},
}

func TestIssueSocketSignInPolicy(t *testing.T) {
	for _, test := range socketSignInPolicies {
		t.Run(test.name, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
			ws := f.data.Workspace.URLKey
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				map[string]string{"title": "Open issue", "teamId": f.data.Teams[0].ID}, ws, http.StatusCreated)
			if test.name == "session duration" {
				if err := f.repository.BackdateSessionForTesting(t.Context(), sessionTokenOf(t, f.admin, f.host.URL), 10*24*time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			p := syncChangesPeer(t, f, config, "")
			host := httptest.NewServer(newHandler(p.peer))
			t.Cleanup(host.Close)
			if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			socket := (&revocationPeers{readerURL: host.URL, workspace: ws}).socket(t, f.admin)
			id := "document_content_" + issue.ID
			if issue.DocumentContent != nil && issue.DocumentContent.ID != "" {
				id = issue.DocumentContent.ID
			}
			joinIssueDescription(t, socket, issue.ID, id)
			h := p.peer.realtime
			h.mu.Lock()
			var client *realtimeSocketClient
			for _, client = range h.sockets[ws] {
				break
			}
			h.mu.Unlock()
			if client == nil {
				t.Fatal("no open issue socket")
			}
			// Keep the live socket untouched. Count only the credential part
			// of the same outgoing check, independently of issue projection.
			count := 0
			frame := &realtimeSocketClient{lifetime: client.lifetime, cancel: func() {},
				documents: map[string]struct{}{id: {}}, issueDocuments: map[string]string{id: issue.ID},
				checkIssue: client.checkIssue, checkCredential: func(ctx context.Context) (bool, error) {
					return client.checkCredential(store.WithSQLStatementObserver(ctx, func(string) { count++ }))
				}}
			message := realtimeSocketMessage{documentID: id}
			for range 2 {
				count = 0
				if err := p.peer.socketMessageAccessError(frame, message); err != nil || count != 6 {
					t.Fatalf("issue frame credential statements=%d want 6, err=%v", count, err)
				}
			}
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
				test.tighten(data)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p.refuseRefresh(t)
			if err := p.peer.socketMessageAccessError(frame, message); !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatalf("next issue frame: %v", err)
			}
			p.assertBehind(t)
		})
	}
}

func TestDocumentBodySocketWithoutSignInAfterPolicyChange(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	if !repo.DocumentPointSaveEnabled() || repo.DefaultViewer().ID == "" {
		t.Fatal("expected point checks with a default viewer")
	}
	if _, status, err := repo.WorkspaceRole(t.Context(), f.data.Workspace.ID, repo.DefaultViewer().ID); err == nil && status == "active" {
		t.Fatal("default viewer belongs to workspace")
	}
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "Live edit"}, ws, http.StatusCreated)
	host := httptest.NewServer(newTestHandler(t, &server{store: repo, authDisabled: true, uploadPath: t.TempDir()}))
	t.Cleanup(host.Close)
	socket := (&revocationPeers{readerURL: host.URL, workspace: ws}).socket(t, host.Client())
	if joinBodyDeltas(t, socket, doc.ID, "").ReadOnly {
		t.Fatal("expected editable join")
	}
	before, err := repo.DocumentBodySocketEpoch(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "project.created", "unrelated", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: "unrelated", Name: "Other", TeamIDs: []string{data.Teams[0].ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if after, err := repo.DocumentBodySocketEpoch(t.Context(), ws); err != nil || after == before {
		t.Fatalf("expected policy change, err=%v", err)
	}
	_, update := encodeBodyTestState(t, "Next edit")
	const updateID = "collab_unsigned_edit"
	writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, updateID, update))
	assertUpdateFrame(t, socket, doc.ID, updateID, update)
}

func TestDocumentBodySocketSignInPolicy(t *testing.T) {
	for _, test := range socketSignInPolicies {
		t.Run(test.name, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
			workspace := f.data.Workspace.URLKey
			doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "Live editor"}, workspace, http.StatusCreated)
			if test.name == "session duration" {
				if err := f.repository.BackdateSessionForTesting(t.Context(), sessionTokenOf(t, f.admin, f.host.URL), 10*24*time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			p := syncChangesPeer(t, f, config, "")
			host := httptest.NewServer(newHandler(p.peer))
			t.Cleanup(host.Close)
			if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			socket := (&revocationPeers{readerURL: host.URL, workspace: workspace}).socket(t, f.admin)
			if joinBodyDeltas(t, socket, doc.ID, "").ReadOnly {
				t.Fatal("expected an editable document")
			}
			hub := p.peer.realtime
			hub.mu.Lock()
			var client *realtimeSocketClient
			for _, client = range hub.sockets[workspace] {
				break
			}
			hub.mu.Unlock()
			if client == nil || client.checkBodyRole == nil {
				t.Fatal("expected a document editor with point access checks")
			}
			statements := 0
			ctx := store.WithSQLStatementObserver(client.lifetime, func(string) { statements++ })
			access, err := client.checkBodyAccess(ctx, doc.ID)
			if err != nil || !access.canEdit || statements != 1 {
				t.Fatalf("unchanged epoch: editable=%t statements=%d, want only the epoch read, err=%v", access.canEdit, statements, err)
			}
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
				test.tighten(data)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p.refuseRefresh(t)
			if epoch, err := f.repository.DocumentBodySocketEpoch(t.Context(), workspace); err != nil || epoch == access.epoch {
				t.Fatalf("expected a new policy epoch, err=%v", err)
			}
			// The append also checks session duration. Check the socket's
			// decision independently before sending the next frame.
			if valid, err := client.checkCredential(client.lifetime); err != nil || valid {
				t.Errorf("credential after policy change: valid=%t err=%v", valid, err)
			}
			_, update := encodeBodyTestState(t, "Next edit")
			writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, "collab_"+doc.ID, update))
			expectDocumentRevoked(t, socket, doc.ID)
			p.assertBehind(t)
			if updates, err := f.repository.DocumentCollaborationUpdates(t.Context(), workspace, doc.ID); err != nil || len(updates) != 0 {
				t.Fatalf("saved %d updates, err=%v", len(updates), err)
			}
			head := store.DocumentBodyDeltaHead{Workspace: workspace, RecordID: doc.ID, CollaborationID: doc.ID}
			if receipts, err := f.repository.DocumentBodyDeltaReceipts(t.Context(), head); err != nil || len(receipts) != 0 {
				t.Fatalf("saved %d receipts, err=%v", len(receipts), err)
			}
		})
	}
}

func TestDocumentBodySocketJoinPolicyChange(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	workspace := f.data.Workspace.URLKey
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "Joining editor"}, workspace, http.StatusCreated)
	s := &server{store: f.repository, realtime: newRealtimeHub()}
	client := s.realtime.addSocket(workspace, "joining-editor", func() {})
	if client == nil {
		t.Fatal("socket admission failed")
	}
	t.Cleanup(func() { s.realtime.removeSocket(client) })
	client.userID = f.data.Viewer.ID
	ctx := context.WithValue(t.Context(), authUserContextKey{}, f.data.Viewer)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/realtime/socket?workspace="+workspace, nil)
	for _, cookie := range f.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	client.checkCredential = func(ctx context.Context) (bool, error) {
		valid, err := s.socketCredentialValid(req.WithContext(ctx))
		if err != nil || !valid {
			t.Fatalf("initial credential: valid=%t err=%v", valid, err)
		}
		// Commit between the credential decision and the document read.
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.RequireTwoFactor = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return true, nil
	}
	command, err := json.Marshal(map[string]any{"type": "document.join", "documentId": doc.ID, "bodyDeltas": true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.handleCollaborationCommand(req, client, command); !errors.Is(err, store.ErrResourceAccessChanged) || s.realtime.joinedDocument(client, doc.ID) {
		t.Fatalf("expected a fresh join after the policy change, got %v", err)
	}
}

func TestDocumentBodySocketRetriesStaleDenial(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) { testDocumentBodySocketRetriesStaleDenial(t, repo) })
	}
}

func testDocumentBodySocketRetriesStaleDenial(t *testing.T, repo *store.SQLiteStore) {
	t.Helper()
	f := resourceAccessScaleFixture(t, repo)
	service := &server{store: repo, realtime: newRealtimeHub()}
	workspace := f.data.Workspace.URLKey
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Open document"}, workspace, http.StatusCreated)
	other := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Unrelated document"}, workspace, http.StatusCreated)
	before, err := repo.DocumentBodySocketEpoch(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	client := service.realtime.addSocket(workspace, "stale-policy-client", func() {})
	t.Cleanup(func() { service.realtime.removeSocket(client) })
	client.documents[doc.ID] = struct{}{}
	client.documentAccess[doc.ID] = &documentSocketAccess{documentID: doc.ID, canEdit: true,
		body: documentBodySocketAccess{recordID: doc.ID, registered: true}}
	checks := 0
	client.checkDocument = func(context.Context, string) (string, bool, error) {
		checks++
		if checks == 1 {
			// A concurrent ACL change invalidates the role read without
			// changing this editor's access to the open document.
			authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+other.ID+"/permissions", map[string]any{
				"permissions": []map[string]string{{"subjectType": "workspace", "role": "viewer"}},
			}, workspace, http.StatusOK)
			if current, err := repo.DocumentBodySocketEpoch(t.Context(), workspace); err != nil || current == before {
				t.Fatalf("ACL change did not invalidate the role read: %q -> %q, %v", before, current, err)
			}
			return "", false, store.ErrAuthForbidden
		}
		return "editor", false, nil
	}
	access, err := service.documentBodyAccess(t.Context(), client, doc.ID)
	if err != nil || !access.canEdit || checks != 2 || !service.realtime.joinedDocument(client, doc.ID) || len(client.send) != 0 {
		t.Fatalf("stale authorization permanently changed access: %+v, checks=%d, err=%v", access, checks, err)
	}
	client.documentAccess[doc.ID].checkedAt = time.Time{}
	client.checkDocument = func(context.Context, string) (string, bool, error) { return "", false, store.ErrAuthForbidden }
	if _, err := service.documentBodyAccess(t.Context(), client, doc.ID); !errors.Is(err, store.ErrAuthForbidden) || service.realtime.joinedDocument(client, doc.ID) {
		t.Fatalf("confirmed authorization denial did not remove the editor: %v", err)
	}
	message := <-client.send
	defer message.release(client)
	if !strings.Contains(string(message.data), `"type":"document.revoked"`) {
		t.Fatalf("expected revocation notice, got %s", message.data)
	}
}

func TestDocumentBodyPatchMergesLiveGenerationBySlug(t *testing.T) {
	repo, handler := newDocumentLifecycleServer(t)
	service := &server{store: repo, authDisabled: true, realtime: newRealtimeHub()}
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	const workspace = "test-workspace"
	state, _ := encodeBodyTestState(t, "Original body")
	doc := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{
		"title": "Shared notes", "content": "Original body", "contentState": state,
	}, http.StatusCreated)
	socket := dialAuthenticatedCollaborationSocket(t, httpServer.Client(), httpServer.URL, "live-editor")
	t.Cleanup(func() { _ = socket.CloseNow() })
	joinBodyDeltas(t, socket, doc.ID, "")
	_, concurrent := encodeBodyTestState(t, "Offline addition")
	writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, "collab_concurrent", concurrent))
	assertUpdateFrame(t, socket, doc.ID, "collab_concurrent", concurrent)
	patched := requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+doc.SlugID, map[string]any{"content": "New body"}, http.StatusOK)
	if firstNonEmpty(patched.CollaborationID, patched.ID) != doc.ID || patched.Content != "New body" {
		t.Fatalf("PATCH replaced the active generation: %+v", patched)
	}
	head := store.DocumentBodyDeltaHead{Workspace: workspace, RecordID: doc.ID, CollaborationID: doc.ID}
	if err := service.foldDocumentBody(t.Context(), head, nil); err != nil {
		t.Fatal(err)
	}
	saved := requestJSON[domain.Document](t, handler, http.MethodGet, "/api/documents/"+doc.ID, nil, http.StatusOK)
	if !strings.Contains(saved.Content, "New body") || strings.Count(saved.Content, "Offline addition") != 1 || strings.Contains(saved.Content, "Original") {
		t.Fatalf("merged body = %q", saved.Content)
	}
	renamed := requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+doc.ID, map[string]any{"title": "Renamed notes"}, http.StatusOK)
	if renamed.SlugID == doc.SlugID {
		t.Fatal("document did not receive a new slug")
	}
	for _, edit := range []struct{ ref, content string }{{doc.SlugID, "Former slug edit"}, {doc.ID, "Canonical edit"}} {
		patched := requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+edit.ref, map[string]any{"content": edit.content}, http.StatusOK)
		if firstNonEmpty(patched.CollaborationID, patched.ID) != doc.ID || patched.Content != edit.content {
			t.Fatalf("PATCH by %q replaced the active generation: %q (%q)", edit.ref, patched.Content, patched.CollaborationID)
		}
	}
}

func TestDocumentBodyFoldAfterCheckpoint(t *testing.T) {

	f := newCheckpointHTTPFixture(t)
	doc := f.grant(t, f.create(t, "Checkpoint and body deltas"), "editor")
	f.patch(t, f.owner, doc, f.first, http.StatusAccepted)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	address := strings.Replace(f.address, "http://", "ws://", 1) + "/api/realtime/socket?workspace=" + url.QueryEscape(f.db.key) + "&clientId=mixed-checkpoint-editor"
	socket, _, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPClient: f.viewer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.CloseNow() })
	joinBodyDeltas(t, socket, doc.ID, "")
	update, err := base64.StdEncoding.DecodeString(f.second.StateUpdate)
	if err != nil {
		t.Fatal(err)
	}
	const updateID = "collab_after_checkpoint"
	writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, updateID, update))
	assertUpdateFrame(t, socket, doc.ID, updateID, update)
	service := &server{store: f.db.repo, realtime: newRealtimeHub()}
	head := store.DocumentBodyDeltaHead{Workspace: f.db.key, RecordID: doc.ID, CollaborationID: doc.ID}
	if err := service.foldDocumentBody(t.Context(), head, nil); err != nil {
		t.Fatal(err)
	}
	saved := authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(doc.ID), nil, f.db.key, http.StatusOK)
	if want := checkpointHTTPBase + " first second"; saved.Content != want {
		t.Fatalf("folded content = %q, want %q", saved.Content, want)
	}
	editor := f.db.users[1]
	if saved.UpdatedBy == nil || saved.UpdatedBy.ID != editor.ID || saved.UpdatedBy.Name != editor.Name || saved.UpdatedBy.ID == saved.Creator.ID {
		t.Fatalf("last editor = %+v, want %s (%s)", saved.UpdatedBy, editor.Name, editor.ID)
	}

	_, later := encodeBodyTestState(t, "Added before rename")
	const laterID = "collab_before_rename"
	writeSocket(t, socket, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, doc.ID, laterID, later))
	assertUpdateFrame(t, socket, doc.ID, laterID, later)
	renamed := authRequest[domain.Document](t, f.owner, http.MethodPatch, f.path(doc.ID), map[string]string{"title": "New title"}, f.db.key, http.StatusOK)
	if err := service.foldDocumentBody(t.Context(), head, nil); err != nil {
		t.Fatal(err)
	}
	saved = authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(doc.ID), nil, f.db.key, http.StatusOK)
	if !strings.Contains(saved.Content, "Added before rename") || !saved.UpdatedAt.Equal(renamed.UpdatedAt) || saved.UpdatedBy == nil || saved.UpdatedBy.ID != doc.Creator.ID {
		t.Fatalf("fold after rename: body %q, last edit %s by %+v", saved.Content, saved.UpdatedAt, saved.UpdatedBy)
	}
}

func TestDocumentBodyFoldWaitsForDurableDependencies(t *testing.T) {
	repo, handler := newDocumentLifecycleServer(t)
	service := &server{store: repo, authDisabled: true, realtime: newRealtimeHub()}
	ctx := t.Context()
	const workspace = "test-workspace"
	document := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Out of order"}, http.StatusCreated)
	crdt := ygo.NewDoc()
	text := checkpointTestParagraph(crdt)
	tx := crdt.WriteTxn()
	err := text.Insert(tx, 0, "First")
	tx.Commit()
	if err != nil {
		t.Fatal(err)
	}
	first, vector := ygo.EncodeStateAsUpdate(crdt), ygo.EncodeStateVector(crdt)
	tx = crdt.WriteTxn()
	err = text.Insert(tx, 5, " second")
	tx.Commit()
	if err != nil {
		t.Fatal(err)
	}
	second, err := ygo.EncodeDiff(crdt, vector)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.RegisterDocumentBodyGeneration(ctx, workspace, document.ID, document.ID, nil); err != nil {
		t.Fatal(err)
	}
	epoch, err := repo.DocumentBodySocketEpoch(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().UTC()
	appendDelta := func(index int, update []byte) {
		t.Helper()
		appended, err := repo.AppendDocumentBodyDelta(ctx, workspace, document.ID, document.Creator.ID, epoch, store.DocumentCollaborationUpdate{
			ID: fmt.Sprintf("collab_dependency_%d", index), DocumentID: document.ID, Data: update, CreatedAt: created.Add(time.Duration(index) * time.Nanosecond),
		})
		if err != nil || !appended {
			t.Fatalf("append delta %d: %v", index, err)
		}
	}
	appendDelta(0, second)
	head := store.DocumentBodyDeltaHead{Workspace: workspace, RecordID: document.ID, CollaborationID: document.ID}
	if err := service.foldDocumentBody(ctx, head, nil); err != nil {
		t.Fatal(err)
	}
	if receipts, err := repo.DocumentBodyDeltaReceipts(ctx, head); err != nil || len(receipts) != 1 {
		t.Fatalf("pending delta must survive a fold without its base: %d (%v)", len(receipts), err)
	}
	for index := 1; index < documentBodyFoldBatch; index++ {
		appendDelta(index, []byte{0, 0})
	}
	appendDelta(documentBodyFoldBatch, first)
	if err := service.foldDocumentBody(ctx, head, nil); err != nil {
		t.Fatal(err)
	}
	saved := requestJSON[domain.Document](t, handler, http.MethodGet, "/api/documents/"+document.ID, nil, http.StatusOK)
	if saved.Content != "First second" {
		t.Fatalf("folded out-of-order edits: %q", saved.Content)
	}
	if receipts, err := repo.DocumentBodyDeltaReceipts(ctx, head); err != nil || len(receipts) != 0 {
		t.Fatalf("completed fold left %d pending receipts (%v)", len(receipts), err)
	}
}
