package main

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/boundedcrdt"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type unjoinedDocumentFileCardKey struct{}

type documentBodyFileCard struct {
	attrs   map[string]any
	prepend bool
}

func (card *documentBodyFileCard) node() map[string]any {
	return map[string]any{"type": "file", "attrs": card.attrs}
}

func (card *documentBodyFileCard) unjoinedInput(document domain.Document) documentInput {
	block := renderDocumentBlock(card.node())
	content := appendIssueEmbedMarkdown(document.Content, block)
	if card.prepend {
		content = block + "\n"
		if strings.TrimSpace(document.Content) != "" {
			content += "\n" + document.Content
		}
	}
	if document.ContentData == nil && strings.TrimSpace(document.Content) != "" {
		// Keep Markdown-only bodies intact. The editor parses the file directive on open.
		return documentInput{Content: &content}
	}
	rich := maps.Clone(document.ContentData)
	if rich == nil {
		rich = map[string]any{"type": "doc"}
	}
	children := slices.Clone(documentChildren(rich))
	index := len(children)
	if card.prepend {
		index = 0
	}
	rich["content"] = slices.Insert(children, index, any(card.node()))
	return documentInput{Content: &content, ContentData: rich}
}

func (s *server) insertDocumentFileCard(r *http.Request, record string, card *documentBodyFileCard) error {
	ctx := r.Context()
	var err error
	for range 3 {
		err = s.insertDocumentFileCardOnce(r, record, card)
		if ctx.Err() != nil || !errors.Is(err, store.ErrDocumentBodyGeneration) &&
			!errors.Is(err, store.ErrResourceAccessChanged) && !errors.Is(err, store.ErrDocumentCheckpointConflict) {
			break
		}
	}
	return err
}

func (s *server) insertDocumentFileCardOnce(r *http.Request, record string, card *documentBodyFileCard) error {
	ctx := r.Context()
	releaseSeed, err := s.store.AdmitRequestBodyWork(ctx, store.MaxDocumentBodySeedBytes)
	if err != nil {
		return err
	}
	generation, err := s.store.DocumentBodyGenerationForRef(ctx, workspaceKey(r), record)
	if err != nil {
		releaseSeed()
		return err
	}
	if generation.RecordID == "" {
		releaseSeed()
		// The document writer fences this against registration of a socket editor.
		request := r.WithContext(context.WithValue(ctx, unjoinedDocumentFileCardKey{}, card))
		request.SetPathValue("id", record)
		_, err := s.applyDocumentUpdate(nil, request, documentInput{}, nil)
		return err
	}
	defer releaseSeed()
	workspace := generation.Workspace
	epoch, err := s.store.DocumentBodySocketEpoch(ctx, workspace)
	if err != nil {
		return err
	}
	document, err := s.editableAttachmentDocument(r, workspace, record)
	if err != nil {
		return err
	}
	engine, err := boundedcrdt.NewDoc(ctx, s.documentBodyAdmission(ctx))
	if err != nil {
		return err
	}
	defer engine.Close()
	loaded, err := s.loadDocumentFileCardBase(ctx, generation, engine)
	if err != nil {
		return err
	}
	if !loaded {
		// A joined editor can omit the seed and send it with its first edit.
		// Until then only an empty body has a safe origin for an insertion.
		base, err := s.store.BeginDocumentCheckpointBase(ctx, workspace, record, document.Version, document.ContentVersion, false)
		if err != nil {
			return err
		}
		empty := strings.TrimSpace(base.Content) == "" && (base.Data == "" || base.Data == "null")
		base.Close()
		if !empty {
			return store.ErrDocumentBodyGeneration
		}
	}
	data, err := engine.InsertDocumentBlock("file", card.attrs, card.prepend)
	if err != nil {
		return err
	}
	update := store.DocumentCollaborationUpdate{ID: newCollaborationID(), DocumentID: generation.CollaborationID, Data: data, CreatedAt: time.Now().UTC()}
	created, err := s.store.AppendDocumentBodyDelta(ctx, workspace, record, authUser(r).ID, epoch, update)
	if err == nil && created {
		frame := encodeCollaborationFrame(collaborationUpdateFrame, update.DocumentID, update.ID, data)
		s.broadcastDocumentBodyDelta(workspace, update, realtimeSocketMessage{binary: true, data: frame, documentID: update.DocumentID})
	}
	return err
}

// Read the same base and pending updates open editors have before picking an insertion anchor.
func (s *server) loadDocumentFileCardBase(ctx context.Context, generation store.DocumentBodyGeneration, engine *boundedcrdt.Doc) (bool, error) {
	var cursor store.CollaborationRecoveryCursor
	loaded := false
	for range 64 {
		more, err := func() (bool, error) {
			release, err := s.store.AdmitRequestBodyWork(ctx, 16<<20)
			if err != nil {
				return false, err
			}
			defer release()
			page, err := s.store.ReadCollaborationRecoveryPage(ctx, generation.Workspace, generation.CollaborationID, "", generation.RecordID, cursor, 4<<20)
			if err != nil {
				return false, err
			}
			if page.Conflict {
				return false, store.ErrDocumentBodyGeneration
			}
			switch {
			case page.ContentState != "":
				loaded = true
				err = engine.ApplyState(page.ContentState)
			case !cursor.Started && len(generation.Seed) != 0:
				loaded = true
				err = engine.ApplyUpdate(generation.Seed)
			}
			if err != nil {
				return false, err
			}
			for _, update := range page.Updates {
				loaded = true
				if err := engine.ApplyUpdate(update.Data); err != nil {
					return false, err
				}
			}
			cursor = page.Cursor
			return page.More, nil
		}()
		if err != nil {
			return false, err
		}
		if !more {
			if pending, err := engine.HasPending(); err != nil || pending {
				if err == nil {
					err = store.ErrDocumentBodyGeneration
				}
				return false, err
			}
			return loaded, nil
		}
	}
	return false, store.ErrMetadataWorkBudget
}
