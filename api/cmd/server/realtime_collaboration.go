package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/boundedcrdt"
	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	"github.com/coder/websocket"
)

const (
	collaborationUpdateFrame    byte = 1
	collaborationAwarenessFrame byte = 2
	maxCollaborationFrameSize        = 2 << 20
)

var errInvalidCollaborationFrame = errors.New("invalid collaboration frame")

type realtimeSocketMessage struct {
	binary        bool
	data          []byte
	documentID    string
	shared        *sharedSocketPayload
	reserved      int64
	sent          chan error
	bodyAckSocket uint64
	bodyReceived  time.Time
}

type realtimeSocketClient struct {
	lifetime       context.Context
	id             uint64
	clientID       string
	workspace      string
	userID         string
	documents      map[string]struct{}
	issueDocuments map[string]string
	// issueAccess caches each joined issue description's last access check
	// (see collaboration_access.go).
	issueAccess map[string]*issueSocketAccess
	// checkIssue re-reads whether the socket user may open an issue (and
	// edit its description); checkCredential whether its session or API key
	// is still valid.
	checkIssue      func(ctx context.Context, issueID string) (issue domain.Issue, visible, canEdit bool, err error)
	checkCredential func(context.Context) (bool, error)
	closeForRetry   func()
	// credentialRevoked: the session or key was revoked; it joins nothing.
	credentialRevoked bool
	// documentAccess caches what this socket may do on each joined
	// standalone document; it is re-checked on updates once stale.
	documentAccess map[string]*documentSocketAccess
	// checkDocument re-reads the socket user's role on a standalone
	// document (by collaboration id) when its access changes.
	checkBodyRole   func(context.Context, string, string) (string, bool, error)
	checkDocument   func(ctx context.Context, collaborationID string) (role string, conflict bool, err error)
	checkBodyAccess func(context.Context, string) (documentBodySocketAccess, error)
	send            chan realtimeSocketMessage
	queuedBytes     atomic.Int64
	cancel          context.CancelFunc
	queueMu         sync.Mutex
	queueClosed     bool
	budget          *realtimeBudget
	baseBytes       int64
}

const maxSocketQueueBytes = 8 << 20

func (client *realtimeSocketClient) enqueue(message realtimeSocketMessage, copyData bool) bool {
	client.queueMu.Lock()
	defer client.queueMu.Unlock()
	if client.queueClosed {
		return false
	}
	size := int64(len(message.data))
	if client.queuedBytes.Add(size) > maxSocketQueueBytes {
		client.queuedBytes.Add(-size)
		client.cancel()
		return false
	}
	message.reserved = int64(cap(message.data)) + 128
	if copyData {
		message.reserved = (size+8191)&^8191 + 128
	}
	if message.shared != nil {
		message.reserved = 128
	}
	if !client.budget.acquire(message.reserved) {
		client.queuedBytes.Add(-size)
		client.cancel()
		return false
	}
	if message.shared != nil {
		message.shared.refs.Add(1)
	}
	if copyData {
		message.data = slices.Clone(message.data)
	}
	select {
	case client.send <- message:
		return true
	default:
		message.release(client)
		client.cancel()
		return false
	}
}

type collaborationEventPayload struct {
	DocumentID string `json:"documentId"`
	RecordID   string `json:"recordId,omitempty"`
	ClientID   string `json:"clientId"`
	UpdateID   string `json:"updateId,omitempty"`
	Data       string `json:"data"`
}

type collaborationSyncUpdate struct {
	ID   string `json:"id"`
	Data string `json:"data"`
}

type collaborationSyncMessage struct {
	Type         string                    `json:"type"`
	DocumentID   string                    `json:"documentId"`
	ContentState string                    `json:"contentState,omitempty"`
	Updates      []collaborationSyncUpdate `json:"updates"`
	More         bool                      `json:"more,omitempty"`
	ReusedBase   bool                      `json:"reusedBase,omitempty"`
	Checkpoints  bool                      `json:"checkpoints,omitempty"`
	BodyDeltas   bool                      `json:"bodyDeltas,omitempty"`
	// ReadOnly tells viewers and commenters the server rejects their edits.
	ReadOnly bool `json:"readOnly,omitempty"`
}

// documentSocketAccess is a joined document's cached authorization.
type documentSocketAccess struct {
	documentID  string
	refreshBase bool
	canEdit     bool
	checkedAt   time.Time
	ownedBytes  int64
	body        documentBodySocketAccess
}

// documentAccessTTL bounds how long a socket keeps editing a document after
// its access changed without an explicit invalidation (e.g. a team change).
const documentAccessTTL = 5 * time.Second

func (h *realtimeHub) addSocket(workspace, clientID string, cancel context.CancelFunc) *realtimeSocketClient {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	const baseBytes = 12 << 10
	if !h.budget.acquire(baseBytes) {
		cancel()
		return nil
	}
	client := &realtimeSocketClient{id: h.nextID, clientID: clientID, workspace: workspace, documents: map[string]struct{}{}, issueDocuments: map[string]string{}, issueAccess: map[string]*issueSocketAccess{}, documentAccess: map[string]*documentSocketAccess{}, send: make(chan realtimeSocketMessage, 64), cancel: cancel, budget: h.budget, baseBytes: baseBytes}
	if h.sockets[workspace] == nil {
		h.sockets[workspace] = map[uint64]*realtimeSocketClient{}
	}
	h.sockets[workspace][client.id] = client
	return client
}

func (h *realtimeHub) removeSocket(client *realtimeSocketClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.editorRefresh, client.id)
	delete(h.sockets[client.workspace], client.id)
	if len(h.sockets[client.workspace]) == 0 {
		delete(h.sockets, client.workspace)
	}
	for id, access := range client.documentAccess {
		if access.ownedBytes != 0 {
			client.releaseDocumentHeader(id)
			delete(client.documentAccess, id)
			delete(client.documents, id)
		}
	}
	client.queueMu.Lock()
	client.queueClosed = true
