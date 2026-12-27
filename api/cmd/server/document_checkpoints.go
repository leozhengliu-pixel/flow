package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"flow/api/internal/boundedcrdt"
	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

const (
	documentCheckpointIdle       = 15 * time.Second
	documentCheckpointAge        = 90 * time.Second
	documentCheckpointRetry      = 30 * time.Second
	documentCheckpointReadBudget = 2 * time.Second

	// Content versions are opaque, monotone JS-safe integers. Keep a
	// durable fence in the existing version so a stale client cannot replace
	// a checkpoint even after acceptance has been turned off and drained.
	firstCheckpointContentVersion = 1 << 40
)

type documentCheckpointPayload struct {
	Actor       domain.User
	Audit       store.AuditRequest
	ClientID    string
	SnapshotKey documentSnapshotVersions
	Delta       domain.DocumentSnapshotDelta
	UpdateIDs   []string
	Proof       *documentCheckpointProof `json:",omitempty"`
}

type documentCheckpointProof struct {
	BaseContent, BaseData [32]byte
	ContentBytes          int
	RichBytes             int
	WireContentBytes      int64
}

type documentSnapshotVersions struct {
	Document, Content int64
}

func (s *server) documentCheckpointBarrier(r *http.Request, workspace string) error {
	if !s.store.DocumentCheckpointRecoveryEnabled() || documentCheckpointRoute(r) || documentPointRead(r) {
		return nil
	}
	path := r.URL.Path
	for _, prefix := range []string{"/api/documents/", "/api/workspace/documents/"} {
		if tail, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix); ok {
			part, action, _ := strings.Cut(tail, "/")
			ref, err := url.PathUnescape(part)
			if err != nil || ref == "" {
				return nil
			}
			if (r.Method == http.MethodGet || r.Method == http.MethodHead) && (action == "access" || action == "comments" || action == "permissions" || action == "subscribers" || action == "drafts") {
				return nil
			}
			return s.flushDocumentCheckpointForRef(r.Context(), workspace, ref)
		}
	}
	if r.Method == http.MethodGet && (path == "/api/documents" ||
		path == "/api/bootstrap" && !r.URL.Query().Has("surface") ||
		path == "/api/realtime/changes" || path == "/api/sync/changes" ||
		strings.HasPrefix(path, "/api/exports/") && strings.HasSuffix(path, "/download")) {
		return s.flushDocumentCheckpoints(r.Context(), workspace, true)
	}
	if strings.HasPrefix(path, "/api/workspaces/") && (r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
		return s.flushDocumentCheckpoints(r.Context(), workspace, false)
	}
	return nil
}

func (s *server) documentCheckpointReadBarrier(w http.ResponseWriter, r *http.Request) bool {
	workspace := workspaceKey(r)
	if workspace == "" || !s.store.DocumentCheckpointRecoveryEnabled() || documentEditorSnapshot(r) {
		return true
	}
	for attempt := 0; ; attempt++ {
		head, err := s.store.DocumentCheckpointForRef(r.Context(), workspace, r.PathValue("id"))
		if err != nil {
			writeSyncError(w, err)
			return false
		}
		if head.Receipt == "" {
			return true
		}
		if s.authDisabled {
			return s.flushDocumentDetailCheckpoint(w, r, workspace)
		}
		read, err := s.beginDocumentDetailRead(r, store.DocumentReadRequest{
			Ref: head.DocumentID, AuthorizationOnly: true,
		})
		if err != nil {
			writeSyncError(w, err)
			return false
		}
		document, err := documentByID(&read.Data, head.DocumentID)
		if err != nil || document.ID != head.DocumentID || s.requestDocumentRole(r.Context(), read.Data, *document) == "none" || apiKeyDocumentOutsideScope(r, read.Data, *document) {
			read.Close()
			return true
		}
		if _, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !pinned {
			read.Close()
			return s.flushDocumentDetailCheckpoint(w, r, workspace)
		}
		// Capture only the authorized base. The fold checks both versions
		// and consumes this exact receipt in the document transaction.
		base := checkpointBaseForDocument(head, document)
		valid := s.finishDocumentSnapshot(w, r, read)
		read.Close()
		if !valid {
			return false
		}
		if attempt == 4 {
			writeSyncError(w, store.ErrDatabaseWriteBusy)
			return false
		}
		err = s.foldDocumentCheckpointAt(r.Context(), head, &base)
		if err != nil && !errors.Is(err, store.ErrDocumentCheckpointConflict) && !errors.Is(err, errConflict) {
			writeSyncError(w, err)
			return false
		}
		// Even a concurrent fold changes the base. Reauthorize and resolve
		// the original alias again before inspecting any new receipt.
		if !s.authorizeWorkspaceRequest(w, r, authUser(r)) {
			return false
		}
	}
}

