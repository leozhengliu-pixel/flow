package store

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

const packedFullDocumentMin = 8 << 20

type largeFullDocumentSaveKey struct{}

func (d *sqlDatabase) canPackFullDocument() bool {
	return d != nil && d.dialect == "sqlite" && d.journalReady.Load() && d.searchMaxChars > 0 &&
		(d.documentCheckpointRollout.Load() || d.legacyDocumentPacking.Load())
}

func oversizedDocumentUpdate(eventType string, payload json.RawMessage) bool {
	return eventType == "document.updated" && len(payload) > domain.MaxRealtimeLivePayloadBytes
}

// The callback already ran on the full document. Pack only its distinct
// bodies and keep the same current-revision alias as the inline writer.
func (p *legacyMetadataWritePlan) writePackedFullDocumentRow(ctx context.Context, row *legacyMetadataWriteRow, order int) error {
	owner := &ResourceRead{store: p.store}
	defer owner.Close()
	value, err := cycleScheduleNativeValue(ctx, owner, row.next)
	if err != nil {
		return err
	}
	compacted, err := p.writePackedFullDocument(ctx, owner, value.Interface().(domain.Document), row.id, order)
	if err != nil {
		return err
	}
	if compacted != nil {
		// Publish history references so later saves load only the editable body.
		row.next, err = p.frames.writeAggregateNode(legacyDiscussionNativeDelta{
			base: row.next, changed: map[string]reflect.Value{"Revisions": reflect.ValueOf(compacted)},
		}, 0)
		if err != nil {
			return err
		}
		p.documentHistoryChanged = true
	}
	return nil
}

func (p *legacyMetadataWritePlan) writePackedFullDocument(ctx context.Context, owner *ResourceRead, doc domain.Document, id string, order int) ([]domain.DocumentRevision, error) {
	ref, err := p.packFullDocumentBody(ctx, doc.Content, doc.ContentState, doc.ContentData, 0)
	if err != nil {
		return nil, err
	}
	if err := owner.reserve(ctx, uint64(len(doc.Revisions))*2048+128<<10); err != nil {
		return nil, err
	}
	var revisions []json.RawMessage
	if doc.Revisions != nil {
		revisions = make([]json.RawMessage, 0, len(doc.Revisions))
	}
	var compacted []domain.DocumentRevision
	var revisionBytes uint64
	for i, revision := range doc.Revisions {
		var encoded []byte
		hasBody := revision.Content != "" || revision.ContentState != "" || len(revision.ContentData) != 0
		loaded := hasBody || len(revision.Offloaded) == 0
		sameRich := len(revision.ContentData) == 0 && len(doc.ContentData) == 0 || reflect.DeepEqual(revision.ContentData, doc.ContentData)
		if loaded && revision.Content == doc.Content && revision.ContentState == doc.ContentState && sameRich {
			revision.Content, revision.ContentState, revision.ContentData, revision.Offloaded = "", "", nil, nil
			encoded, err = encodeRetainedMetadataRecord(ctx, owner, reflect.ValueOf(struct {
				domain.DocumentRevision
				Content string            `json:"content,omitempty"`
				Ref     map[string]string `json:"_offloaded"`
			}{DocumentRevision: revision, Ref: map[string]string{"body": "document"}}))
		} else {
			priorRef := len(revision.Offloaded) != 0
			if hasBody {
				revision.Offloaded = nil
			}
			if i > 0 && hasBody {
				body, err := p.packFullDocumentBody(ctx, revision.Content, revision.ContentState, revision.ContentData, revisionOffloadMinBytes)
				if err != nil {
					return nil, err
				}
				if body.Key != "" {
					revision.Content, revision.ContentState, revision.ContentData = "", "", nil
					revision.Offloaded = domain.OffloadedContent{"body": body}
				}
			}
			if hasBody && (priorRef || len(revision.Offloaded) != 0) {
				if compacted == nil {
					compacted = slices.Clone(doc.Revisions)
				}
				compacted[i] = revision
			}
			encoded, err = encodeRetainedMetadataRecord(ctx, owner, reflect.ValueOf(revision))
		}
		if err != nil {
			return nil, err
		}
		revisionBytes += uint64(len(encoded))
		revisions = append(revisions, encoded)
	}
	// Header assembly and the SQL bind copy retain only the search prefix
	// and the revision headers alongside the callback image.
	header := doc
	header.Content = capSearchText(header.Content, p.tx.database.searchMaxChars)
	header.ContentState, header.ContentData, header.Revisions = "", nil, nil
	headerWork, err := metadataRecordEncodingWork(ctx, reflect.ValueOf(header))
	if err != nil {
		return nil, err
	}
	if err := owner.reserve(ctx, uint64(headerWork)+revisionBytes*6+128<<10); err != nil {
		return nil, err
	}
	stored, err := packedDocumentRow(header, ref, revisions, p.tx.database.searchMaxChars)
	if err != nil {
		return nil, err
	}
	return compacted, writeMetadataRecordRow(ctx, p.tx, p.workspace, metadataRecordKey{"documents", id}, metadataRecord{data: stored, order: order}, nil)
}

func (p *legacyMetadataWritePlan) packFullDocumentBody(ctx context.Context, content, state string, rich map[string]any, minBytes int) (domain.ContentRef, error) {
	owner := &ResourceRead{store: p.store}
	defer owner.Close()
	fields := make(map[string]json.RawMessage, 3)
	var width uint64
	for i, value := range []any{content, state, rich} {
		if i == 1 && state == "" || i == 2 && len(rich) == 0 {
			continue
		}
		encoded, release, err := p.store.encodeMetadataMutationPayload(ctx, value)
		if err != nil {
			return domain.ContentRef{}, err
		}
		owner.release = append(owner.release, release)
		if bytes.Contains(encoded, jsonNULEscape) {
			if err := owner.reserve(ctx, uint64(len(encoded))); err != nil {
				return domain.ContentRef{}, err
			}
			encoded = StripJSONNUL(encoded)
		}
		fields[revisionBodyFields[i]] = encoded
		width += uint64(len(encoded))
	}
	if width < uint64(minBytes) {
		return domain.ContentRef{}, nil
	}
	// Admit the base64 decode, chunk-key maps, manifests and SQL arguments
	// for one body. The chunk writer reuses chunks already in metadata_blobs.
	if err := owner.reserve(ctx, uint64(len(state))+(width/packedDocumentMinCut+3)*2048+1<<20); err != nil {
		return domain.ContentRef{}, err
	}
	return writePackedDocumentBody(ctx, p.tx, p.workspace, fields)
}