drain:
	for {
		select {
		case message := <-client.send:
			message.release(client)
		default:
			break drain
		}
	}
	client.budget.release(client.baseBytes)
	client.baseBytes = 0
	client.queueMu.Unlock()
}

func (h *realtimeHub) joinDocument(client *realtimeSocketClient, documentID string) {
	h.mu.Lock()
	client.documents[documentID] = struct{}{}
	h.mu.Unlock()
}

func (h *realtimeHub) joinedDocument(client *realtimeSocketClient, documentID string) bool {
	h.mu.Lock()
	_, joined := client.documents[documentID]
	h.mu.Unlock()
	return joined
}

// invalidateDocumentAccess makes every socket re-check its access to a
// document (by id or collaboration id) before its next update. A socket whose
// user can no longer open the document leaves it at once, so it stops
// receiving the document's edits, and is told with document.revoked.
func (h *realtimeHub) invalidateDocumentAccess(workspace, documentID string) {
	if h == nil {
		return
	}
	type joined struct {
		client          *realtimeSocketClient
		collaborationID string
	}
	var affected []joined
	h.mu.Lock()
	for _, client := range h.sockets[workspace] {
		for collaborationID, access := range client.documentAccess {
			if access.documentID == documentID || collaborationID == documentID {
				access.checkedAt = time.Time{}
				if client.checkDocument != nil {
					affected = append(affected, joined{client, collaborationID})
				}
			}
		}
	}
	h.mu.Unlock()
	for _, item := range affected {
		h.recheckStandaloneDocument(item.client, item.collaborationID)
	}
}

// Trash revokes every join, irrespective of the socket's former role.
func (h *realtimeHub) revokeDeletedDocument(workspace, documentID string) {
	if h == nil {
		return
	}
	type join struct {
		client *realtimeSocketClient
		id     string
	}
	var affected []join
	h.mu.Lock()
	for _, client := range h.sockets[workspace] {
		for id, access := range client.documentAccess {
			if (access.documentID == documentID || id == documentID) && removeDocumentJoinLocked(client, id) {
				affected = append(affected, join{client, id})
			}
		}
	}
	h.mu.Unlock()
	for _, item := range affected {
		notifyDocumentRevoked(item.client, item.id, "")
	}
}

// broadcastDocumentConflict tells every editor joined to a replaced
// collaboration generation to reload the document.
func (h *realtimeHub) broadcastDocumentConflict(workspace, collaborationID string) {
	if h == nil || collaborationID == "" {
		return
	}
	raw, _ := json.Marshal(map[string]any{"type": "document.conflict", "documentId": collaborationID})
	h.broadcastDocument(workspace, collaborationID, 0, realtimeSocketMessage{data: raw})
	h.invalidateDocumentAccess(workspace, collaborationID)
}

// The hub lock protects the joined documents and revocation state.
func (client *realtimeSocketClient) canResyncEditor() bool {
	return client != nil && len(client.documents) != 0 && !client.credentialRevoked &&
		(client.lifetime == nil || client.lifetime.Err() == nil)
}

// A reconnect can affect every editor of the same document. Pace by
// socket, coalescing further reconnects until that editor is refreshed.
func (h *realtimeHub) queueEditorRefreshLocked() {
	// Socket IDs increase in arrival order. Keep the current batch ahead
	// of editors newly queued by a later reconnect.
	h.refreshOrder = slices.DeleteFunc(h.refreshOrder, func(id uint64) bool {
		_, waiting := h.editorRefresh[id]
		return !waiting
	})
	first := len(h.refreshOrder)
	for workspace, clients := range h.sockets {
		for id, client := range clients {
			if !client.canResyncEditor() {
				continue
			}
			if h.editorRefresh == nil {
				h.editorRefresh = make(map[uint64]string)
			}
			if _, waiting := h.editorRefresh[id]; !waiting {
				h.refreshOrder = append(h.refreshOrder, id)
				h.editorRefresh[id] = workspace
			}
		}
	}
	slices.Sort(h.refreshOrder[first:])
	if h.refreshTimer == nil && len(h.editorRefresh) > 0 {
		h.refreshTimer = h.background.Load().afterFunc(0, h.refreshEditors)
	}
}

func (h *realtimeHub) refreshEditors() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refreshTimer = nil
	remaining := 8
	for len(h.refreshOrder) > 0 {
		id := h.refreshOrder[0]
		h.refreshOrder = h.refreshOrder[1:]
		workspace := h.editorRefresh[id]
		delete(h.editorRefresh, id)
		client := h.sockets[workspace][id]
		if !client.canResyncEditor() {
			continue
		}
		// Older pages and issue editors replay pending edits on a normal
		// reconnect. A body-delta join supports rejoining in place even
		// before the document has its first saved base.
		for doc := range client.documents {
			if len(client.documents) > 1 || len(client.issueDocuments) > 0 {
				client.cancel()
				break
			}
			access := client.documentAccess[doc]
			switch {
			case access != nil && access.refreshBase:
				client.enqueue(documentRefreshMessage(doc, access.documentID), false)
			case client.hasDocumentBodyAccess(doc):
				raw, _ := json.Marshal(map[string]string{"type": "document.rejoin", "documentId": doc})
				client.enqueue(realtimeSocketMessage{data: raw, documentID: doc}, false)
			default:
				client.cancel()
			}
		}
		remaining--
		if remaining == 0 {
			break
		}
	}
	if len(h.editorRefresh) > 0 {
		h.refreshTimer = h.background.Load().afterFunc(100*time.Millisecond, h.refreshEditors)
	} else {
		h.refreshOrder = nil
	}
}

