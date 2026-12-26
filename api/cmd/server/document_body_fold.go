package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"flow/api/internal/boundedcrdt"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type documentBodyFoldKey struct{}

const documentBodyFoldBatch = 512

type documentBodyFold struct {
	first, last   time.Time
	collaboration string
	authors       []string
	scoped        bool
}

func (s *server) runDocumentBodyFolds(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if err := s.foldDueDocumentBodies(ctx, now); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "scan pending document body updates", "error", err)
			}
		}
	}
}

func (s *server) foldDueDocumentBodies(ctx context.Context, now time.Time) error {
	heads, err := s.store.DueDocumentBodyDeltas(ctx, now.Add(-2*time.Second), now.Add(-15*time.Second))
	if err != nil {
		return err
	}
	for _, head := range heads {
		fold, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := s.foldDocumentBody(fold, head)
		cancel()
		if err != nil && !errors.Is(err, errConflict) && ctx.Err() == nil {
			slog.WarnContext(ctx, "compact document body updates", "document", head.RecordID, "error", err)
		}
	}
	return ctx.Err()
}

func (s *server) respondRestore(w http.ResponseWriter, r *http.Request, err error, restored any) {
	if doc, ok := restored.(domain.Document); ok && err == nil {
		ctx, cancel := context.WithTimeout(s.workerContext(), 2*time.Second)
		defer cancel()
		ctx, closeOutputs := beginMetadataOutputReads(ctx)
		defer closeOutputs()
		head := store.DocumentBodyDeltaHead{Workspace: firstNonEmpty(workspaceKey(r), s.store.DefaultWorkspaceKey()), RecordID: doc.ID, CollaborationID: firstNonEmpty(doc.CollaborationID, doc.ID)}
		_ = s.foldDocumentBody(ctx, head, &doc) // The sweep retries unfinished edits.
		restored = doc
	}
	respondMutation(w, err, http.StatusOK, restored)
}

