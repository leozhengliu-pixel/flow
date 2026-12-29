package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"strconv"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type scaleUpdateRecord struct {
	id    string
	value any
}
type scaleUpdatePage struct {
	Schema     int               `json:"schema"`
	Items      []json.RawMessage `json:"items"`
	Details    map[string]bool   `json:"details,omitempty"`
	Total      int               `json:"total"`
	Offset     int               `json:"offset"`
	NextCursor string            `json:"nextCursor,omitempty"`
	HasMore    bool              `json:"hasMore"`
	Revision   string            `json:"revision"`
	AuthzEpoch string            `json:"authzEpoch"`
}

// scaleUpdateVisitor visits an update history's response records in order.
// want, when not nil, selects positions; the visitor skips the others without
// decoding them. A record is lent to visit and must not be retained after it
// returns. A visitor that has already written its own error response returns
// errScaleUpdateWritten.
type scaleUpdateVisitor func(want func(int) bool, visit func(int, scaleUpdateRecord) error) error

var errScaleUpdateWritten = errors.New("update history error response written")

func scaleUpdateValues(values any) scaleUpdateVisitor {
	records := []scaleUpdateRecord{}
	switch values := values.(type) {
	case []domain.ProjectUpdate:
		for _, v := range values {
			records = append(records, scaleUpdateRecord{v.ID, v})
		}
	case []domain.InitiativeUpdate:
		for _, v := range values {
			records = append(records, scaleUpdateRecord{v.ID, v})
		}
	}
	return func(want func(int) bool, visit func(int, scaleUpdateRecord) error) error {
		for index, record := range records {
			if want == nil || want(index) {
				if err := visit(index, record); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

func scaleUpdateVisitError(w http.ResponseWriter, err error) {
	if !errors.Is(err, errScaleUpdateWritten) {
		writeSyncError(w, err)
	}
}

// Negotiation is explicit: without window=1 the existing handler returns its
// original array, including its exact field redaction and ordering. Oversized
// values use authenticated 32 KiB fragments, rather than truncated JSON fields.
func (s *server) scaleUpdatePage(w http.ResponseWriter, r *http.Request, kind string, values any, finish func(http.ResponseWriter) bool) {
	s.scaleUpdateWindow(w, r, kind, scaleUpdateValues(values), finish)
}

const updatePageSize = 20

// scaleUpdateWindow serves one window or one update fragment of a history.
// The continuation binding covers every record value, so the first visit
// streams them all into the binding; only the selected update or the page's
// records are visited again and encoded. finish, when not nil, runs after the
// last visit and before output; it writes its own error response.
func (s *server) scaleUpdateWindow(w http.ResponseWriter, r *http.Request, kind string, records scaleUpdateVisitor, finish func(http.ResponseWriter) bool) {
	access, ok := s.updateWindowAccess(w, r, kind)
	if !ok {
		return
	}
	head, err := s.store.WorkspaceChangeHeadByID(r.Context(), access.WorkspaceID())
	if err != nil {
		writeSyncError(w, err)
		return
	}
	revision := strconv.FormatInt(head, 10)
	detail := r.URL.Query().Get("update")
	binder := newScaleUpdateBinder()
	total, found := 0, false
	var raw []byte
	var rawErr error
	if err := records(nil, func(_ int, record scaleUpdateRecord) error {
		total++
		if detail != "" && !found && record.id == detail {
			found = true
			raw, rawErr = json.Marshal(record.value)
		}
		return binder.add(record.value)
	}); err != nil {
		scaleUpdateVisitError(w, err)
		return
	}
	binding := binder.binding(kind, r.PathValue("id"), revision)
	if detail != "" {
		if len(raw) == 0 || rawErr != nil {
			writeError(w, http.StatusNotFound, "update not found")
			return
		}
		binding += fmt.Sprintf(":%s:%x", detail, sha256.Sum256(raw))
		position, err := access.Open(r.Context(), kind, binding, r.URL.Query().Get("cursor"))
		if err != nil {
			writeSyncError(w, err)
			return
		}
		offset := 0
		if position != "" {
			offset, err = strconv.Atoi(position)
			if err != nil || offset < 0 || offset >= len(raw) {
				writeSyncError(w, store.ErrMetadataCursor)
				return
			}
		}
		end := min(offset+32<<10, len(raw))
		next := ""
		if end < len(raw) {
			next, err = access.Seal(r.Context(), kind, binding, strconv.Itoa(end))
			if err != nil {
				writeSyncError(w, err)
				return
			}
		}
		if finish != nil && !finish(w) {
			return
		}
		if err := access.Validate(r.Context()); err != nil {
			writeSyncError(w, err)
			return
		}
		s.writeSyncJSON(w, r, map[string]any{"schema": 1, "revision": revision, "authzEpoch": access.Epoch(), "encoding": "base64-json", "data": base64.StdEncoding.EncodeToString(raw[offset:end]), "offset": offset, "hasMore": end < len(raw), "nextCursor": next}, store.MetadataRecordPageMaxBytes)
		return
	}
	limit, err := syncPageNumber(r.URL.Query().Get("limit"), updatePageSize, 1, maxPageSize)
	if err != nil {
		writeSyncError(w, err)
		return
	}
	position, err := access.Open(r.Context(), kind, binding, r.URL.Query().Get("cursor"))
	if err != nil {
		writeSyncError(w, err)
		return
	}
	offset := 0
	if position != "" {
		offset, err = strconv.Atoi(position)
		if err != nil || offset < 0 {
			writeSyncError(w, store.ErrMetadataCursor)
			return
		}
	}
	page := scaleUpdatePage{Schema: 1, Items: []json.RawMessage{}, Details: map[string]bool{}, Total: total, Offset: offset, Revision: revision, AuthzEpoch: access.Epoch()}
	type encoded struct {
		id  string
		raw []byte
		err error
	}
	from, to := min(offset, total), min(offset+limit, total)
	window := make([]encoded, 0, to-from)
	if from < to {
		if err := records(func(index int) bool { return index >= from && index < to }, func(_ int, record scaleUpdateRecord) error {
			raw, err := json.Marshal(record.value)
			window = append(window, encoded{record.id, raw, err})
			return nil
		}); err != nil {
			scaleUpdateVisitError(w, err)
			return
		}
	}
	bytes := 2048
	for _, record := range window {
		raw, err := record.raw, record.err
		if err != nil {
			writeSyncError(w, err)
			return
		}
		if len(raw) > store.MetadataRecordPageMaxBytes-4096 {
			page.Details[record.id] = true
			raw, _ = json.Marshal(map[string]string{"id": record.id})
		}
		if bytes+len(raw) > store.MetadataRecordPageMaxBytes-2048 {
			break
		}
		page.Items = append(page.Items, raw)
		bytes += len(raw) + 1
	}
	page.HasMore = offset+len(page.Items) < total
	if page.HasMore {
		page.NextCursor, err = access.Seal(r.Context(), kind, binding, strconv.Itoa(offset+len(page.Items)))
		if err != nil {
			writeSyncError(w, err)
			return
		}
	}
	if finish != nil && !finish(w) {
		return
	}
	if err := access.Validate(r.Context()); err != nil {
		writeSyncError(w, err)
		return
	}
	s.writeSyncJSON(w, r, page, store.MetadataRecordPageMaxBytes)
}

// updateWindowAccess is the request's access for cursor sealing. A project or
// initiative route reuses the authority its point authorization resolved when
// it is still valid; otherwise it resolves access as syncAccess does.
func (s *server) updateWindowAccess(w http.ResponseWriter, r *http.Request, kind string) (store.ScaleWindowCursor, bool) {
	if point := projectPointReadFor(r); kind == "projects" && point != nil {
		if cursor, ok := point.authority.ScaleWindowCursor(); ok {
			if err := cursor.Validate(r.Context()); err != nil {
				writeSyncError(w, err)
				return store.ScaleWindowCursor{}, false
			}
			return cursor, true
		}
	}
	access, ok := requestPointResourceAuthority(r, kind, r.PathValue("id"))
	if read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned && kind == "initiatives" && ok {
		return read.InitiativeWindowCursor(access), true
	}
	if ok && s.store.ValidateAccess(r.Context(), access) == nil {
		return s.store.ScaleWindowCursor(access), true
	}
	access, ok = s.syncAccess(w, r)
	return s.store.ScaleWindowCursor(access), ok
}

// scaleUpdateBinder digests a history's record values one at a time, so a
// binding never needs the whole history in memory.
type scaleUpdateBinder struct {
	digest  hash.Hash
	encoder *json.Encoder
}

func newScaleUpdateBinder() *scaleUpdateBinder {
	digest := sha256.New()
	return &scaleUpdateBinder{digest, json.NewEncoder(digest)}
}

func (b *scaleUpdateBinder) add(value any) error { return b.encoder.Encode(value) }

func (b *scaleUpdateBinder) binding(kind, id, revision string) string {
	return fmt.Sprintf("%s:%s:%s:%x", kind, id, revision, b.digest.Sum(nil))
}

func scaleUpdateBinding(kind, id, revision string, records []scaleUpdateRecord) (string, error) {
	// The event head can advance between PulseFeed and this handler, or lag an
	// unsequenced write. Bind the actual projected values as well as the head.
	// Encode individual records so hashing does not buffer the entire history.
	binder := newScaleUpdateBinder()
	for _, record := range records {
		if err := binder.add(record.value); err != nil {
			return "", err
		}
	}
	return binder.binding(kind, id, revision), nil
}