func documentRefreshMessage(collaborationID, recordID string) realtimeSocketMessage {
	raw, _ := json.Marshal(map[string]string{"type": "document.refresh", "documentId": collaborationID, "recordId": recordID})
	return realtimeSocketMessage{data: raw, documentID: collaborationID}
}

func (h *realtimeHub) broadcastDocumentRefresh(workspace, collaborationID, recordID string) {
	h.broadcastDocument(workspace, collaborationID, 0, documentRefreshMessage(collaborationID, recordID))
}

func (h *realtimeHub) broadcastDocument(workspace, documentID string, excludedSocketID uint64, message realtimeSocketMessage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	reserved := (int64(len(message.data))+8191)&^8191 + 128
	if !h.budget.acquire(reserved) {
		// Committed updates remain in the collaboration log. A disconnected
		// editor rejoins and replays them rather than receiving a partial frame.
		for _, client := range h.sockets[workspace] {
			if _, joined := client.documents[documentID]; joined && client.id != excludedSocketID {
				client.cancel()
			}
		}
		return
	}
	shared := &sharedSocketPayload{data: slices.Clone(message.data), budget: h.budget, reserved: reserved}
	shared.refs.Store(1)
	defer shared.release()
	message.data, message.shared = shared.data, shared
	if message.binary {
		message.documentID = documentID
	}
	for _, client := range h.sockets[workspace] {
		if client.id == excludedSocketID {
			continue
		}
		if _, joined := client.documents[documentID]; !joined {
			continue
		}
		client.enqueue(message, false)
	}
}

func (s *server) realtimeSocket(w http.ResponseWriter, r *http.Request) {
	workspace, clientID := workspaceKey(r), strings.TrimSpace(r.URL.Query().Get("clientId"))
	if workspace == "" || clientID == "" || len(clientID) > 128 {
		writeError(w, http.StatusBadRequest, "workspace and clientId are required")
		return
	}
	if !s.store.HasWorkspace(workspace) {
		writeError(w, http.StatusNotFound, "Workspace not found")
		return
	}
	background := s.backgroundWork()
	if !background.begin(background.serving) {
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeError(w, http.StatusServiceUnavailable, "Realtime is temporarily unavailable")
		return
	}
	defer background.finish()
	connection, err := websocket.Accept(w, r, webSocketAcceptOptions(r))
	if err != nil {
		return
	}
	connection.SetReadLimit(maxCollaborationFrameSize)
	ctx, cancel := bindLifetime(r.Context(), background.serving)
	client := s.realtime.addSocket(workspace, clientID, cancel)
	if client == nil {
		cancel()
		_ = connection.Close(websocket.StatusTryAgainLater, "Realtime is temporarily unavailable")
		return
	}
	s.realtime.mu.Lock()
	client.userID = authUser(r).ID
	client.lifetime = ctx
	client.checkDocument = func(ctx context.Context, collaborationID string) (string, bool, error) {
		return s.socketDocumentRole(r.WithContext(ctx), workspace, collaborationID)
	}
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	if s.store.DocumentPointSaveEnabled() && (s.authDisabled || credential.sessionToken != "" && credential.userID == client.userID) {
		// Match the join principal while retaining the viewer for edit attribution.
		principal := client.userID
		if s.authDisabled {
			principal = ""
		}
		client.checkBodyRole = func(ctx context.Context, record, collaboration string) (string, bool, error) {
			head, err := s.documentBodyHead(ctx, workspace, record, principal, nil)
			if err != nil {
				return "", false, err
			}
			if head.collaboration == "" {
				return "", false, errNotFound
			}
			if canEditDocument(head.role) && !socketCredentialMayWrite(r, "/api/documents/"+record) {
				head.role = "viewer"
			}
			return head.role, head.collaboration != collaboration, nil
		}
	}
	client.checkBodyAccess = func(ctx context.Context, id string) (documentBodySocketAccess, error) {
		return s.documentBodyAccess(ctx, client, id)
	}
	// Access checks run on other goroutines (access changes, the sweep);
	// each reads through its own copy of the request.
	client.checkIssue = func(ctx context.Context, issueID string) (domain.Issue, bool, bool, error) {
		return s.socketIssue(r.WithContext(ctx), issueID)
	}
	client.checkCredential = func(ctx context.Context) (bool, error) { return s.socketCredentialValid(r.WithContext(ctx)) }
	client.closeForRetry = sync.OnceFunc(func() {
		_ = connection.Close(websocket.StatusTryAgainLater, databaseUnavailableMessage)
		cancel()
	})
	s.realtime.mu.Unlock()
	writerDone := make(chan struct{})
	defer func() {
		cancel()
		<-writerDone
		s.realtime.removeSocket(client)
		_ = connection.Close(websocket.StatusNormalClosure, "")
	}()

	go func() {
		defer close(writerDone)
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-client.send:
				if err := s.socketMessageAccessError(client, message); err != nil {
					message.release(client)
					if message.sent != nil {
						message.sent <- err
					}
					if client.retryForDatabase(err) {
						return
					}
					continue
				}
				messageType := websocket.MessageText
				if message.binary {
					messageType = websocket.MessageBinary
				}
				writeCtx, writeCancel := context.WithTimeout(ctx, 5*time.Second)
				err := connection.Write(writeCtx, messageType, message.data)
				writeCancel()
				if err == nil && s.telemetry != nil {
					telemetry.RealtimeMessage(s.telemetry, "collaboration_out", collaborationTelemetryKind(messageType, message.data), len(message.data))
					if message.bodyAckSocket == client.id {
						telemetry.DocumentBodyAck(s.telemetry, time.Since(message.bodyReceived))
					}
				}
				message.release(client)
				if message.sent != nil {
					message.sent <- err
				}
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		messageType, message, releaseInput, err := readBudgetedCollaboration(ctx, connection, client.budget)
		if err != nil {
			break
		}
		if s.telemetry != nil {
			telemetry.RealtimeMessage(s.telemetry, "collaboration_in", collaborationTelemetryKind(messageType, message), len(message))
		}
		err = func() error {
			defer releaseInput()
			return s.handleBudgetedCollaboration(ctx, r, client, messageType, message)
		}()
		// Only text commands join documents. A busy join closes the whole
		// socket so every editor can resume from its saved updates.
		if messageType == websocket.MessageText && (storeReadRetryAfter(err) > 0 || errors.Is(err, errRealtimeBudget)) {
			client.closeForRetry()
			break
		}
		if errors.Is(err, errRealtimeBudget) {
			break
		}
		if errors.Is(err, store.ErrResourceAccessChanged) || client.retryForDatabase(err) {
			break
		}
		if err != nil {
			sendSocketJSON(client, map[string]any{"type": "error", "message": publicErrorMessage(r.Context(), err)})
		}
	}
	cancel()
	<-writerDone
}