func (s *server) flushDocumentDetailCheckpoint(w http.ResponseWriter, r *http.Request, workspace string) bool {
	if err := s.flushDocumentCheckpointForRef(r.Context(), workspace, r.PathValue("id")); err != nil {
		writeSyncError(w, err)
		return false
	}
	return true
}

// The editor can read the committed log without forcing a canonical write.
// Its optimistic versions continue to name the installed base until the fold.
func documentEditorSnapshot(r *http.Request) bool {
	if _, signed := requestedFileURLLifetime(r); signed {
		return false
	}
	return r.URL.Query().Get("history") == "summary" && r.URL.Query().Get("checkpoint") == "latest" &&
		documentRecordCredential(r) == nil
}

func (s *server) documentCheckpointWireBody(ctx context.Context, key documentSnapshotKey) (documentSnapshot, string, func(), error) {
	head, err := s.store.DocumentCheckpoint(ctx, key.workspace, key.id)
	if err != nil {
		return documentSnapshot{}, "", nil, err
	}
	key.receipt = head.Receipt
	body, edits, release, err := s.checkpointSnapshot(ctx, key, head, false)
	if err != nil {
		return documentSnapshot{}, "", nil, err
	}
	if key.receipt == "" {
		return body, "", release, nil
	}
	body.currentRevision = false
	closeState := func() {}
	if body.pendingState != "" {
		body.state = body.pendingState
	} else if body.updateBytes > 0 {
		// No update IDs are pruned by a read. The socket will still catch
		// the client up with any other live edits after it loads this state.
		state, _, releaseState, err := s.mergeCheckpointUpdates(ctx, key, "", &body, edits, false)
		if err != nil {
			release()
			return documentSnapshot{}, "", nil, err
		}
		body.pendingState = state
		s.cacheDocumentSnapshot(ctx, key, body)
		body.state = state
		closeState = releaseState
	}
	body.editedAt = time.UnixMilli(head.UpdatedAt).UTC()
	body.editor = edits[len(edits)-1].Actor
	return body, head.Receipt, func() {
		closeState()
		release()
	}, nil
}