func (s *server) foldDocumentBody(ctx context.Context, head store.DocumentBodyDeltaHead, restored ...*domain.Document) error {
	if s.store.DocumentCheckpointRecoveryEnabled() {
		checkpoint, err := s.store.DocumentCheckpoint(ctx, head.Workspace, head.RecordID)
		if err != nil {
			return err
		}
		if checkpoint.Receipt != "" {
			if err := s.foldDocumentCheckpoint(ctx, checkpoint); err != nil {
				return err
			}
		}
	}
	receipts, err := s.store.DocumentBodyDeltaReceipts(ctx, head)
	if err != nil || len(receipts) == 0 {
		return err
	}
	current, err := s.documentBodyHead(ctx, head.Workspace, head.RecordID, "", nil)
	if err != nil {
		return err
	}
	if current.collaboration == "" {
		return s.store.ParkDocumentBodyDeltas(ctx, head, receipts[0])
	}
	if current.collaboration != head.CollaborationID {
		ids := make([]string, 0, len(receipts))
		for _, receipt := range receipts {
			ids = append(ids, receipt.ID)
		}
		return s.store.CompleteDocumentBodyDeltas(ctx, head, ids)
	}
	version, contentVersion := current.version, current.contentVersion
	base, err := s.store.BeginDocumentCheckpointBase(ctx, head.Workspace, head.RecordID, version, contentVersion, false)
	if errors.Is(err, sql.ErrNoRows) {
		// A collection can move inline after the socket accepted the update.
		read, readErr := s.store.BeginDocumentDetailRead(ctx, head.Workspace, "", nil, store.DocumentReadRequest{Ref: head.RecordID, SkipProjects: true, ReadOnly: true})
		if readErr != nil {
			return readErr
		}
		defer read.Close()
		doc, readErr := documentByID(&read.Data, head.RecordID)
		if readErr != nil || doc.ID != head.RecordID || doc.Version != version || doc.ContentVersion != contentVersion || firstNonEmpty(doc.CollaborationID, doc.ID) != head.CollaborationID {
			return errConflict
		}
		base = &store.DocumentCheckpointBase{State: doc.ContentState}
	} else if err != nil {
		return err
	} else {
		defer base.Close()
	}
	engine, err := boundedcrdt.NewDoc(ctx, s.documentBodyAdmission(ctx))
	if err != nil {
		return err
	}
	defer engine.Close()
	var seed []byte
	if base.State == "" && len(base.BinaryState) == 0 {
		seed, err = s.store.DocumentBodyFoldSeed(ctx, head)
		if err != nil {
			return err
		}
	}
	if err := applyDocumentBodyBase(engine, base, seed); err != nil {
		return err
	}
	nominated := make(map[string]store.DocumentBodyDeltaReceipt, len(receipts))
	for _, receipt := range receipts {
		nominated[receipt.ID] = receipt
	}
	ids := make([]string, 0, min(len(receipts), documentBodyFoldBatch))
	var first, last store.DocumentBodyDeltaReceipt
	var authors []string
	errFoldBatch := errors.New("document body fold batch complete")
	err = s.store.WalkDocumentUpdates(ctx, head.Workspace, head.CollaborationID, func(update store.DocumentCollaborationUpdate) error {
		receipt, selected := nominated[update.ID]
		if !selected {
			return nil
		}
		if len(ids) >= documentBodyFoldBatch {
			pending, err := engine.HasPending()
			if err != nil {
				return err
			}
			if !pending {
				return errFoldBatch
			}
		}
		ids = append(ids, update.ID)
		covered, err := engine.CoversUpdate(update.Data)
		if err != nil || covered {
			return err
		}
		if err := engine.ApplyUpdate(update.Data); err != nil {
			return err
		}
		if first.ID == "" {
			first = receipt
		}
		last = receipt
		authors = appendUnique(authors, receipt.ActorID)
		return nil
	})
	if err != nil && !errors.Is(err, errFoldBatch) {
		return err
	}
	if last.ID == "" {
		return s.store.CompleteDocumentBodyDeltas(ctx, head, ids)
	}
	if pending, err := engine.HasPending(); err != nil || pending {
		// A reconnect may supply the dependency for a durable out-of-order edit.
		return err
	}
	rich, err := engine.DocumentJSON()
	if err != nil {
		return err
	}
	state, err := engine.EncodeState()
	if err != nil {
		return err
	}
	releaseMarkdown, err := s.store.AdmitRequestBodyWork(ctx, int64(len(state))*4+4096)
	if err != nil {
		return err
	}
	defer releaseMarkdown()
	content := documentBodyMarkdown(rich)
	// Development profile edits live in workspace metadata. Let the mutation
	// read its current viewer so a queued fold cannot write back an old profile.
	if !s.authDisabled {
		actor, err := s.store.UserByID(ctx, last.ActorID)
		if errors.Is(err, sql.ErrNoRows) {
			actor, err = domain.User{ID: last.ActorID}, nil
		}
		if err != nil {
			return err
		}
		ctx = store.WithDocumentFoldActor(ctx, head, actor)
		ctx = context.WithValue(ctx, authUserContextKey{}, actor)
	}
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, head.Workspace)
	fold := documentBodyFold{
		first: first.CreatedAt, last: last.CreatedAt, collaboration: head.CollaborationID, authors: authors,
	}
	ctx = context.WithValue(ctx, documentBodyFoldKey{}, fold)
	request, err := http.NewRequestWithContext(ctx, http.MethodPatch, "/api/documents", nil)
	if err != nil {
		return err
	}
	request.SetPathValue("id", head.RecordID)
	input := documentInput{Content: &content, ContentState: &state, ContentData: rich, ExpectedVersion: &version, ExpectedContentVersion: &contentVersion}
	var updated domain.Document
	point := s.store.DocumentPointSaveEnabled()
	if point {
		updated, err = s.applyDocumentUpdate(nil, request, input, nil)
	}
	if !point || errors.Is(err, store.ErrDocumentSaveInline) && !store.MayHaveCommitted(err) {
		// The scoped writer has no save snapshot for author attribution.
		if !s.authDisabled {
			if erased, err := s.store.ErasedFromWorkspace(ctx, current.workspaceID, last.ActorID); err != nil {
				return err
			} else if erased {
				actor := domain.DeletedUserIdentity(last.ActorID)
				ctx = store.WithDocumentFoldActor(ctx, head, actor)
				ctx = context.WithValue(ctx, authUserContextKey{}, actor)
			}
			ctx = store.WithExpectedAuthzEpoch(ctx, current.epoch)
		}
		fold.scoped = true
		request = request.WithContext(context.WithValue(ctx, documentBodyFoldKey{}, fold))
		updated, err = s.applyDocumentUpdate(nil, request, input, nil)
	}
	if err != nil {
		return err
	}
	if len(restored) != 0 && current.version == restored[0].Version {
		*restored[0] = updated
	}
	return s.store.CompleteDocumentBodyDeltas(ctx, head, ids)
}