func collaborationTelemetryKind(transport websocket.MessageType, body []byte) string {
	if transport == websocket.MessageBinary {
		if len(body) > 0 {
			switch body[0] {
			case collaborationUpdateFrame:
				return "document.update"
			case collaborationAwarenessFrame:
				return "document.awareness"
			}
		}
		return "binary"
	}
	// Match only the control envelope. Large DOM or binary state is never
	// copied into the recorder, even when a client sends malformed input.
	if len(body) <= 1024 {
		var command struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(body, &command) == nil && command.Type != "" {
			return command.Type
		}
	}
	return "text"
}

func (s *server) handleCollaborationCommand(r *http.Request, client *realtimeSocketClient, raw []byte) error {
	var command struct {
		Type                string `json:"type"`
		IssueID             string `json:"issueId"`
		DocumentID          string `json:"documentId"`
		KnownContentVersion *int64 `json:"knownContentVersion"`
		BodyDeltas          bool   `json:"bodyDeltas"`
		BodySeed            string `json:"bodySeed"`
	}
	if err := json.Unmarshal(raw, &command); err != nil || command.Type != "document.join" {
		return errors.New("unsupported collaboration command")
	}
	s.realtime.mu.Lock()
	revoked := client.credentialRevoked
	s.realtime.mu.Unlock()
	// The epoch validated before joining covers both the credential
	// decision and the document role.
	var bodyAccess documentBodySocketAccess
	if !revoked && command.IssueID == "" && command.BodyDeltas {
		epoch, err := s.store.DocumentBodySocketEpoch(r.Context(), client.workspace)
		if err != nil {
			return err
		}
		bodyAccess.epoch = epoch
	}
	if !revoked && client.checkCredential != nil {
		valid, err := client.checkCredential(r.Context())
		if storeReadRetryAfter(err) > 0 {
			return err
		}
		revoked = !valid
	}
	if revoked {
		sendSocketJSON(client, map[string]any{"type": "document.revoked", "documentId": command.DocumentID, "issueId": command.IssueID})
		return nil
	}
	// Upgrades bypass the normal read middleware. Track each join separately
	// so the store can distinguish contention from a permanent size refusal.
	joinCtx, _ := s.store.WithMetadataReadDemand(r.Context())
	r = r.WithContext(joinCtx)
	var contentState string
	readOnly := false
	headerJoined := false
	cursor := store.CollaborationRecoveryCursor{KnownContentVersion: command.KnownContentVersion}
	if command.IssueID != "" {
		issue, visible, canEdit, err := s.socketIssue(r, command.IssueID)
		if err != nil && !errors.Is(err, store.ErrAuthForbidden) {
			return err
		}
		if !visible {
			// The issue is gone or no longer visible to this member: the
			// editor shows its no-access state instead of retrying the join.
			sendSocketJSON(client, map[string]any{"type": "document.revoked", "documentId": command.DocumentID, "issueId": command.IssueID})
			return nil
		}
		expectedDocumentID := "document_content_" + issue.ID
		if issue.DocumentContent != nil && issue.DocumentContent.ID != "" {
			expectedDocumentID = issue.DocumentContent.ID
			contentState = issue.DocumentContent.ContentState
		}
		if command.DocumentID != expectedDocumentID {
			sendSocketJSON(client, map[string]any{"type": "document.conflict", "documentId": command.DocumentID})
			return nil
		}
		// Viewers and commenters follow the description live but cannot
		// change it (the same rule as saving it through the issue API).
		readOnly = !canEdit
		s.realtime.mu.Lock()
		client.issueDocuments[command.DocumentID] = issue.ID
		client.issueAccess[command.DocumentID] = &issueSocketAccess{teamID: issue.Team.ID, canEdit: canEdit, checkedAt: time.Now()}
		s.realtime.mu.Unlock()
	} else {
		var data domain.Bootstrap
		if s.store.BoundedMetadataEnabled() {
			ctx, closeOutputs := beginMetadataOutputReads(r.Context())
			defer closeOutputs()
			userID := ""
			var key *domain.APIKey
			if !s.authDisabled {
				userID = authUser(r).ID
				if credential, found := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); found {
					key = &credential
				}
			}
			read, err := s.store.BeginCollaborationDocumentRead(ctx, client.workspace, userID, command.DocumentID, key)
			if err != nil {
				if command.BodyDeltas && errors.Is(err, store.ErrAuthForbidden) {
					if err := s.validateDocumentBodyEpoch(ctx, client.workspace, bodyAccess.epoch); err != nil {
						return err
					}
					sendSocketJSON(client, map[string]any{"type": "document.revoked", "documentId": command.DocumentID})
					return nil
				}
				return err
			}
			defer read.Close()
			ctx, err = read.Context(ctx)
			if err != nil {
				return err
			}
			if err := read.TransferOutput(ctx); err != nil {
				return err
			}
			r = r.WithContext(ctx)
			data = read.Data
			cursor = read.RecoveryCursor(command.KnownContentVersion)
		} else {
			var err error
			data, err = s.socketWorkspaceMetadata(r, client.workspace)
			if err != nil {
				return err
			}
		}
		// Standalone workspace documents use the same collaboration protocol as
		// issue descriptions, but are authorized by the document's role:
		// viewers and commenters join read-only.
		document, conflict, err := collaborationDocument(data, command.DocumentID)
		if command.BodyDeltas {
			if err := s.validateDocumentBodyEpoch(r.Context(), client.workspace, bodyAccess.epoch); err != nil {
				return err
			}
		}
		if err != nil || s.requestDocumentRole(r.Context(), data, document) == "none" {
			if command.BodyDeltas {
				sendSocketJSON(client, map[string]any{"type": "document.revoked", "documentId": command.DocumentID})
				return nil
			}
			return errors.New("document is outside your teams")
		}
		if conflict {
			sendSocketJSON(client, map[string]any{"type": "document.conflict", "documentId": command.DocumentID})
			return nil
		}
		contentState = document.ContentState
		readOnly = !canEditDocument(s.requestDocumentRole(r.Context(), data, document)) || !socketCredentialMayWrite(r, "/api/documents/"+document.ID)
		if command.BodyDeltas {
			bodyAccess.recordID = document.ID
			bodyAccess.actorID = firstNonEmpty(client.userID, data.Viewer.ID)
			bodyAccess.canEdit = !readOnly
			if !readOnly {
				var seed []byte
				if command.BodySeed != "" && len(command.BodySeed) <= base64.StdEncoding.EncodedLen(store.MaxDocumentBodySeedBytes) {
					seed, err = base64.StdEncoding.DecodeString(command.BodySeed)
					if err != nil || len(seed) > store.MaxDocumentBodySeedBytes {
						return errInvalidCollaborationFrame
					}
					mentionAttrs, err := boundedcrdt.ValidateDocumentUpdate(r.Context(), s.documentBodyAdmission(r.Context()), seed)
					if err != nil {
						return err
					}
					if mentionAttrs {
						if err := s.refuseFormerMemberCollaborationUpdate(r, client, command.DocumentID, seed); err != nil {
							return err
						}
					}
				}
				if err := s.store.RegisterDocumentBodyGeneration(r.Context(), client.workspace, document.ID, command.DocumentID, seed); err != nil {
					if errors.Is(err, store.ErrDocumentBodyGeneration) {
						sendSocketJSON(client, map[string]any{"type": "document.conflict", "documentId": command.DocumentID})
						return nil
					}
					return err
				}
				bodyAccess.registered = true
			}
		}
		if s.store.BoundedMetadataEnabled() {
			command.DocumentID, err = s.realtime.joinDocumentHeader(r.Context(), client, command.DocumentID, document.ID, !readOnly)
			if err != nil {
				return err
			}
			headerJoined = true
		} else {
			s.realtime.mu.Lock()
			client.documentAccess[command.DocumentID] = &documentSocketAccess{documentID: document.ID, canEdit: !readOnly, checkedAt: time.Now()}
			s.realtime.mu.Unlock()
		}
	}
	if !headerJoined {
		s.realtime.joinDocument(client, command.DocumentID)
	}
	if bodyAccess.recordID != "" {
		s.realtime.mu.Lock()
		if access := client.documentAccess[command.DocumentID]; access != nil {
			bodyAccess.recordID = access.documentID
			bodyAccess.epoch = strings.Clone(bodyAccess.epoch)
			bodyAccess.actorID = strings.Clone(bodyAccess.actorID)
			access.body = bodyAccess
		}
		s.realtime.mu.Unlock()
	}
	message := collaborationSyncMessage{
		Type: "document.sync", DocumentID: command.DocumentID, ContentState: contentState,
		Updates: []collaborationSyncUpdate{}, ReadOnly: readOnly, BodyDeltas: bodyAccess.recordID != "",
		Checkpoints: !command.BodyDeltas && command.IssueID == "" && !readOnly && documentRecordCredential(r) == nil && s.store.DocumentCheckpointsAvailable(),
	}
	bytes := len(contentState)
	flush := func(more bool) error {
		message.More = more
		size := collaborationSyncBytes(message)
		releaseEncode, err := acquireRealtimeWork(r.Context(), client.budget, (size+8191)&^8191+1024)
		if err != nil {
			return err
		}
		defer releaseEncode()
		raw := encodeCollaborationSync(message, size)
		sent := make(chan error, 1)
		if !client.enqueue(realtimeSocketMessage{data: raw, sent: sent, documentID: command.DocumentID}, false) {
			return fmt.Errorf("%w: collaboration queue exceeded", errRealtimeBudget)
		}
		timer := time.NewTimer(6 * time.Second)
		defer timer.Stop()
		select {
		case err := <-sent:
			message.ContentState = ""
			message.Updates = nil
			bytes = 0
			return err
		case <-timer.C:
			return fmt.Errorf("collaboration writer timed out: %w", context.DeadlineExceeded)
		case <-r.Context().Done():
			return r.Context().Err()
		}
	}
	recordID := command.DocumentID
	s.realtime.mu.Lock()
	if access := client.documentAccess[command.DocumentID]; access != nil {
		recordID = access.documentID
		access.refreshBase = command.KnownContentVersion != nil
	}
	s.realtime.mu.Unlock()
	for {
		releasePage, err := acquireRealtimeWork(r.Context(), client.budget, 16<<20)
		if err != nil {
			return err
		}
		page, err := s.store.ReadCollaborationRecoveryPage(r.Context(), client.workspace, command.DocumentID, command.IssueID, recordID, cursor, 4<<20)
		if err != nil {
			releasePage()
			return err
		}
		if page.Conflict {
			releasePage()
			sendSocketJSON(client, map[string]any{"type": "document.conflict", "documentId": command.DocumentID})
			return nil
		}
		if page.RefreshBase {
			releasePage()
			sendSocketJSON(client, map[string]any{"type": "document.refresh", "documentId": command.DocumentID, "recordId": recordID})
			return nil
		}
		if !cursor.Started || page.Restart {
			message.ContentState = page.ContentState
			message.ReusedBase = page.ReusedBase
			bytes = len(message.ContentState)
		}
		err = func() error {
			defer releasePage()
			for _, update := range page.Updates {
				if (len(message.Updates) > 0 || message.ContentState != "") && (bytes+base64.StdEncoding.EncodedLen(len(update.Data)) > 1<<20 || len(message.Updates) >= 128) {
					if err := flush(true); err != nil {
						return err
					}
				}
				encoded := base64.StdEncoding.EncodeToString(update.Data)
				message.Updates = append(message.Updates, collaborationSyncUpdate{ID: update.ID, Data: encoded})
				bytes += len(encoded)
			}
			if message.Updates == nil {
				message.Updates = []collaborationSyncUpdate{}
			}
			return flush(page.More)
		}()
		if err != nil {
			return err
		}
		if !page.More {
			return nil
		}
		cursor = page.Cursor
	}
}