func (s *server) stageDocumentSnapshot(w http.ResponseWriter, r *http.Request) {
	var input documentInput
	if !s.decodeDocumentBody(w, r, &input) {
		return
	}
	if !s.store.DocumentCheckpointsAvailable() || documentRecordCredential(r) != nil ||
		!validDocumentDeltaInput(input) || r.ContentLength > store.MaxDocumentCheckpointBytes {
		writeError(w, http.StatusUnprocessableEntity, "Document checkpoint is unavailable or invalid")
		return
	}
	ctx, workspace := r.Context(), workspaceKey(r)
	actor := authUser(r)
	userID := actor.ID
	if s.authDisabled {
		userID = ""
	}
	read, err := s.store.BeginDocumentRead(ctx, workspace, userID, nil, store.DocumentReadRequest{
		Ref: r.PathValue("id"), SkipProjects: true, AuthorizationOnly: true,
	})
	if err != nil {
		writeSyncError(w, err)
		return
	}
	defer read.Close()
	document, err := documentByID(&read.Data, r.PathValue("id"))
	if err != nil || !canEditDocument(s.requestDocumentRole(r.Context(), read.Data, *document)) {
		respondMutation(w, store.ErrAuthForbidden, http.StatusOK, nil)
		return
	}
	workspace = read.Data.Workspace.URLKey
	if *input.ExpectedVersion != document.Version || *input.ExpectedContentVersion != document.ContentVersion {
		writeError(w, http.StatusConflict, "Document checkpoint changed")
		return
	}
	// These workspaces need the full writer's former-member comparison.
	former, err := s.store.BeginFormerMembersRead(ctx, workspace)
	if err != nil {
		former.Close()
		writeSyncError(w, err)
		return
	}
	hasFormerMembers := len(former.Members()) > 0
	former.Close()
	if hasFormerMembers {
		writeError(w, http.StatusUnprocessableEntity, "Full document snapshot required")
		return
	}
	head, err := s.store.DocumentCheckpoint(ctx, workspace, document.ID)
	if err != nil {
		writeSyncError(w, err)
		return
	}
	if head.Receipt != input.SnapshotDelta.ParentReceipt {
		writeError(w, http.StatusConflict, "Document checkpoint changed")
		return
	}
	key := documentSnapshotKey{workspace, document.ID, head.Receipt, document.Version, document.ContentVersion}
	body, edits, release, err := s.checkpointSnapshot(ctx, key, head, false)
	if err != nil {
		writeDocumentCheckpointError(w, err)
		return
	}
	defer release()
	if actor.ID == "" {
		actor = read.Data.Viewer
	}
	clientID := r.Header.Get("X-Client-ID")
	if len(edits) > 0 {
		previous := edits[len(edits)-1]
		if previous.Actor.ID != actor.ID {
			writeError(w, http.StatusConflict, "Document checkpoint changed")
			return
		}
	}
	next, releaseDelta, err := s.applySnapshotDelta(ctx, body, input.SnapshotDelta, true)
	if err != nil {
		writeDocumentCheckpointError(w, err)
		return
	}
	defer releaseDelta()
	audit, _ := store.AuditRequestFrom(ctx)
	payload, err := json.Marshal(documentCheckpointPayload{
		Actor: actor, Audit: audit, ClientID: clientID,
		SnapshotKey: documentSnapshotVersions{document.Version, document.ContentVersion},
		Delta:       *input.SnapshotDelta, UpdateIDs: input.DocumentUpdateIDs,
		Proof: &documentCheckpointProof{
			BaseContent: body.baseContentDigest, BaseData: body.baseDataDigest,
			ContentBytes: len(next.content), RichBytes: len(next.data), WireContentBytes: next.contentWidth,
		},
	})
	if err != nil || len(payload) > store.MaxDocumentCheckpointBytes {
		writeError(w, http.StatusUnprocessableEntity, "Full document snapshot required")
		return
	}
	update, err := base64.StdEncoding.Strict().DecodeString(input.SnapshotDelta.StateUpdate)
	if err != nil {
		writeDocumentCheckpointError(w, errInvalidDocumentDelta)
		return
	}
	collaboration := store.DocumentCollaborationUpdate{DocumentID: firstNonEmpty(document.CollaborationID, document.ID), ClientID: clientID, Data: update}
	receipt, err := s.validateAndStageCheckpoint(ctx, read, key, body, next, edits, input.SnapshotDelta.StateUpdate, payload, collaboration)
	if err != nil {
		writeDocumentCheckpointError(w, err)
		return
	}
	key.receipt = receipt.Receipt
	s.cacheDocumentSnapshot(ctx, key, next)
	if s.realtime != nil {
		frame := encodeCollaborationFrame(collaborationUpdateFrame, collaboration.DocumentID, receipt.Receipt, collaboration.Data)
		s.realtime.broadcastDocument(workspace, collaboration.DocumentID, 0, realtimeSocketMessage{binary: true, data: frame})
		s.publishCollaborationEvent(workspace, "document.update", collaborationEventPayload{
			DocumentID: collaboration.DocumentID, ClientID: clientID, UpdateID: receipt.Receipt, Data: input.SnapshotDelta.StateUpdate,
		})
	}
	writeJSON(w, http.StatusAccepted, publicapi.DocumentSnapshotReceipt{Receipt: receipt.Receipt})
}

func writeDocumentCheckpointError(w http.ResponseWriter, err error) {
	switch {
	case store.MayHaveCommitted(err):
		writeUnconfirmed(w, err)
	case errors.Is(err, store.ErrDocumentCheckpointConflict), errors.Is(err, store.ErrConcurrentWrite):
		writeError(w, http.StatusConflict, "Document checkpoint changed")
	case errors.Is(err, errInvalidDocumentDelta), errors.Is(err, boundedcrdt.ErrInvalidUpdate):
		writeError(w, http.StatusUnprocessableEntity, "Full document snapshot required")
	case errors.Is(err, boundedcrdt.ErrInvalidState), errors.Is(err, store.ErrBoundedMetadataCoverage):
		writeError(w, http.StatusUnprocessableEntity, "Full document snapshot required")
	case errors.Is(err, store.ErrMetadataWorkBudget) && !isRetryableBusy(err):
		writeError(w, http.StatusUnprocessableEntity, "Full document snapshot required")
	default:
		writeDocumentBodyError(w, err)
	}
}

