package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"

	"github.com/Deln0r/ygo"
	"github.com/coder/websocket"
)

const attachmentTestWorkspace = "test-workspace"
const presentationMediaType = "application/vnd.openxmlformats-officedocument.presentationml.presentation"

type agentDocumentAttachmentFixture struct {
	*server
	url                   string
	model                 *fakeLoopProvider
	owner, editor, reader documentTestMember
}

func newAgentDocumentAttachmentFixture(t *testing.T) agentDocumentAttachmentFixture {
	t.Helper()
	repo := scaleRepository(t)
	model := &fakeLoopProvider{}
	upstream := httptest.NewServer(http.HandlerFunc(model.serve))
	t.Cleanup(upstream.Close)
	s := &server{store: repo, uploadPath: t.TempDir(), agentClient: upstream.Client(), agent: appconfig.AgentConfig{
		Enabled: true, ToolsEnabled: true, WriteTools: true, Protocol: "openai-responses", BaseURL: upstream.URL, Model: "flow-test", MaxOutputTokens: 256,
	}}
	host := httptest.NewServer(newTestHandler(t, s))
	t.Cleanup(host.Close)
	owner := authClient(t)
	session := authRequest[domain.AuthSession](t, owner, http.MethodPost, host.URL+"/api/auth/login", map[string]string{
		"email": "admin@example.test", "password": "test-password",
	}, "", http.StatusOK)
	member := func(name string) documentTestMember {
		client, user := verifiedAuthClient(t, host.URL, name, name+"-"+newCollaborationID()+"@example.test")
		invitation := authRequest[[]domain.Invitation](t, owner, http.MethodPost, host.URL+"/api/workspaces/"+attachmentTestWorkspace+"/invitations", map[string]any{
			"emails": []string{user.Email}, "role": "member",
		}, "", http.StatusCreated)
		authRequest[domain.WorkspaceMembership](t, client, http.MethodPost, host.URL+"/api/invitations/accept", map[string]string{"token": invitation[0].Token}, "", http.StatusOK)
		return documentTestMember{client: client, user: user}
	}
	return agentDocumentAttachmentFixture{s, host.URL, model, documentTestMember{client: owner, user: session.User}, member("Editor"), member("Reader")}
}

func (f agentDocumentAttachmentFixture) document(t *testing.T, content string) domain.Document {
	t.Helper()
	doc := authRequest[domain.Document](t, f.owner.client, http.MethodPost, f.url+"/api/documents", map[string]string{
		"title": "Briefing", "content": content,
	}, attachmentTestWorkspace, http.StatusCreated)
	authRequest[[]domain.DocumentPermission](t, f.owner.client, http.MethodPut, f.url+"/api/documents/"+doc.ID+"/permissions", map[string]any{"permissions": []map[string]string{
		{"subjectType": "user", "subjectId": f.editor.user.ID, "role": "editor"},
		{"subjectType": "user", "subjectId": f.reader.user.ID, "role": "viewer"},
	}}, attachmentTestWorkspace, http.StatusOK)
	return doc
}

func (f agentDocumentAttachmentFixture) chat(t *testing.T, client *http.Client, message string, replies ...string) domain.AgentSession {
	t.Helper()
	f.model.mu.Lock()
	f.model.replies = replies
	f.model.mu.Unlock()
	return authRequest[domain.AgentSession](t, client, http.MethodPost, f.url+"/api/agent/sessions", map[string]string{
		"message": message, "location": "page",
	}, attachmentTestWorkspace, http.StatusCreated)
}