func (s *server) handleCollaborationFrame(r *http.Request, client *realtimeSocketClient, raw []byte) error {
	ctx := r.Context()
	kind, documentID, requestedUpdateID, payload, err := decodeCollaborationFrame(raw)
	if err != nil {
		return err
	}
	if !s.realtime.joinedDocument(client, documentID) {
		return errors.New("join document before sending updates")
	}
	s.realtime.mu.Lock()
	issueID := client.issueDocuments[documentID]
	bodyDelta := client.hasDocumentBodyAccess(documentID)
	s.realtime.mu.Unlock()
	if bodyDelta && kind == collaborationUpdateFrame {
		return s.handleDocumentBodyDelta(r, client, documentID, requestedUpdateID, payload)
	}
	if issueID != "" {
		currentDocumentID, err := s.store.IssueDocumentID(ctx, client.workspace, issueID)
		if err != nil {
			return err
		}
		if documentID != currentDocumentID {
			sendSocketJSON(client, map[string]any{"type": "document.conflict", "documentId": documentID})
			return nil
		}
		// Access changes re-check joined sockets as they happen; this bounds
		// how long a missed one lets the member keep editing.
		if !s.issueDocumentAccessFresh(client, documentID) {
			if allowed, err := s.recheckIssueDocument(ctx, client, documentID, issueID); err != nil || !allowed {
				return err
			}
		}
		if kind == collaborationUpdateFrame && !s.issueDocumentEditable(client, documentID) {
			// Not applied, stored or relayed; the client turns read-only.
			sendSocketJSON(client, map[string]any{"type": "document.readonly", "documentId": documentID, "issueId": issueID})
			return nil
		}
	}
	if kind == collaborationUpdateFrame && issueID == "" {
		allowed, conflict, err := s.documentSocketCanEdit(r, client, documentID)
		if err != nil {
			return err
		}
		if conflict {
			sendSocketJSON(client, map[string]any{"type": "document.conflict", "documentId": documentID})
			return nil
		}
		if !allowed {
			// The update is dropped; the client switches its editor to
			// read-only and discards its local edits on reload.
			sendSocketJSON(client, map[string]any{"type": "document.readonly", "documentId": documentID})
			return nil
		}
	}
	if kind == collaborationAwarenessFrame {
		frame := encodeCollaborationFrame(kind, documentID, "", payload)
		if frame == nil {
			return errInvalidCollaborationFrame
		}
		s.realtime.broadcastDocument(client.workspace, documentID, client.id, realtimeSocketMessage{binary: true, data: frame})
		s.publishCollaborationEvent(client.workspace, "document.awareness", collaborationEventPayload{DocumentID: documentID, ClientID: client.clientID, Data: base64.StdEncoding.EncodeToString(payload)})
		return nil
	}
	if kind != collaborationUpdateFrame {
		return errors.New("unsupported collaboration frame")
	}
	updateID := strings.TrimSpace(requestedUpdateID)
	if updateID == "" {
		updateID = newCollaborationID()
	}
	if len(updateID) > 191 || !strings.HasPrefix(updateID, "collab_") {
		return errors.New("invalid collaboration update id")
	}
	if err := s.refuseFormerMemberCollaborationUpdate(r, client, documentID, payload); err != nil {
		return err
	}
	frame := encodeCollaborationFrame(kind, documentID, updateID, payload)
	if frame == nil {
		return errInvalidCollaborationFrame
	}
	created, err := s.store.AppendDocumentCollaborationUpdate(ctx, client.workspace, store.DocumentCollaborationUpdate{ID: updateID, DocumentID: documentID, ClientID: client.clientID, Data: slices.Clone(payload), CreatedAt: time.Now().UTC()})
	if err != nil {
		return fmt.Errorf("persist collaboration update: %w", err)
	}
	if !created {
		return nil
	}
	// The sender receives the committed update ID so it can safely compact it later.
	s.realtime.broadcastDocument(client.workspace, documentID, 0, realtimeSocketMessage{binary: true, data: frame})
	s.publishCollaborationEvent(client.workspace, "document.update", collaborationEventPayload{DocumentID: documentID, ClientID: client.clientID, UpdateID: updateID, Data: base64.StdEncoding.EncodeToString(payload)})
	return nil
}

