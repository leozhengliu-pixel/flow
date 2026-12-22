package main

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"flow/api/internal/boundedcrdt"
	"flow/api/internal/store"
)

type documentBodySocketAccess struct {
	recordID, actorID, epoch string
	canEdit, registered      bool
}

// The caller holds the hub lock.
func (client *realtimeSocketClient) hasDocumentBodyAccess(id string) bool {
	access := client.documentAccess[id]
	return access != nil && access.body.recordID != ""
}

func (s *server) documentBodyAccess(ctx context.Context, client *realtimeSocketClient, id string) (documentBodySocketAccess, error) {
	access, err := s.resolveDocumentBodyAccess(ctx, client, id)
	if errors.Is(err, store.ErrResourceAccessChanged) && ctx.Err() == nil {
		return s.resolveDocumentBodyAccess(ctx, client, id)
	}
	return access, err
}

func (s *server) resolveDocumentBodyAccess(ctx context.Context, client *realtimeSocketClient, id string) (documentBodySocketAccess, error) {
	hub := s.realtime
	epoch, err := s.store.DocumentBodySocketEpoch(ctx, client.workspace)
	if err != nil {
		return documentBodySocketAccess{}, err
	}
	hub.mu.Lock()
	access := client.documentAccess[id]
	if access == nil || client.credentialRevoked || access.body.recordID == "" {
		hub.mu.Unlock()
		return documentBodySocketAccess{}, store.ErrAuthForbidden
	}
	checked, body := access.checkedAt, access.body
	write := access.canEdit
	hub.mu.Unlock()
	if body.epoch == epoch && !checked.IsZero() {
		body.canEdit = write
		return body, nil
	}
	if client.checkCredential != nil {
		valid, err := client.checkCredential()
		if databaseReadUnavailable(err) {
			return documentBodySocketAccess{}, err
		}
		if !valid {
			hub.revokeSocketCredential(client)
			return documentBodySocketAccess{}, store.ErrAuthForbidden
		}
	}
	var role string
	var conflict bool
	if client.checkBodyRole != nil {
		role, conflict, err = client.checkBodyRole(ctx, body.recordID, id)
	} else {
		if err := s.ensureCurrentWorkspace(ctx, client.workspace); err != nil {
			return documentBodySocketAccess{}, err
		}
		role, conflict, err = client.checkDocument(id)
	}
	if errors.Is(err, store.ErrResourceAccessChanged) {
		return documentBodySocketAccess{}, store.ErrResourceAccessChanged
	}
	denied := errors.Is(err, errNotFound) || errors.Is(err, store.ErrAuthForbidden) || err == nil && role == "none"
	if err != nil && !denied {
		return documentBodySocketAccess{}, err
	}
	// The role read can report forbidden when its policy snapshot goes stale.
	// Fence denials too, so unrelated concurrent writes do not revoke access.
	if err := s.validateDocumentBodyEpoch(ctx, client.workspace, epoch); err != nil {
		return documentBodySocketAccess{}, err
	}
	if conflict {
		sendSocketJSON(client, map[string]any{"type": "document.conflict", "documentId": id})
		return documentBodySocketAccess{}, store.ErrDocumentBodyGeneration
	}
	if denied {
		hub.revokeDocument(client, id, "")
		return documentBodySocketAccess{}, store.ErrAuthForbidden
	}
	body.canEdit, body.epoch = canEditDocument(role), epoch
	rejoin := body.canEdit && !body.registered
	if rejoin {
		// The viewer can now submit the seed if this generation has no state.
		body.canEdit = false
	}
	hub.mu.Lock()
	if client.documentAccess[id] != access || client.credentialRevoked || access.checkedAt != checked {
		hub.mu.Unlock()
		return documentBodySocketAccess{}, store.ErrResourceAccessChanged
	}
	changed := access.canEdit != body.canEdit
	access.body, access.canEdit, access.checkedAt = body, body.canEdit, time.Now()
	hub.mu.Unlock()
	if rejoin {
		sendSocketJSON(client, map[string]any{"type": "document.rejoin", "documentId": id})
	} else if changed {
		sendSocketJSON(client, map[string]any{"type": "document.access", "documentId": id, "readOnly": !body.canEdit})
	}
	return body, nil
}

func (s *server) validateDocumentBodyEpoch(ctx context.Context, workspace, expected string) error {
	current, err := s.store.DocumentBodySocketEpoch(ctx, workspace)
	if err == nil && current != expected {
		return store.ErrResourceAccessChanged
	}
	return err
}

func (s *server) handleDocumentBodyDelta(r *http.Request, client *realtimeSocketClient, id, updateID string, payload []byte) error {
	started := time.Now()
	if len(updateID) > 191 || !strings.HasPrefix(updateID, "collab_") {
		return errors.New("invalid collaboration update id")
	}
	ctx := r.Context()
	access, err := s.documentBodyAccess(ctx, client, id)
	if errors.Is(err, store.ErrAuthForbidden) || errors.Is(err, store.ErrDocumentBodyGeneration) {
		return nil
	}
	if err != nil {
		return err
	}
	if !access.canEdit {
		sendSocketJSON(client, map[string]any{"type": "document.readonly", "documentId": id})
		return nil
	}
	// Decode before committing, so a malformed frame cannot poison recovery or
	// prevent later updates from being compacted.
	mentionAttrs, err := boundedcrdt.ValidateDocumentUpdate(ctx, func(bytes uint64) (func(), error) {
		return acquireRealtimeWork(ctx, client.budget, int64(bytes))
	}, payload)
	if err != nil {
		return err
	}
	if mentionAttrs {
		if err := s.refuseFormerMemberCollaborationUpdate(r, client, id, payload); err != nil {
			return err
		}
	}
	update := store.DocumentCollaborationUpdate{ID: updateID, DocumentID: id, ClientID: client.clientID, Data: payload, CreatedAt: time.Now().UTC()}
	if credential, ok := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential); ok && credential.sessionToken != "" {
		ctx = store.WithDocumentBodySession(ctx, credential.sessionToken)
	}
	created, err := s.store.AppendDocumentBodyDelta(ctx, client.workspace, access.recordID, access.actorID, access.epoch, update)
	if errors.Is(err, store.ErrAuthExpired) {
		s.realtime.revokeSocketCredential(client)
		return nil
	}
	if errors.Is(err, store.ErrDocumentBodyGeneration) {
		sendSocketJSON(client, map[string]any{"type": "document.conflict", "documentId": id})
		return nil
	}
	if err != nil {
		return err
	}
	message := realtimeSocketMessage{binary: true, documentID: id, data: encodeCollaborationFrame(collaborationUpdateFrame, id, updateID, payload),
		bodyAckSocket: client.id, bodyReceived: started}
	if !created {
		client.enqueue(message, false)
		return nil
	}
	s.broadcastDocumentBodyDelta(client.workspace, update, message)
	return nil
}

func (s *server) broadcastDocumentBodyDelta(workspace string, update store.DocumentCollaborationUpdate, message realtimeSocketMessage) {
	s.realtime.broadcastDocument(workspace, update.DocumentID, 0, message)
	s.publishCollaborationEvent(workspace, "document.update", collaborationEventPayload{
		DocumentID: update.DocumentID, ClientID: update.ClientID, UpdateID: update.ID, Data: base64.StdEncoding.EncodeToString(update.Data),
	})
}

func (s *server) documentBodyAdmission(ctx context.Context) boundedcrdt.Admission {
	return func(bytes uint64) (func(), error) {
		return s.store.AdmitRequestBodyWork(ctx, int64(bytes))
	}
}
