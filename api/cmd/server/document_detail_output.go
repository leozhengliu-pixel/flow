package main

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) streamDocumentDetail(r *http.Request) bool {
	_, signed := requestedFileURLLifetime(r)
	return !signed && documentPointRead(r) && s.store.DocumentCheckpointsAvailable()
}

func (s *server) writeDocumentDetail(w http.ResponseWriter, r *http.Request, workspace string, doc domain.Document, validate func() error) {
	if err := s.streamDocumentResponse(w, r, workspace, doc, validate); err != nil && !s.writePolicyMoved(w, r, &err) {
		writeSyncError(w, err)
	}
}

// Return a failed pre-header check after releasing both output reservations.
// A synchronous retry can then reserve its own buffers.
func (s *server) streamDocumentResponse(w http.ResponseWriter, r *http.Request, workspace string, doc domain.Document, validate func() error) error {
	if err := prepareJSONOutput(w, doc); err != nil {
		return nil
	}
	ctx := r.Context()
	closeOutput, err := s.store.AdmitRequestBodyWork(ctx, 256<<10)
	if err != nil {
		writeSyncError(w, err)
		return nil
	}
	defer closeOutput()
	// Admit one reusable revision buffer before committing the status.
	var versionSize int
	for _, revision := range doc.Revisions {
		size := revision.Offloaded["body"].Size
		if size < 0 {
			writeSyncError(w, store.ErrMetadataWorkBudget)
			return nil
		}
		versionSize = max(versionSize, size)
	}
	var versionBody []byte
	if versionSize > 0 {
		if versionSize > s.store.DocumentRevisionWireBytesLimit() {
			writeSyncError(w, store.ErrMetadataWorkBudget)
			return nil
		}
		release, err := s.store.AdmitRequestBodyWork(ctx, int64(versionSize))
		if err != nil {
			writeSyncError(w, err)
			return nil
		}
		defer release()
		versionBody = make([]byte, versionSize)
	}
	if err := validate(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	out := bufio.NewWriterSize(w, 64<<10)
	value := reflect.ValueOf(doc)
	err = encodeHydratedStructFields(ctx, out, value, streamPlanFor(value.Type()), 0,
		func(ctx context.Context, out *bufio.Writer, field streamField, value reflect.Value, depth int) error {
			if string(field.key) != `"revisions":` || value.IsNil() {
				return encodeHydratedJSON(ctx, out, value, depth)
			}
			out.WriteByte('[')
			for i, revision := range doc.Revisions {
				if i > 0 {
					out.WriteByte(',')
				}
				if err := s.encodeDocumentVersion(ctx, out, workspace, revision, versionBody, depth+1, validate); err != nil {
					return err
				}
			}
			return out.WriteByte(']')
		})
	if err == nil {
		err = out.WriteByte('\n')
	}
	if err == nil {
		err = out.Flush()
	}
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

func (s *server) encodeDocumentVersion(ctx context.Context, out *bufio.Writer, workspace string, revision domain.DocumentRevision, body []byte, depth int, validate func() error) error {
	ref, offloaded := revision.Offloaded["body"]
	if !offloaded {
		return encodeHydratedJSON(ctx, out, reflect.ValueOf(revision), depth)
	}
	body, err := s.store.ReadDocumentRevisionWireBody(ctx, workspace, ref, body)
	if accessErr := validate(); accessErr != nil {
		return accessErr
	}
	if err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		slog.WarnContext(ctx, "load document version", "revision", revision.ID, "cause", requestErrorCode(err))
		return encodeHydratedJSON(ctx, out, reflect.ValueOf(revision), depth)
	}
	revision.ContentState, revision.ContentData, revision.Offloaded = "", nil, nil
	header, err := json.Marshal(struct {
		domain.DocumentRevision
		Content string `json:"content,omitempty"`
	}{DocumentRevision: revision})
	if err != nil {
		return err
	}
	if _, err := out.Write(header[:len(header)-1]); err != nil {
		return err
	}
	out.WriteByte(',')
	_, err = out.Write(body[1:])
	return err
}