// collaborationDocument finds the standalone document a collaboration id
// names. conflict reports a join with the document's id or slug while its
// realtime state moved to a new generation (a restored version).
func collaborationDocument(data domain.Bootstrap, collaborationID string) (domain.Document, bool, error) {
	for _, document := range data.Documents {
		current := document.CollaborationID
		if current == "" {
			current = document.ID
		}
		if current == collaborationID {
			return document, false, nil
		}
		if document.ID == collaborationID || document.SlugID == collaborationID {
			return document, true, nil
		}
	}
	return domain.Document{}, false, errNotFound
}

// documentSocketCanEdit authorizes an update frame on a standalone document,
// re-reading the viewer's role once the cached decision is stale. Issue
// description documents are authorized by their issue (issueDocumentEditable).
func (s *server) documentSocketCanEdit(r *http.Request, client *realtimeSocketClient, collaborationID string) (bool, bool, error) {
	s.realtime.mu.Lock()
	access := client.documentAccess[collaborationID]
	fresh := access != nil && time.Since(access.checkedAt) < documentAccessTTL
	canEdit := access != nil && access.canEdit
	s.realtime.mu.Unlock()
	if access == nil || fresh {
		return access == nil || canEdit, false, nil
	}
	role, conflict, err := s.socketDocumentRole(r, client.workspace, collaborationID)
	if err != nil && !errors.Is(err, errNotFound) {
		return false, false, err
	}
	allowed := err == nil && !conflict && canEditDocument(role)
	s.realtime.setEditAccess(client, collaborationID, allowed)
	return allowed, conflict || errors.Is(err, errNotFound), nil
}