// checkpointSnapshot returns the effective projections and the ordered log.
func (s *server) checkpointSnapshot(ctx context.Context, key documentSnapshotKey, head store.DocumentCheckpoint, folding bool) (documentSnapshot, []documentCheckpointPayload, func(), error) {
	body, release, cached := s.documentSnapshots.get(key)
	var edits []documentCheckpointPayload
	releaseLog := func() {}
	if head.Receipt != "" {
		if head.Bytes < 1 || head.Bytes > store.MaxDocumentCheckpointReplayBytes || head.Sequence < 1 || head.Sequence > store.MaxDocumentCheckpointEdits {
			release()
			return documentSnapshot{}, nil, nil, store.ErrDocumentCheckpointConflict
		}
		var err error
		releaseLog, err = s.store.AdmitRequestBodyWork(ctx, int64(head.Bytes)*4+int64(head.Sequence)*1024)
		if err != nil {
			release()
			return documentSnapshot{}, nil, nil, err
		}
		err = s.store.WalkDocumentCheckpoints(ctx, head, func(raw []byte) error {
			var payload documentCheckpointPayload
			if err := json.Unmarshal(raw, &payload); err != nil {
				return err
			}
			if payload.SnapshotKey != (documentSnapshotVersions{key.version, key.contentVersion}) {
				return store.ErrDocumentCheckpointConflict
			}
			edits = append(edits, payload)
			return nil
		})
		if err != nil {
			release()
			releaseLog()
			return documentSnapshot{}, nil, nil, err
		}
	}
	stateOnly := folding && len(edits) > 0 && edits[len(edits)-1].Proof != nil && s.store.CanFoldPackedCheckpoint()
	if stateOnly && cached && body.inline {
		// The cached projections already include the edit. Conversion
		// also needs the exact installed fields for the baseline revision.
		release()
		s.documentSnapshots.forget(key)
		cached = false
	}
	if !cached {
		var err error
		body, release, err = s.loadDocumentSnapshot(ctx, key, stateOnly)
		if err != nil {
			releaseLog()
			return documentSnapshot{}, nil, nil, err
		}
		if len(edits) > 0 && !(stateOnly && (body.packed != nil || body.inline)) {
			replayed, closeReplay, err := s.replayCheckpointProjections(ctx, body, edits)
			release()
			if err != nil {
				releaseLog()
				return documentSnapshot{}, nil, nil, err
			}
			body, release = replayed, closeReplay
		} else if len(edits) == 0 {
			s.cacheDocumentSnapshot(ctx, key, body)
		}
	}
	if stateOnly && body.inline && body.inlineBase == nil {
		body.inlineBase = store.StreamInlineCheckpointBody(body.content, body.state, body.data)
	}
	if stateOnly && (body.packed != nil || body.inline) {
		body.content, body.data, body.pendingState = "", "", ""
		body.deriveProjections = true
		body.updateBytes = head.Bytes
	}
	return body, edits, func() {
		release()
		releaseLog()
	}, nil
}

type documentFold struct {
	done     chan struct{}
	receipt  string
	canceled bool
	err      error
}

func (f *documentFold) sharedResult(receipt string) bool {
	err := f.err
	if err == nil {
		return f.receipt == receipt
	}
	if store.MayHaveCommitted(err) || errors.Is(err, store.ErrDatabaseUnavailable) || store.IsDatabaseConnectionError(err) {
		return true
	}
	// A stale receipt can also carry the writer's busy marker.
	stale := errors.Is(err, store.ErrDocumentCheckpointConflict)
	if errors.Is(err, store.ErrDatabaseWriteBusy) && !stale {
		return true
	}
	// A canceled statement may return a driver error without the context error.
	if f.canceled || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return store.IsDatabaseError(err) || !(stale || errors.Is(err, store.ErrResourceAccessChanged) ||
		errors.Is(err, errConflict) || errors.Is(err, store.ErrConcurrentWrite))
}

