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

func (s *server) foldDocumentBody(ctx context.Context, head store.DocumentBodyDeltaHead) error {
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
	if err := s.ensureCurrentWorkspace(ctx, head.Workspace); err != nil {
		return err
	}
	read, err := s.store.BeginDocumentDetailRead(ctx, head.Workspace, "", nil, store.DocumentReadRequest{
		Ref: head.RecordID, SkipProjects: true, AuthorizationOnly: true,
	})
	if err != nil {
		return err
	}
	current, err := documentByID(&read.Data, head.RecordID)
	if err != nil || firstNonEmpty(current.CollaborationID, current.ID) != head.CollaborationID {
		read.Close()
		ids := make([]string, 0, len(receipts))
		for _, receipt := range receipts {
			ids = append(ids, receipt.ID)
		}
		return s.store.CompleteDocumentBodyDeltas(ctx, head, ids)
	}
	version, contentVersion := current.Version, current.ContentVersion
	read.Close()
	base, err := s.store.BeginDocumentCheckpointBase(ctx, head.Workspace, head.RecordID, version, contentVersion, false)
	if err != nil {
		return err
	}
	defer base.Close()
	engine, err := boundedcrdt.NewDoc(ctx, s.documentBodyAdmission(ctx))
	if err != nil {
		return err
	}
	defer engine.Close()
	var seed []byte
	if base.State == "" && len(base.BinaryState) == 0 {
		generation, err := s.store.DocumentBodyGenerationForRef(ctx, head.Workspace, head.RecordID)
		if err != nil {
			return err
		}
		if generation.CollaborationID == head.CollaborationID {
			seed = generation.Seed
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
		ctx = store.ContextWithActor(ctx, actor)
		ctx = context.WithValue(ctx, authUserContextKey{}, actor)
	}
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, head.Workspace)
	ctx = context.WithValue(ctx, documentBodyFoldKey{}, documentBodyFold{
		first: first.CreatedAt, last: last.CreatedAt, collaboration: head.CollaborationID, authors: authors,
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPatch, "/api/documents", nil)
	if err != nil {
		return err
	}
	request.SetPathValue("id", head.RecordID)
	input := documentInput{Content: &content, ContentState: &state, ContentData: rich, ExpectedVersion: &version, ExpectedContentVersion: &contentVersion}
	if _, err := s.applyDocumentUpdate(nil, request, input, nil); err != nil {
		return err
	}
	return s.store.CompleteDocumentBodyDeltas(ctx, head, ids)
}