// socketDocumentRole is the socket user's role on the standalone document a
// collaboration id names (errNotFound when it is gone). A credential that may
// not change documents through the API (a read-only API key) only reads it.
func (s *server) socketDocumentRole(r *http.Request, workspace, collaborationID string) (string, bool, error) {
	var data domain.Bootstrap
	if s.store.BoundedMetadataEnabled() {
		userID := ""
		var key *domain.APIKey
		if !s.authDisabled {
			userID = authUser(r).ID
			if credential, found := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); found {
				key = &credential
			}
		}
		read, err := s.store.BeginCollaborationDocumentRead(r.Context(), workspace, userID, collaborationID, key)
		if err != nil {
			return "", false, err
		}
		defer read.Close()
		data = read.Data
	} else {
		var err error
		data, err = s.socketWorkspaceMetadata(r, workspace)
		if err != nil {
			return "", false, err
		}
	}
	document, conflict, err := collaborationDocument(data, collaborationID)
	if err != nil {
		return "", false, err
	}
	role := s.requestDocumentRole(r.Context(), data, document)
	if canEditDocument(role) && !socketCredentialMayWrite(r, "/api/documents/"+document.ID) {
		role = "viewer"
	}
	if s.store.BoundedMetadataEnabled() {
		role = strings.Clone(role)
	}
	return role, conflict, nil
}

// socketWorkspaceMetadata is the socket user's projection of the workspace.
func (s *server) socketWorkspaceMetadata(r *http.Request, workspace string) (domain.Bootstrap, error) {
	if s.authDisabled {
		data, ok := s.store.WorkspaceMetadata(workspace)
		if !ok {
			return data, store.ErrAuthForbidden
		}
		return data, nil
	}
	data, err := s.store.PagedWorkspaceMetadata(r.Context(), workspace, authUser(r).ID)
	if err != nil {
		return data, err
	}
	filterBootstrapForAPIKey(&data, r)
	return data, nil
}

// socketIssue reads an issue as the socket user may see it (visible false:
// gone, or outside the user's access) and whether the user may edit its
// description. canEdit is the rule that authorizes saving the description
// through PATCH /api/issues/{id}: the same authorization data (the viewer's
// projection with the issue and its ancestors), an editor or owner issue role
// (issueRole: team membership, issue permissions inherited from parents,
// workspace admin, creator) and a credential allowed to write issues.
// Access checks run on other goroutines, so each reads through its own copy
// of the socket's request.
func (s *server) socketIssue(r *http.Request, issueID string) (domain.Issue, bool, bool, error) {
	// The socket lives on; never reuse an access evaluation cached on its
	// request (requestIssueQueryAccess caches per request for other paths).
	// The reads it opens belong to this check, not to the socket's request,
	// whose scope closes when its handler returns.
	ctx, closeReads := beginIndependentMetadataOutputReads(context.WithValue(r.Context(), issueRequestAccessKey{}, struct{}{}))
	defer closeReads()
	request := r.Clone(ctx)
	path := *r.URL
	path.Path, path.RawPath = "/api/issue-records/"+issueID, ""
	request.URL = &path
	data, err := s.issueRecordAuthorizationData(request)
	if err != nil {
		return domain.Issue{}, false, false, err
	}
	index := slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == issueID })
	if index < 0 {
		return domain.Issue{}, false, false, nil
	}
	issue := data.Issues[index]
	if s.store.BoundedMetadataEnabled() && (issue.DocumentContent == nil || issue.DocumentContent.ID == "") {
		// The bounded issue headers omit the description; the join compares
		// the client's document id with the stored generation, so read just
		// that id from the issue record (the legacy record carries it).
		workspace := workspaceKey(r)
		if workspace == "" {
			workspace = data.Workspace.URLKey
		}
		id, _, err := s.store.IssueDocumentContentID(r.Context(), workspace, issueID)
		if err != nil {
			return domain.Issue{}, false, false, err
		}
		if id != "" {
			issue.DocumentContent = &domain.DocumentContent{ID: id}
		}
	}
	canEdit := issue.ArchivedAt == nil && (s.authDisabled || issuePermissionRank(issueRole(s, data, issue)) >= issuePermissionRank("editor") && socketCredentialMayWrite(r, path.Path))
	return issue, true, canEdit, nil
}