func (f agentDocumentAttachmentFixture) call(t *testing.T, client *http.Client, message, file, doc, position string) (domain.AgentSession, domain.AgentToolCall) {
	t.Helper()
	args := map[string]string{"file": file, "document": doc}
	if position != "" {
		args["insert"] = position
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	f.model.mu.Lock()
	turn := len(f.model.tools)
	f.model.mu.Unlock()
	session := f.chat(t, client, message, "tool:"+attachSessionFileTool+" "+string(raw), "Done.")
	f.model.mu.Lock()
	offered := len(f.model.tools) > turn && slices.Contains(f.model.tools[turn], attachSessionFileTool)
	f.model.mu.Unlock()
	calls := toolCalls(session)
	if !offered || len(calls) != 1 || calls[0].Name != attachSessionFileTool {
		t.Fatalf("tool advertised=%t, calls=%+v", offered, calls)
	}
	return session, calls[0]
}

func uploadPresentation(t *testing.T, client *http.Client, base string, file []byte) domain.AgentMessageAttachment {
	t.Helper()
	status, raw := postProjectCommentMedia(t, client, base+"/api/agent/uploads", "brief.pptx", presentationMediaType, string(file))
	var uploaded domain.AgentMessageAttachment
	if err := json.Unmarshal(raw, &uploaded); status != http.StatusCreated || err != nil || uploaded.URL == "" {
		t.Fatalf("upload status=%d: %s (%v)", status, raw, err)
	}
	return uploaded
}

func TestAgentDocumentAttachment(t *testing.T) {
	f := newAgentDocumentAttachmentFixture(t)
	presentation := testZip(t,
		"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/><Override PartName="/ppt/slides/slide1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/></Types>`,
		"_rels/.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="ppt/presentation.xml"/></Relationships>`,
		"ppt/presentation.xml", `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst><p:sldSz cx="9144000" cy="6858000"/><p:notesSz cx="6858000" cy="9144000"/></p:presentation>`,
		"ppt/_rels/presentation.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/></Relationships>`,
		"ppt/slides/slide1.xml", `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld name="Synthetic briefing"><p:spTree><p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr/></p:spTree></p:cSld></p:sld>`,
	)
	t.Run("LiveCardAndIndependentDownload", func(t *testing.T) {
		doc := f.document(t, "Existing text")
		file := uploadPresentation(t, f.owner.client, f.url, presentation)
		generation := firstNonEmpty(doc.CollaborationID, doc.ID)
		seed, raw := encodeBodyTestState(t, doc.Content)
		editor := dialAuthenticatedCollaborationSocket(t, f.editor.client, f.url, "file-card-editor")
		defer editor.CloseNow()
		if sync := joinBodyDeltas(t, editor, generation, seed); sync.ReadOnly {
			t.Fatal("concurrent editor is read-only")
		}
		crdt := ygo.NewDoc()
		if err := ygo.ApplyUpdate(crdt, raw); err != nil {
			t.Fatal(err)
		}
		root := ygo.NewXmlFragment(crdt, "prosemirror")
		vector := ygo.EncodeStateVector(crdt)
		txn := crdt.WriteTxn()
		paragraph := root.InsertXmlElement(txn, 1, "paragraph").InsertXmlText(txn, 0)
		err := paragraph.Insert(txn, 0, "A concurrent edit")
		txn.Commit()
		if err != nil {
			t.Fatal(err)
		}
		pending, err := ygo.EncodeDiff(crdt, vector)
		if err != nil {
			t.Fatal(err)
		}
		const editorUpdate = "collab_concurrent_edit"
		writeSocket(t, editor, websocket.MessageBinary, encodeCollaborationFrame(collaborationUpdateFrame, generation, editorUpdate, pending))
		assertUpdateFrame(t, editor, generation, editorUpdate, pending)

		session, call := f.call(t, f.owner.client, fileCard(file)+"\n\nAttach this file and append its card.", file.URL, doc.SlugID, "append")
		f.model.mu.Lock()
		prompt := strings.Join(f.model.inputs, "\n")
		f.model.mu.Unlock()
		if !strings.Contains(prompt, file.URL) || strings.Contains(prompt, base64.StdEncoding.EncodeToString(presentation)) {
			t.Fatal("the model should receive the file ID without the file bytes")
		}
		var result struct {
			domain.Attachment
			Inserted bool `json:"inserted"`
		}
		if err := json.Unmarshal(call.Result, &result); call.Status != "completed" || err != nil || !result.Inserted {
			t.Fatalf("tool status=%s, result=%s (%v)", call.Status, call.Result, err)
		}
		if result.URL == file.URL || result.Title != "brief.pptx" || result.ContentType != presentationMediaType || result.Size != int64(len(presentation)) {
			t.Fatalf("document attachment=%+v", result.Attachment)
		}
		messageType, frame := readSocketMessage(t, editor)
		kind, id, _, delta, err := decodeCollaborationFrame(frame)
		if err != nil || kind != collaborationUpdateFrame || id != generation || messageType != websocket.MessageBinary {
			t.Fatalf("expected a live file-card update for %s, got kind=%d id=%q type=%v (%v)", generation, kind, id, messageType, err)
		}
		if err := ygo.ApplyUpdate(crdt, delta); err != nil {
			t.Fatal(err)
		}
		if root.Length() != 3 || !strings.Contains(root.ToString(), "A concurrent edit</paragraph><file") {
			t.Fatalf("expected the file card after both paragraphs, got %s", root.ToString())
		}

		if err := f.foldDueDocumentBodies(t.Context(), time.Now().Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		saved := authRequest[domain.Document](t, f.reader.client, http.MethodGet, f.url+"/api/documents/"+doc.ID, nil, attachmentTestWorkspace, http.StatusOK)
		cards := documentNodes(saved.ContentData, "file")
		if len(cards) != 1 || len(saved.Attachments) != 1 || saved.Attachments[0].URL != result.URL {
			t.Fatalf("attachments=%+v, cards=%+v", saved.Attachments, cards)
		}
		attrs := documentNode(cards[0]["attrs"])
		if attrs["src"] != result.URL || attrs["title"] != result.Title || attrs["contentType"] != presentationMediaType || documentAttribute(attrs, "size") != strconv.Itoa(len(presentation)) {
			t.Fatalf("card attributes=%+v", attrs)
		}
		authRequest[any](t, f.owner.client, http.MethodDelete, f.url+"/api/agent/sessions/"+session.ID, nil, attachmentTestWorkspace, http.StatusNoContent)
		if purged, err := f.purgeDeletedAgentSessions(t.Context(), attachmentTestWorkspace, time.Now().Add(time.Second)); purged != 1 || err != nil {
			t.Fatalf("purged %d conversations: %v", purged, err)
		}
		authStatus(t, f.owner.client, http.MethodGet, f.url+file.URL, http.StatusNotFound)
		response, err := f.reader.client.Get(f.url + result.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		download, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK || !bytes.Equal(download, presentation) {
			t.Fatalf("download status=%d, length=%d want %d, err=%v", response.StatusCode, len(download), len(presentation), err)
		}
		authStatus(t, http.DefaultClient, http.MethodGet, f.url+result.URL, http.StatusUnauthorized)
		t.Logf("tool advertised=true, status=%s, attachments=%d, live and persisted cards=%d, download=%d identical bytes", call.Status, len(saved.Attachments), len(cards), len(download))
	})
	t.Run("PrependAndAttachOnly", func(t *testing.T) {
		const body = "    an indented code block\n"
		doc := f.document(t, body)
		file := uploadPresentation(t, f.editor.client, f.url, presentation)
		message := fileCard(file) + "\n\nAttach this file."
		_, noCard := f.call(t, f.editor.client, message, file.URL, doc.ID, "")
		saved := authRequest[domain.Document](t, f.owner.client, http.MethodGet, f.url+"/api/documents/"+doc.ID, nil, attachmentTestWorkspace, http.StatusOK)
		if noCard.Status != "completed" || len(saved.Attachments) != 1 || saved.Content != doc.Content {
			t.Fatalf("attach only status=%s, attachments=%d, content=%q (was %q)", noCard.Status, len(saved.Attachments), saved.Content, doc.Content)
		}
		_, prepended := f.call(t, f.editor.client, message, file.URL, doc.ID, "prepend")
		saved = authRequest[domain.Document](t, f.owner.client, http.MethodGet, f.url+"/api/documents/"+doc.ID, nil, attachmentTestWorkspace, http.StatusOK)
		if prepended.Status != "completed" || !strings.HasPrefix(saved.Content, "::file[brief.pptx]") || !strings.HasSuffix(saved.Content, "\n\n"+doc.Content) {
			t.Fatalf("prepend status=%s, content=%q, previous=%q", prepended.Status, saved.Content, doc.Content)
		}
	})
	t.Run("Refusals", func(t *testing.T) {
		before := countAgentDocumentAssets(t, f.uploadPath)
		doc := f.document(t, "Original body")
		file := uploadPresentation(t, f.owner.client, f.url, presentation)
		readerFile := uploadPresentation(t, f.reader.client, f.url, presentation)
		f.chat(t, f.owner.client, fileCard(file)+"\n\nKeep this in this conversation.", "Kept.")
		f.chat(t, f.reader.client, fileCard(readerFile)+"\n\nKeep this in this conversation.", "Kept.")
		for _, tc := range []struct {
			name                string
			client              *http.Client
			message, file, want string
		}{
			{"NoEditAccess", f.reader.client, fileCard(readerFile) + "\n\nAttach this file.", readerFile.URL, "edit"},
			{"OtherConversation", f.owner.client, "Attach that file from my other conversation.", file.URL, "upload the file to this conversation first"},
			{"OtherUser", f.owner.client, fileCard(readerFile) + "\n\nAttach this file.", readerFile.URL, "upload the file to this conversation first"},
			{"LocalFile", f.owner.client, "Attach the file from my Downloads folder.", "~/Downloads/brief.pptx", "upload the file to this conversation first"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, call := f.call(t, tc.client, tc.message, tc.file, doc.ID, "append")
				if call.Status != "error" || !strings.Contains(call.Error, tc.want) {
					t.Fatalf("tool status=%s, expected refusal containing %q, got %q", call.Status, tc.want, call.Error)
				}
			})
		}
		t.Run("ActualSize", func(t *testing.T) {
			withUploadLimit(t, 100)
			file := file
			file.Size = 1 // The tool must use the stored size rather than the size declared by the composer.
			_, call := f.call(t, f.owner.client, fileCard(file)+"\n\nAttach this file.", file.URL, doc.ID, "append")
			if call.Status != "error" || !strings.Contains(call.Error, uploadLimitText(100)+" or smaller") {
				t.Fatalf("size limit status=%s, error=%q", call.Status, call.Error)
			}
		})
		t.Run("FileType", func(t *testing.T) {
			setPolicy := func(restrict bool) {
				t.Helper()
				err := f.store.MutateWorkspace(workspaceFixtureContext(t.Context()), attachmentTestWorkspace, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RestrictFileUploads = restrict
					data.WorkspaceSettings.AllowedFileExtensions = []string{"txt"}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			setPolicy(true)
			defer setPolicy(false)
			file := file
			file.Name, file.ContentType = "looks-like-text.txt", "text/plain"
			_, call := f.call(t, f.owner.client, fileCard(file)+"\n\nAttach this file.", file.URL, doc.ID, "append")
			if call.Status != "error" || !strings.Contains(call.Error, "file type is not permitted") {
				t.Fatalf("file type status=%s, error=%q", call.Status, call.Error)
			}
		})
		t.Run("PrivateTeamOutsider", func(t *testing.T) {
			team := authRequest[domain.Team](t, f.owner.client, http.MethodPost, f.url+"/api/workspaces/"+attachmentTestWorkspace+"/teams", map[string]any{
				"name": "Private documents", "key": "VAULT", "private": true,
			}, attachmentTestWorkspace, http.StatusCreated)
			private := authRequest[domain.Document](t, f.owner.client, http.MethodPost, f.url+"/api/documents", map[string]any{
				"title": "Private briefing", "content": "Private body", "teamIds": []string{team.ID},
			}, attachmentTestWorkspace, http.StatusCreated)
			_, call := f.call(t, f.reader.client, fileCard(readerFile)+"\n\nAttach this file.", readerFile.URL, private.ID, "append")
			if call.Status != "error" || call.Error != "This resource is outside your teams" {
				t.Fatalf("private team status=%s, error=%q", call.Status, call.Error)
			}
			saved := authRequest[domain.Document](t, f.owner.client, http.MethodGet, f.url+"/api/documents/"+private.ID, nil, attachmentTestWorkspace, http.StatusOK)
			if len(saved.Attachments) != 0 || saved.Content != private.Content {
				t.Fatalf("refused call wrote attachments=%+v or body=%q", saved.Attachments, saved.Content)
			}
		})
		t.Run("RevokedSession", func(t *testing.T) {
			editorFile := uploadPresentation(t, f.editor.client, f.url, presentation)
			origin, err := url.Parse(f.url)
			if err != nil {
				t.Fatal(err)
			}
			cookies := f.editor.client.Jar.Cookies(origin)
			session := slices.IndexFunc(cookies, func(cookie *http.Cookie) bool { return cookie.Name == sessionCookieName })
			if session < 0 {
				t.Fatal("editor has no session cookie")
			}
			f.model.mu.Lock()
			turn := len(f.model.inputs)
			f.model.wait = func(n int) {
				if n == turn {
					if err := f.store.Logout(t.Context(), cookies[session].Value); err != nil {
						t.Error(err)
					}
				}
			}
			f.model.mu.Unlock()
			_, call := f.call(t, f.editor.client, fileCard(editorFile)+"\n\nAttach this file.", editorFile.URL, doc.ID, "append")
			if call.Status != "error" || call.Error != "This resource is outside your teams" {
				t.Fatalf("revoked session status=%s, error=%q", call.Status, call.Error)
			}
		})
		saved := authRequest[domain.Document](t, f.owner.client, http.MethodGet, f.url+"/api/documents/"+doc.ID, nil, attachmentTestWorkspace, http.StatusOK)
		if len(saved.Attachments) != 0 || saved.Content != doc.Content {
			t.Fatalf("refused calls wrote attachments=%+v or body=%q", saved.Attachments, saved.Content)
		}
		if copies := countAgentDocumentAssets(t, f.uploadPath); copies != before {
			t.Fatalf("refused calls wrote %d storage objects", copies-before)
		}
		t.Logf("refused attachments=%d, storage copies=0", len(saved.Attachments))
	})
}

func countAgentDocumentAssets(t *testing.T, path string) int {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "asset_") {
			count++
		}
	}
	return count
}

func TestAgentDocumentAttachmentChatRunTool(t *testing.T) {
	f := newWorkerChatFixture(t)
	file := uploadPresentation(t, f.api.Client(), f.api.URL, testZip(t, "ppt/slides/slide1.xml", "<slide>Worker</slide>"))
	doc := requestJSON[domain.Document](t, f.handler, http.MethodPost, "/api/documents", map[string]string{"title": "Worker attachment"}, http.StatusCreated)
	raw, err := json.Marshal(map[string]string{"message": fileCard(file) + "\n\nAttach this file to the document.", "location": "page"})
	if err != nil {
		t.Fatal(err)
	}
	events := f.stream("/api/agent/sessions/stream", string(raw))
	nextEvent(t, events, "session.started")
	run := f.mustClaim(t)
	token := f.token(t, run)
	listed := listedRunTools(t, f.handler, token)[attachSessionFileTool] != nil
	if !listed {
		t.Fatal("chat run did not list the attachment tool")
	}
	result := callRunTool(t, f.handler, token, attachSessionFileTool, map[string]any{"document": doc.ID, "file": file.URL, "insert": "append"}, nil)
	receipt, _ := result["structuredContent"].(map[string]any)
	if result["isError"] == true || receipt["inserted"] != true {
		t.Fatalf("unexpected MCP tool result %v", result)
	}
	f.post(t, run, map[string]any{"seq": 1, "type": "response", "body": "Finished."})
	f.complete(t, run, "done")
	drain(t, events)
	t.Logf("chat-run MCP tool advertised=%t, inserted=%v", listed, receipt["inserted"])
}

func TestAgentDocumentAttachmentHiddenFromRegularMCP(t *testing.T) {
	f := newMCPContractFixture(t)
	_, response := f.raw(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	for _, raw := range response["result"].(map[string]any)["tools"].([]any) {
		if raw.(map[string]any)["name"] == attachSessionFileTool {
			t.Fatal("regular MCP credentials should not list a session-scoped tool")
		}
	}
	rejected := f.call(t, attachSessionFileTool, map[string]any{"file": "/uploads/agent_upload_reference", "document": "doc"})
	if failure, ok := rejected["error"].(map[string]any); !ok || failure["message"] != "Unknown tool" {
		t.Fatalf("regular MCP call should be refused, got %v", rejected)
	}
}