type documentCheckpointBase struct {
	key           documentSnapshotKey
	collaboration string
}

func checkpointBaseForDocument(head store.DocumentCheckpoint, doc *domain.Document) documentCheckpointBase {
	return documentCheckpointBase{
		key:           documentSnapshotKey{head.Workspace, head.DocumentID, head.Receipt, doc.Version, doc.ContentVersion},
		collaboration: firstNonEmpty(doc.CollaborationID, doc.ID),
	}
}

func (s *server) foldDocumentCheckpoint(ctx context.Context, checkpoint store.DocumentCheckpoint) error {
	return s.foldDocumentCheckpointAt(ctx, checkpoint, nil)
}

func (s *server) foldDocumentCheckpointAt(ctx context.Context, checkpoint store.DocumentCheckpoint, base *documentCheckpointBase) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := checkpoint.Workspace + "\x00" + checkpoint.DocumentID
	fold := &documentFold{done: make(chan struct{}), receipt: checkpoint.Receipt, err: store.ErrDatabaseWriteBusy}
	for {
		active, waiting := s.documentFolds.LoadOrStore(key, fold)
		if !waiting {
			break
		}
		other := active.(*documentFold)
		select {
		case <-other.done:
			if other.sharedResult(checkpoint.Receipt) {
				return other.err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() {
		s.documentFolds.Delete(key)
		close(fold.done)
	}()
	fold.err = s.installDocumentCheckpoint(store.WithAuxiliaryWrite(ctx), checkpoint, base)
	fold.canceled = ctx.Err() != nil
	return fold.err
}

func (s *server) installDocumentCheckpoint(ctx context.Context, checkpoint store.DocumentCheckpoint, base *documentCheckpointBase) (err error) {
	err = s.writeDocumentCheckpoint(ctx, checkpoint, base, true)
	if errors.Is(err, store.ErrDocumentCheckpointNeedsBody) {
		err = s.writeDocumentCheckpoint(ctx, checkpoint, base, false)
	}
	return err
}

func (s *server) writeDocumentCheckpoint(ctx context.Context, checkpoint store.DocumentCheckpoint, base *documentCheckpointBase, stream bool) (err error) {
	start := time.Now()
	var load, replay, state, rich, install time.Duration
	defer func() {
		slog.DebugContext(ctx, "document checkpoint fold",
			"edits", checkpoint.Sequence, "load_ms", load.Seconds()*1000, "replay_ms", replay.Seconds()*1000,
			"state_ms", state.Seconds()*1000, "rich_ms", rich.Seconds()*1000, "install_ms", install.Seconds()*1000,
			"total_ms", time.Since(start).Seconds()*1000, "committed", err == nil)
	}()
	if !s.store.DocumentCheckpointRecoveryEnabled() {
		return store.ErrBoundedMetadataCoverage
	}
	original, search := ctx.Value(searchCheckpointAttemptKey{}).(string)
	fromDetail := base != nil
	if base == nil {
		// Snapshot search released its transaction before folding. The document
		// reader can recover the current header from SQL during installation.
		if !search {
			if err := s.ensureCurrentWorkspace(ctx, checkpoint.Workspace); err != nil {
				return err
			}
		}
		read, err := s.store.BeginDocumentRead(ctx, checkpoint.Workspace, "", nil, store.DocumentReadRequest{
			Ref: checkpoint.DocumentID, SkipProjects: true, AuthorizationOnly: true,
		})
		if err != nil {
			return err
		}
		if search && read.Data.Workspace.ID != original {
			read.Close()
			return store.ErrAuthForbidden
		}
		document, err := documentByID(&read.Data, checkpoint.DocumentID)
		if err != nil {
			read.Close()
			return store.ErrDocumentCheckpointConflict
		}
		current := checkpointBaseForDocument(checkpoint, document)
		read.Close()
		base = &current
	}
	key, collaborationID := base.key, base.collaboration
	load = time.Since(start)
	phase := time.Now()
	body, edits, release, err := s.checkpointSnapshot(ctx, key, checkpoint, stream)
	if (fromDetail || search) && stream && errors.Is(err, store.ErrDocumentCheckpointConflict) {
		// Streaming large inline bodies needs the exact installed generation.
		// If only the replica is behind, read the versioned SQL body once.
		// A changed receipt or base still invalidates the entire attempt.
		current, checkErr := s.store.DocumentCheckpoint(ctx, checkpoint.Workspace, checkpoint.DocumentID)
		if checkErr != nil {
			return checkErr
		}
		if current.Receipt == checkpoint.Receipt {
			body, edits, release, err = s.checkpointSnapshot(ctx, key, checkpoint, false)
		}
	}
	replay = time.Since(phase)
	if err != nil {
		return fmt.Errorf("replay document checkpoint: %w", err)
	}
	release = sync.OnceFunc(release)
	defer release()
	if len(edits) == 0 {
		return store.ErrDocumentCheckpointConflict
	}
	input := documentInput{
		ExpectedVersion: &key.version, ExpectedContentVersion: &key.contentVersion,
		Content: &body.content,
	}
	payload := edits[len(edits)-1]
	fold := documentCheckpointInstall{head: checkpoint, rich: body.data}
	if body.deriveProjections {
		phase = time.Now()
		engine, updateIDs, closeEngine, err := s.checkpointStateEngine(ctx, key, collaborationID, &body, edits, true)
		if err != nil {
			return fmt.Errorf("merge document checkpoint state: %w", err)
		}
		defer closeEngine()
		proof := *payload.Proof
		prefix, changed, streams, closeProjection, err := s.streamCheckpointProjections(ctx, engine, &proof)
		state = time.Since(phase)
		if err != nil {
			return fmt.Errorf("project document checkpoint: %w", err)
		}
		defer closeProjection()
		input.Content, input.DocumentUpdateIDs = &prefix, updateIDs
		fold.packed, fold.aliases = body.packed, body.aliasedRevisions
		fold.bodyChanged, fold.streams, fold.inline = changed, streams, body.inlineBase
		body.state = ""
	} else if body.updateBytes > 0 {
		phase = time.Now()
		encoded, updateIDs, closeState, err := s.mergeCheckpointUpdates(ctx, key, collaborationID, &body, edits, true)
		state = time.Since(phase)
		if err != nil {
			return fmt.Errorf("merge document checkpoint state: %w", err)
		}
		retained := int64(len(encoded)) + 8192
		stateRelease, err := s.store.AdmitRequestBodyWork(ctx, retained)
		closeState()
		if err != nil {
			return err
		}
		defer stateRelease()
		body.state, input.DocumentUpdateIDs = encoded, updateIDs
	}
	if body.state != "" {
		input.ContentState = &body.state
	}
	if body.data != "" && body.data != "null" {
		phase = time.Now()
		var releaseJSON func()
		input.ContentData, releaseJSON, err = s.decodeCheckpointRichData(ctx, body.data)
		rich = time.Since(phase)
		if err != nil {
			return err
		}
		defer releaseJSON()
	}
	// The writer needs the folded projections, not the replay buffers or
	// the editor's extra copy of the pending Yjs state.
	retained := int64(len(body.content)+len(body.data)) + 8192
	if body.updateBytes == 0 {
		retained += int64(len(body.state))
	}
	if !body.deriveProjections {
		closeBody, err := s.store.AdmitRequestBodyWork(ctx, retained)
		if err != nil {
			return err
		}
		defer closeBody()
	}
	body.pendingState = ""
	s.documentSnapshots.forget(key)
	if body.inlineBase == nil {
		release()
	}
	ctx = store.ContextWithActor(ctx, payload.Actor)
	ctx = store.WithAuditRequest(ctx, payload.Audit)
	ctx = store.ContextWithRealtimeClient(ctx, payload.ClientID)
	ctx = context.WithValue(ctx, authUserContextKey{}, payload.Actor)
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, checkpoint.Workspace)
	request, err := http.NewRequestWithContext(ctx, http.MethodPatch, "/api/documents", nil)
	if err != nil {
		return err
	}
	request.SetPathValue("id", checkpoint.DocumentID)
	phase = time.Now()
	// Pre-verification receipts use the full preimage. A verified rich
	// projection cannot contain mention nodes.
	if !body.deriveProjections && payload.Proof != nil && body.packed != nil && s.store.CanFoldPackedCheckpoint() {
		fold.packed = body.packed
		fold.aliases = body.aliasedRevisions
		fold.bodyChanged = body.baseDataDigest != body.dataDigest ||
			body.baseContentDigest != sha256.Sum256([]byte(body.content))
	}
	installed, err := s.applyDocumentUpdate(nil, request, input, &fold)
	install = time.Since(phase)
	if err != nil {
		return fmt.Errorf("install document checkpoint: %w", err)
	}
	s.documentSnapshots.forget(key)
	// The folded byte projections are already in memory. Keep them warm for
	// the next editor open or checkpoint, under the new installed versions.
	if !body.deriveProjections && !body.structuralEdit && installed.Content == body.content && installed.ContentState == body.state {
		body.updateBytes = 0
		body.deriveProjections = false
		body.baseContentDigest, body.baseDataDigest = sha256.Sum256([]byte(body.content)), body.dataDigest
		body.packed, body.inline, body.aliasedRevisions = nil, false, nil
		if fold.installed.Key != "" {
			body.packed, body.aliasedRevisions = &fold.installed, fold.installedAliases
		}
		body.currentRevision = len(installed.Revisions) != 0 &&
			installed.Revisions[0].Title == installed.Title && installed.Revisions[0].Content == installed.Content &&
			len(installed.Revisions[0].Offloaded) == 0
		s.cacheDocumentSnapshot(ctx, documentSnapshotKey{key.workspace, key.id, "", installed.Version, installed.ContentVersion}, body)
	}
	return nil
}

func (s *server) mergeCheckpointUpdates(ctx context.Context, key documentSnapshotKey, document string, body *documentSnapshot, edits []documentCheckpointPayload, folding bool) (string, []string, func(), error) {
	doc, covered, closeDoc, err := s.checkpointStateEngine(ctx, key, document, body, edits, folding)
	if err != nil {
		return "", nil, nil, err
	}
	state := body.pendingState
	if state == "" {
		state, err = doc.EncodeState()
		if err != nil {
			closeDoc()
			return "", nil, nil, err
		}
	}
	return state, covered, closeDoc, nil
}

func (s *server) checkpointStateEngine(ctx context.Context, key documentSnapshotKey, document string, body *documentSnapshot, edits []documentCheckpointPayload, folding bool) (*boundedcrdt.Doc, []string, func(), error) {
	var doc *boundedcrdt.Doc
	var closeDoc func()
	if folding {
		doc, closeDoc = s.documentValidator.take(ctx, key)
	}
	ok := false
	defer func() {
		if !ok && closeDoc != nil {
			closeDoc()
		}
	}()
	if doc == nil {
		limit := uint64(s.store.MetadataRecordBytesLimit() * 8)
		var err error
		doc, err = boundedcrdt.NewDoc(ctx, s.documentCRDTAdmission(ctx, limit))
		if err != nil {
			return nil, nil, nil, err
		}
		closeDoc = doc.Close
		if body.binaryState != nil {
			if err := doc.ApplyCompleteUpdate(body.binaryState); err != nil {
				return nil, nil, nil, err
			}
		}
		body.binaryState = nil
		if err := replayCheckpointState(doc, body.state, edits); err != nil {
			return nil, nil, nil, err
		}
	}
	var ids []string
	seen := map[string]bool{}
	for _, edit := range edits {
		for _, id := range edit.UpdateIDs {
			if !seen[id] && len(ids) < 128 {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	var covered []string
	if document != "" && len(ids) > 0 {
		releaseUpdates, err := s.store.AdmitRequestBodyWork(ctx, int64(len(ids))*10<<10)
		if err != nil {
			return nil, nil, nil, err
		}
		defer releaseUpdates()
		stored, err := s.store.DocumentCollaborationCheckpointUpdates(ctx, key.workspace, document, ids)
		if err != nil {
			return nil, nil, nil, err
		}
		// Only updates already represented by the checkpoint state may
		// disappear. Other socket updates stay available to later joins.
		for _, update := range stored {
			included, err := doc.CoversUpdate(update.Data)
			if err != nil {
				return nil, nil, nil, err
			}
			if included {
				covered = append(covered, update.ID)
			}
		}
	}
	ok = true
	return doc, covered, closeDoc, nil
}

func (s *server) flushDocumentCheckpointForRef(ctx context.Context, workspace, ref string) error {
	if !s.store.DocumentCheckpointRecoveryEnabled() || workspace == "" {
		return nil
	}
	for attempt := 0; ; attempt++ {
		checkpoint, err := s.store.DocumentCheckpointForRef(ctx, workspace, ref)
		if err != nil || checkpoint.Receipt == "" {
			return err
		}
		if attempt == 4 {
			return store.ErrDatabaseWriteBusy
		}
		// A fold can change the revision page without moving the policy epoch.
		if h, _ := ctx.Value(documentReadAuthorityKey{}).(*documentReadAuthority); h != nil && h.route == "history" && h.workspace == workspace && h.ref == ref && h.taken.CompareAndSwap(false, true) {
			h.read.Close()
		}
		err = s.foldDocumentCheckpoint(ctx, checkpoint)
		if err != nil && !errors.Is(err, store.ErrDocumentCheckpointConflict) && !errors.Is(err, errConflict) {
			return err
		}
	}
}

// Reconcile one document at a time before the consumer opens its own
// snapshot. Best-effort reads can use the installed snapshot when a fold
// is deferred or exceeds the reconciliation budget.
func (s *server) flushDocumentCheckpoints(ctx context.Context, workspace string, allowSnapshot bool) (err error) {
	if !s.store.DocumentCheckpointRecoveryEnabled() || workspace == "" {
		return nil
	}
	foldCtx := ctx
	if allowSnapshot {
		var cancel context.CancelFunc
		foldCtx, cancel = context.WithTimeout(ctx, documentCheckpointReadBudget)
		defer func() {
			if foldCtx.Err() != nil {
				err = ctx.Err()
			}
			cancel()
		}()
	}
	for after := ""; ; {
		id, err := s.store.NextWorkspaceDocumentCheckpoint(foldCtx, workspace, after)
		if err != nil || id == "" {
			return err
		}
		after = id
		head, err := s.store.DocumentCheckpoint(foldCtx, workspace, id)
		if err != nil {
			return err
		}
		if head.Receipt == "" || allowSnapshot && head.RetryAt > time.Now().UnixMilli() {
			continue
		}
		if err := s.flushDocumentCheckpointForRef(foldCtx, workspace, id); err != nil {
			if !allowSnapshot || ctx.Err() != nil {
				return err
			}
			if err := s.store.DeferDocumentCheckpoint(foldCtx, head, time.Now().Add(documentCheckpointRetry)); err != nil {
				return err
			}
		}
	}
}

func (s *server) runDocumentCheckpoints(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	defer s.documentSnapshots.releaseIdle(time.Now().Add(2 * time.Minute))
	defer s.documentValidator.releaseIdle(time.Now().Add(2 * time.Minute))
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.documentSnapshots.releaseIdle(now)
			s.documentValidator.releaseIdle(now)
			if err := s.store.RefreshDocumentCheckpointRollout(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "could not check document checkpoint writer rollout", "error", err)
			}
			checkpoint, err := s.drainDocumentCheckpoint(ctx, now)
			if s.telemetry != nil {
				if deferred, countErr := s.store.CountDeferredDocumentCheckpoints(ctx); countErr == nil {
					s.telemetry.SetDocumentCheckpointDeferred(deferred)
				}
			}
			if err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrDocumentCheckpointConflict) {
				slog.Warn("document checkpoint fold deferred", "workspace", checkpoint.Workspace, "document", checkpoint.DocumentID, "error", err)
			}
			if checkpoint.Receipt == "" && err == nil {
				drained, err := s.store.StopDocumentCheckpointRecoveryIfDrained(ctx)
				if err != nil {
					slog.WarnContext(ctx, "could not check document checkpoint drain", "error", err)
				}
				if drained {
					return
				}
			}
		}
	}
}

func (s *server) drainDocumentCheckpoint(ctx context.Context, now time.Time) (store.DocumentCheckpoint, error) {
	checkpoint, err := s.store.NextDocumentCheckpoint(ctx, now, now.Add(-documentCheckpointIdle), now.Add(-documentCheckpointAge))
	if err != nil || checkpoint.Receipt == "" {
		return checkpoint, err
	}
	err = s.foldDocumentCheckpoint(ctx, checkpoint)
	if err != nil && ctx.Err() == nil {
		err = errors.Join(err, s.store.DeferDocumentCheckpoint(ctx, checkpoint, now.Add(documentCheckpointRetry)))
	}
	return checkpoint, err
}