// socketCredentialMayWrite reports whether the socket's credential may make
// a PATCH to path through the API: sessions always may; an API key needs a
// scope that allows it (apiKeyAllowsRequest).
func socketCredentialMayWrite(r *http.Request, path string) bool {
	key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	if !ok {
		return true
	}
	request := r.Clone(r.Context())
	target := *r.URL
	target.Path, target.RawPath, target.RawQuery = path, "", ""
	request.URL, request.Method = &target, http.MethodPatch
	return apiKeyAllowsRequest(request, key)
}

func (s *server) publishCollaborationEvent(workspace, eventType string, payload collaborationEventPayload) {
	if s.coordinator == nil {
		return
	}
	lifetime := s.backgroundWork().serving
	if lifetime.Err() != nil {
		return
	}
	raw, _ := json.Marshal(payload)
	event := domain.RealtimeEvent{ID: newCollaborationID(), Type: eventType, AggregateID: payload.DocumentID, ClientID: payload.ClientID, Payload: raw, CreatedAt: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(lifetime, 2*time.Second)
	defer cancel()
	if err := s.coordinator.Publish(ctx, workspace, event); err != nil && lifetime.Err() == nil {
		log.Printf("Redis publish collaboration workspace=%s event=%s: %v", workspace, eventType, err)
	}
}

func (s *server) receiveCollaborationEvent(workspace string, event domain.RealtimeEvent) bool {
	if event.Type == accountAccessSignal {
		if workspace == accountAccessWorkspace {
			s.receiveAccountAccessSignal(event)
		}
		return true
	}
	if workspace == accountAccessWorkspace {
		return true
	}
	if event.Type != "document.update" && event.Type != "document.awareness" && event.Type != "document.refresh" {
		return false
	}
	var payload collaborationEventPayload
	if json.Unmarshal(event.Payload, &payload) != nil || payload.DocumentID == "" ||
		len(payload.Data) > base64.StdEncoding.EncodedLen(maxCollaborationFrameSize) {
		return true
	}
	if event.Type == "document.refresh" {
		s.realtime.broadcastDocumentRefresh(workspace, payload.DocumentID, payload.RecordID)
		return true
	}
	data, err := base64.StdEncoding.DecodeString(payload.Data)
	if err != nil {
		return true
	}
	kind := collaborationUpdateFrame
	if event.Type == "document.awareness" {
		kind = collaborationAwarenessFrame
	}
	frame := encodeCollaborationFrame(kind, payload.DocumentID, payload.UpdateID, data)
	if frame == nil {
		return true
	}
	s.realtime.broadcastDocument(workspace, payload.DocumentID, 0, realtimeSocketMessage{binary: true, data: frame})
	return true
}

func sendSocketJSON(client *realtimeSocketClient, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		return
	}
	client.enqueue(realtimeSocketMessage{data: raw}, false)
}

func encodeCollaborationFrame(kind byte, documentID, updateID string, payload []byte) []byte {
	if len(documentID) == 0 || len(documentID) > math.MaxUint16 || len(payload) == 0 || len(payload) > maxCollaborationFrameSize {
		return nil
	}
	headerSize := 3 + len(documentID)
	switch kind {
	case collaborationUpdateFrame:
		if len(updateID) > math.MaxUint16 {
			return nil
		}
		headerSize += 2 + len(updateID)
	case collaborationAwarenessFrame:
	default:
		return nil
	}
	size := headerSize + len(payload)
	if size > maxCollaborationFrameSize {
		return nil
	}
	frame := make([]byte, size)
	frame[0] = kind
	binary.BigEndian.PutUint16(frame[1:3], uint16(len(documentID)))
	copy(frame[3:], documentID)
	offset := 3 + len(documentID)
	if kind == collaborationUpdateFrame {
		binary.BigEndian.PutUint16(frame[offset:offset+2], uint16(len(updateID)))
		offset += 2
		copy(frame[offset:], updateID)
	}
	copy(frame[headerSize:], payload)
	return frame
}

func decodeCollaborationFrame(frame []byte) (kind byte, documentID, updateID string, payload []byte, err error) {
	if len(frame) < 4 || len(frame) > maxCollaborationFrameSize {
		return 0, "", "", nil, errInvalidCollaborationFrame
	}
	kind = frame[0]
	documentLength := int(binary.BigEndian.Uint16(frame[1:3]))
	if documentLength == 0 || len(frame) < 3+documentLength+1 {
		return 0, "", "", nil, errors.New("invalid collaboration document")
	}
	documentID = string(frame[3 : 3+documentLength])
	offset := 3 + documentLength
	if kind == collaborationUpdateFrame {
		if len(frame) < offset+2 {
			return 0, "", "", nil, errors.New("invalid collaboration update")
		}
		updateLength := int(binary.BigEndian.Uint16(frame[offset : offset+2]))
		offset += 2
		if len(frame) < offset+updateLength+1 {
			return 0, "", "", nil, errors.New("invalid collaboration update")
		}
		updateID = string(frame[offset : offset+updateLength])
		offset += updateLength
	}
	if kind != collaborationUpdateFrame && kind != collaborationAwarenessFrame {
		return 0, "", "", nil, errors.New("invalid collaboration message type")
	}
	return kind, documentID, updateID, slices.Clone(frame[offset:]), nil
}

func newCollaborationID() string {
	random := make([]byte, 8)
	_, _ = rand.Read(random)
	return fmt.Sprintf("collab_%d_%s", time.Now().UnixNano(), hex.EncodeToString(random))
}
