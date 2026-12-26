package store

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/bits"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	jsoniter "github.com/json-iterator/go"

	"flow/api/internal/domain"
	"flow/api/internal/jsonwire"
)

const (
	packedDocumentMarker = "_documentBody"
	packedDocumentPrefix = `{"_documentBody":`
	packedDocumentKey    = "document-bodies/"
	packedDocumentChunk  = "document-chunks/"
	packedDocumentMin    = 1 << 20
	packedDocumentMinCut = 32 << 10
	packedDocumentMaxCut = 128 << 10
)

type packedDocumentPart struct {
	Key  string `json:"key"`
	Size int    `json:"size"`
}

type packedDocumentField struct {
	Parts  []packedDocumentPart `json:"parts,omitempty"`
	Binary bool                 `json:"binary,omitempty"`
}

type packedDocumentManifest [3]packedDocumentField

func packedDocumentRef(key string) bool {
	return strings.HasPrefix(key, packedDocumentKey) && len(key) == len(packedDocumentKey)+sha256.Size*2
}

func isPackedDocumentRecord(field string, raw []byte) bool {
	return field == "documents" && bytes.HasPrefix(raw, []byte(packedDocumentPrefix))
}

func (s *SQLiteStore) detectPackedDocuments(ctx context.Context) error {
	var present int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM metadata_blobs WHERE blob_key LIKE 'document-bodies/%' LIMIT 1`).Scan(&present)
	if err == sql.ErrNoRows {
		return nil
	}
	if err == nil {
		s.db.packedDocuments.Store(true)
		if !s.db.documentCheckpointsRequested || !s.db.documentCheckpointRollout.Load() {
			if packed, err := s.hasDocumentUnpackRows(ctx); err != nil {
				slog.Warn("could not check for packed document records. Before downgrading, stop Flow and run `flow-api documents check`")
			} else if packed {
				slog.Warn("database contains packed document records. Before downgrading, stop Flow and run `flow-api documents unpack`")
			}
		}
	}
	return err
}

// A document's searchable prefix stays in its canonical row. The three body
// fields are immutable, shared byte ranges. Keep each projection independent
// so a shift in one field cannot change the boundaries of another.
func packDocumentRecord(ctx context.Context, tx *sqlTx, workspace string, fields map[string]json.RawMessage) error {
	var content string
	if err := jsoniter.ConfigCompatibleWithStandardLibrary.Unmarshal(fields["content"], &content); err != nil {
		return err
	}
	ref, err := writePackedDocumentBody(ctx, tx, workspace, fields)
	if err != nil {
		return err
	}
	delete(fields, "contentData")
	delete(fields, "contentState")
	fields["content"], _ = marshalMetadataJSON(capSearchText(content, tx.database.searchMaxChars))
	fields[packedDocumentMarker], _ = json.Marshal(ref)
	return nil
}

func writePackedDocumentBody(ctx context.Context, tx *sqlTx, workspace string, fields map[string]json.RawMessage) (domain.ContentRef, error) {
	var manifest packedDocumentManifest
	parts := map[string][]byte{}
	size := 2
	for i, name := range revisionBodyFields {
		raw := fields[name]
		if len(raw) == 0 {
			continue
		}
		size += len(raw) + len(name) + 4
		// Base64 groups shift after an insertion in the Yjs envelope.
		// Chunk the binary representation instead when it is canonical.
		if name == "contentState" && len(raw) > 2 && raw[0] == '"' && raw[len(raw)-1] == '"' &&
			bytes.IndexAny(raw[1:len(raw)-1], "\\\r\n") == -1 {
			encoded := raw[1 : len(raw)-1]
			binary := make([]byte, base64.StdEncoding.DecodedLen(len(encoded)))
			if n, err := base64.StdEncoding.Strict().Decode(binary, encoded); err == nil {
				raw, manifest[i].Binary = binary[:n], true
			}
		}
		for len(raw) > 0 {
			if err := ctx.Err(); err != nil {
				return domain.ContentRef{}, err
			}
			n := packedDocumentCut(raw)
			sum := sha256.Sum256(raw[:n])
			key := packedDocumentChunk + hex.EncodeToString(sum[:])
			manifest[i].Parts = append(manifest[i].Parts, packedDocumentPart{Key: key, Size: n})
			parts[key] = raw[:n]
			raw = raw[n:]
		}
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return domain.ContentRef{}, err
	}
	sum := sha256.Sum256(encoded)
	ref := domain.ContentRef{Key: packedDocumentKey + hex.EncodeToString(sum[:]), Size: size - 1}
	parts[ref.Key] = encoded
	if err := savePackedDocumentParts(ctx, tx, workspace, parts); err != nil {
		return domain.ContentRef{}, err
	}
	tx.database.packedDocuments.Store(true)
	return ref, nil
}

var packedDocumentHash = func() [256]uint64 {
	var table [256]uint64
	var value uint64
	for i := range table {
		value += 0x9e3779b97f4a7c15
		sample := (value ^ (value >> 30)) * 0xbf58476d1ce4e5b9
		sample = (sample ^ (sample >> 27)) * 0x94d049bb133111eb
		table[i] = sample ^ (sample >> 31)
	}
	return table
}()

// Search a rolling hash for a boundary, with a fallback to the smallest hash
// in the window. The fallback also reuses chunks in repetitive text where a
// threshold match may never occur.
func packedDocumentCut(raw []byte) int {
	if len(raw) <= packedDocumentMinCut {
		return len(raw)
	}
	const window = 32
	start, end := packedDocumentMinCut-window, min(len(raw), packedDocumentMaxCut)
	var hash uint64
	for _, ch := range raw[start:packedDocumentMinCut] {
		hash = bits.RotateLeft64(hash, 1) ^ packedDocumentHash[ch]
	}
	smallest, boundary := hash, packedDocumentMinCut
	for i := packedDocumentMinCut; i < end; i++ {
		hash = bits.RotateLeft64(hash, 1) ^ bits.RotateLeft64(packedDocumentHash[raw[i-window]], window) ^ packedDocumentHash[raw[i]]
		if hash&0xffff == 0 {
			return i + 1
		}
		if hash < smallest {
			smallest, boundary = hash, i+1
		}
	}
	if end == len(raw) {
		return end
	}
	return boundary
}

func savePackedDocumentParts(ctx context.Context, tx *sqlTx, workspace string, parts map[string][]byte) error {
	keys := sortedKeys(parts)
	for first := 0; first < len(keys); first += 150 {
		where, args := bindList("blob_key", keys[first:min(first+150, len(keys))])
		rows, err := tx.QueryContext(ctx, `SELECT blob_key FROM metadata_blobs WHERE workspace_key=? AND orphaned_at=0 AND `+where, append([]any{workspace}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return err
			}
			delete(parts, key)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	now := time.Now().UnixMilli()
	for _, key := range keys {
		if raw, found := parts[key]; found {
			if err := savePackedDocumentPart(ctx, tx, workspace, key, raw, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func savePackedDocumentPart(ctx context.Context, tx *sqlTx, workspace, key string, raw []byte, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO metadata_blobs(workspace_key,blob_key,size,data,created_at,orphaned_at) VALUES(?,?,?,?,?,0) ON CONFLICT(workspace_key,blob_key) DO UPDATE SET orphaned_at=0`,
		workspace, key, len(raw), raw, now)
	return err
}

// Checkpoint writes reuse the installed manifest's chunks. Hold only a
// chunking window while encoding, even when a field has millions of bytes.
type packedCheckpointWriter struct {
	ctx       context.Context
	tx        *sqlTx
	workspace string
	now       int64
	known     map[string]bool
	buffer    []byte
	parts     []packedDocumentPart
}

func (w *packedCheckpointWriter) Write(raw []byte) (int, error) {
	total := 0
	for len(raw) > 0 {
		n := min(len(raw), cap(w.buffer)-len(w.buffer))
		w.buffer = append(w.buffer, raw[:n]...)
		raw = raw[n:]
		total += n
		if len(w.buffer) == cap(w.buffer) {
			if err := w.flushPart(); err != nil {
				return total, err
			}
		}
	}
	return total, nil
}

func (w *packedCheckpointWriter) WriteString(raw string) (int, error) {
	total := 0
	for len(raw) > 0 {
		n := min(len(raw), cap(w.buffer)-len(w.buffer))
		w.buffer = append(w.buffer, raw[:n]...)
		raw = raw[n:]
		total += n
		if len(w.buffer) == cap(w.buffer) {
			if err := w.flushPart(); err != nil {
				return total, err
			}
		}
	}
	return total, nil
}

func (w *packedCheckpointWriter) flushPart() error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	n := packedDocumentCut(w.buffer)
	sum := sha256.Sum256(w.buffer[:n])
	key := packedDocumentChunk + hex.EncodeToString(sum[:])
	if !w.known[key] {
		if err := savePackedDocumentPart(w.ctx, w.tx, w.workspace, key, w.buffer[:n], w.now); err != nil {
			return err
		}
		w.known[key] = true
	}
	w.parts = append(w.parts, packedDocumentPart{Key: key, Size: n})
	left := copy(w.buffer, w.buffer[n:])
	w.buffer = w.buffer[:left]
	return nil
}

func (w *packedCheckpointWriter) finishField(binary bool) (packedDocumentField, error) {
	for len(w.buffer) > 0 {
		if err := w.flushPart(); err != nil {
			return packedDocumentField{}, err
		}
	}
	field := packedDocumentField{Parts: w.parts, Binary: binary}
	w.parts = nil
	return field, nil
}

func writePackedDocumentJSONString(w io.Writer, text string) error {
	if _, err := io.WriteString(w, `"`); err != nil {
		return err
	}
	scratch := make([]byte, 0, (8<<10)*6+2)
	for len(text) > 0 {
		end := min(len(text), 8<<10)
		for end < len(text) && end > 0 && !utf8.RuneStart(text[end]) {
			end--
		}
		if end == 0 {
			end = 1
		}
		framed := jsonwire.AppendString(scratch[:0], text[:end])
		if _, err := w.Write(framed[1 : len(framed)-1]); err != nil {
			return err
		}
		text = text[end:]
	}
	_, err := io.WriteString(w, `"`)
	return err
}

func writePackedCheckpointBody(ctx context.Context, tx *sqlTx, workspace string, oldRef domain.ContentRef, doc domain.Document, options DocumentCheckpointWriteOptions) (domain.ContentRef, error) {
	var ref domain.ContentRef
	var old packedDocumentManifest
	var err error
	if oldRef.Key != "" {
		old, err = readPackedDocumentManifest(ctx, tx, workspace, oldRef.Key)
		if err != nil {
			return ref, err
		}
	}
	w := packedCheckpointWriter{
		ctx: ctx, tx: tx, workspace: workspace, now: time.Now().UnixMilli(),
		known: map[string]bool{}, buffer: make([]byte, 0, packedDocumentMaxCut+1),
	}
	for _, field := range old {
		for _, part := range field.Parts {
			w.known[part.Key] = true
		}
	}
	var manifest packedDocumentManifest
	streams := options.Streams
	if streams == nil {
		streams = StreamInlineCheckpointBody(doc.Content, doc.ContentState, options.Rich)
	}
	if err := streams.Markdown(&w); err != nil {
		return ref, err
	}
	if manifest[0], err = w.finishField(false); err != nil {
		return ref, err
	}
	if err := streams.State(&w); err != nil {
		return ref, err
	}
	if manifest[1], err = w.finishField(true); err != nil {
		return ref, err
	}
	if err := streams.Rich(&w); err != nil {
		return ref, err
	}
	if manifest[2], err = w.finishField(false); err != nil {
		return ref, err
	}
	size, err := manifest.wireSize()
	if err != nil {
		return ref, err
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return ref, err
	}
	sum := sha256.Sum256(encoded)
	ref = domain.ContentRef{Key: packedDocumentKey + hex.EncodeToString(sum[:]), Size: size}
	if ref.Key == oldRef.Key {
		return ref, nil
	}
	return ref, savePackedDocumentPart(ctx, tx, workspace, ref.Key, encoded, w.now)
}

func readPackedDocumentManifest(ctx context.Context, reader metadataReader, workspace, key string) (packedDocumentManifest, error) {
	var raw []byte
	var manifest packedDocumentManifest
	if !packedDocumentRef(key) {
		return manifest, ErrMetadataRecordQuery
	}
	rows, err := reader.QueryContext(ctx, `SELECT data FROM metadata_blobs WHERE workspace_key=? AND blob_key=? AND size<=? AND LENGTH(data)<=?`,
		workspace, key, 1<<20, 1<<20)
	if err != nil {
		return manifest, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return manifest, err
		}
		return manifest, ErrMetadataRecordQuery
	}
	if err := rows.Scan(&raw); err != nil {
		return manifest, err
	}
	sum := sha256.Sum256(raw)
	if key != packedDocumentKey+hex.EncodeToString(sum[:]) {
		return manifest, ErrMetadataRecordQuery
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, err
	}
	return manifest, nil
}

func streamPackedDocumentBody(ctx context.Context, reader metadataReader, workspace, key string, out io.Writer) error {
	manifest, err := readPackedDocumentManifest(ctx, reader, workspace, key)
	if err != nil {
		return err
	}
	return manifest.writeTo(ctx, reader, workspace, out)
}

// SpoolPackedDocumentSummary reads the installed wire fields without
// materializing the three projections. Its result starts after the opening
// brace, ready to append to the response header without holding a SQL read.
func (s *SQLiteStore) SpoolPackedDocumentSummary(ctx context.Context, workspace, id string, version, contentVersion int64) (_ *RecordSpool, current bool, err error) {
	if !s.db.packedDocuments.Load() {
		return nil, false, nil
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 12<<20); err != nil {
		return nil, false, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT CASE WHEN LENGTH(data)<=? THEN data END FROM workspace_metadata_records
		WHERE workspace_key=? AND field='documents' AND record_key=?`, MetadataRecordPageMaxBytes, workspace, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrDocumentCheckpointConflict
	}
	if err != nil || !isPackedDocumentRecord("documents", raw) {
		return nil, false, err
	}
	var header struct {
		Version        int64             `json:"version"`
		ContentVersion int64             `json:"contentVersion"`
		Title          string            `json:"title"`
		Ref            domain.ContentRef `json:"_documentBody"`
		Revisions      []struct {
			Title     string          `json:"title"`
			Offloaded json.RawMessage `json:"_offloaded"`
		} `json:"revisions"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return nil, false, err
	}
	if header.Version != version || header.ContentVersion != contentVersion {
		return nil, false, ErrDocumentCheckpointConflict
	}
	manifest, err := readPackedDocumentManifest(ctx, tx, workspace, header.Ref.Key)
	if err != nil {
		return nil, false, err
	}
	size, err := manifest.wireSize()
	if err != nil || size != header.Ref.Size || len(manifest[0].Parts) == 0 {
		return nil, false, ErrMetadataRecordQuery
	}
	if len(header.Revisions) > 0 && header.Revisions[0].Title == header.Title {
		offloaded := header.Revisions[0].Offloaded
		if len(offloaded) == 0 {
			// The installed summary compares a non-offloaded head's
			// Markdown with the document. Let the normal path do that.
			return nil, false, nil
		}
		current = bytes.Equal(offloaded, []byte(`{"body":"document"}`))
	}
	for i := 1; i < len(manifest); i++ {
		field := manifest[i]
		width, err := field.wireSize()
		if err != nil {
			return nil, false, err
		}
		if width == 0 || width > 4 {
			continue
		}
		raw, err := field.readJSON(ctx, tx, workspace, width)
		if err != nil {
			return nil, false, err
		}
		if i == 1 && bytes.Equal(raw, []byte(`""`)) ||
			i == 2 && (bytes.Equal(raw, []byte(`{}`)) || bytes.Equal(raw, []byte(`null`))) {
			size -= width + len(revisionBodyFields[i]) + 4
			manifest[i] = packedDocumentField{}
		}
	}
	body, err := NewRecordSpool()
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if err != nil {
			body.Close()
		}
	}()
	if err := body.checkAppend(int64(size)); err != nil {
		return nil, false, err
	}
	out := bufio.NewWriterSize(body, packedDocumentMaxCut)
	if err := manifest.writeTo(ctx, tx, workspace, out); err != nil {
		return nil, false, err
	}
	if err := out.Flush(); err != nil {
		return nil, false, err
	}
	if body.bytes != int64(size) {
		return nil, false, ErrMetadataRecordQuery
	}
	if _, err := body.Seek(1, io.SeekStart); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return body, current, nil
}

func (manifest packedDocumentManifest) wireSize() (int, error) {
	size := 1
	for i, field := range manifest {
		if len(field.Parts) == 0 {
			continue
		}
		data, err := field.wireSize()
		if err != nil {
			return 0, err
		}
		size += data + len(revisionBodyFields[i]) + 4
		if size > metadataWorkBytes()/2 {
			return 0, ErrMetadataWorkBudget
		}
	}
	return max(size, 2), nil
}

func (field packedDocumentField) wireSize() (int, error) {
	size, err := field.partsSize()
	if err == nil && field.Binary && size != 0 {
		size = base64.StdEncoding.EncodedLen(size) + 2
	}
	return size, err
}

func (field packedDocumentField) partsSize() (int, error) {
	var size int
	for _, part := range field.Parts {
		if part.Size < 1 || part.Size > packedDocumentMaxCut || part.Size > metadataWorkBytes()-size {
			return 0, ErrMetadataWorkBudget
		}
		size += part.Size
	}
	return size, nil
}

func (field packedDocumentField) readParts(ctx context.Context, reader metadataReader, workspace string) ([]byte, error) {
	size, err := field.partsSize()
	if err != nil {
		return nil, err
	}
	out := documentRevisionWireBuffer{raw: make([]byte, size)}
	if err := streamPackedDocumentParts(ctx, reader, workspace, field.Parts, &out); err != nil {
		return nil, err
	}
	return out.raw, nil
}

func (field packedDocumentField) writeTo(ctx context.Context, reader metadataReader, workspace string, dest io.Writer) error {
	if !field.Binary {
		return streamPackedDocumentParts(ctx, reader, workspace, field.Parts, dest)
	}
	if _, err := io.WriteString(dest, `"`); err != nil {
		return err
	}
	encoded := base64.NewEncoder(base64.StdEncoding, dest)
	if err := streamPackedDocumentParts(ctx, reader, workspace, field.Parts, encoded); err != nil {
		return err
	}
	if err := encoded.Close(); err != nil {
		return err
	}
	_, err := io.WriteString(dest, `"`)
	return err
}

func (field packedDocumentField) readJSON(ctx context.Context, reader metadataReader, workspace string, size int) ([]byte, error) {
	out := documentRevisionWireBuffer{raw: make([]byte, size)}
	if err := field.writeTo(ctx, reader, workspace, &out); err != nil {
		return nil, err
	}
	if out.used != size {
		return nil, ErrMetadataRecordQuery
	}
	return out.raw, nil
}

func (field packedDocumentField) readRawString(ctx context.Context, reader metadataReader, workspace string, size int) (string, error) {
	var out strings.Builder
	out.Grow(size)
	if err := field.writeTo(ctx, reader, workspace, &out); err != nil {
		return "", err
	}
	raw := out.String()
	if len(raw) != size {
		return "", ErrMetadataRecordQuery
	}
	return raw, nil
}

func (field packedDocumentField) readString(ctx context.Context, reader metadataReader, workspace string, size int) (string, error) {
	raw, err := field.readRawString(ctx, reader, workspace, size)
	if err != nil {
		return "", err
	}
	if size < 2 || raw[0] != '"' || raw[size-1] != '"' {
		return "", ErrMetadataRecordQuery
	}
	text := raw[1 : size-1]
	if field.Binary || !strings.Contains(text, `\`) {
		return text, nil
	}
	if err := jsoniter.ConfigCompatibleWithStandardLibrary.UnmarshalFromString(raw, &text); err != nil {
		return "", err
	}
	return text, nil
}

func (manifest packedDocumentManifest) writeTo(ctx context.Context, reader metadataReader, workspace string, out io.Writer) error {
	if _, err := io.WriteString(out, "{"); err != nil {
		return err
	}
	// The usual legacy body JSON uses sorted field names.
	fields := []int{0, 2, 1}
	wrote := false
	for _, i := range fields {
		field := manifest[i]
		if len(field.Parts) == 0 {
			continue
		}
		prefix := `"` + revisionBodyFields[i] + `":`
		if wrote {
			prefix = "," + prefix
		}
		if _, err := io.WriteString(out, prefix); err != nil {
			return err
		}
		if err := field.writeTo(ctx, reader, workspace, out); err != nil {
			return err
		}
		wrote = true
	}
	_, err := io.WriteString(out, "}")
	return err
}

type documentCheckpointWrite struct {
	document            *domain.Document
	options             DocumentCheckpointWriteOptions
	previous            map[string]json.RawMessage
	previousRevisionIDs map[string]bool
	fullPreimage        bool
}

type DocumentCheckpointWriteOptions struct {
	Rich          string
	Streams       *DocumentCheckpointStreams
	PackedBefore  *domain.ContentRef
	InlineBefore  *DocumentCheckpointStreams
	AliasesBefore []string
	PackedAfter   *domain.ContentRef
	AliasesAfter  *[]string
}

// DocumentCheckpointStreams write the two JSON fields and binary Yjs state
// of an already verified packed checkpoint.
type DocumentCheckpointStreams struct {
	Markdown, MarkdownText, State, Rich func(io.Writer) error
}

// StreamInlineCheckpointBody preserves the installed fields for the first
// packed write of a document created before checkpoints were enabled.
func StreamInlineCheckpointBody(markdown, state, rich string) *DocumentCheckpointStreams {
	return &DocumentCheckpointStreams{
		Markdown: func(w io.Writer) error { return writePackedDocumentJSONString(w, markdown) },
		State: func(w io.Writer) error {
			_, err := io.Copy(w, base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(state)))
			return err
		},
		Rich: func(w io.Writer) error {
			_, err := io.WriteString(w, rich)
			return err
		},
	}
}

// The request already authorized this row. Only borrow the installed frames
// when they match the same database snapshot, and keep their owner through
// the write that turns the inline baseline into a packed revision.
func (s *SQLiteStore) beginInstalledCheckpointBase(ctx context.Context, workspace, id string, version, contentVersion int64, stamp copyStamp) (_ *DocumentCheckpointBase, err error) {
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return nil, err
	}
	owner := &ResourceRead{store: s, source: source}
	defer func() {
		if err != nil {
			owner.Close()
		}
	}()
	if source.Stamp() != stamp {
		return nil, ErrDocumentCheckpointConflict
	}
	if err := owner.reserve(ctx, logicalJSONStreamWork); err != nil {
		return nil, err
	}
	read := &DocumentRead{owner: owner}
	choice, err := read.documentChoice(ctx, DocumentReadRequest{Ref: id})
	if err != nil {
		return nil, err
	}
	if choice.id != id {
		return nil, ErrDocumentCheckpointConflict
	}
	header, err := owner.projectNode(ctx, choice.node, "Version", "ContentVersion")
	if err != nil {
		return nil, err
	}
	doc := header.Interface().(domain.Document)
	if doc.Version != version || doc.ContentVersion != contentVersion {
		return nil, ErrDocumentCheckpointConflict
	}
	body, revisions, err := checkpointBodyFrames(ctx, choice.node)
	if err != nil {
		return nil, err
	}
	base := &DocumentCheckpointBase{Inline: true, release: owner.Close}
	base.InlineStreams = &DocumentCheckpointStreams{
		Markdown: func(out io.Writer) error { return writeCheckpointFrameJSON(ctx, owner, body[0], out) },
		State: func(out io.Writer) error {
			return body[1].StreamBytes(ctx, func(input io.Reader) error {
				_, err := io.CopyBuffer(out, base64.NewDecoder(base64.StdEncoding.Strict(), input), make([]byte, metadataRecordChunkBytes))
				return err
			})
		},
		Rich: func(out io.Writer) error { return writeCheckpointFrameJSON(ctx, owner, body[2], out) },
	}
	err = body[1].StreamBytes(ctx, func(input io.Reader) error {
		size := base64.StdEncoding.DecodedLen(int(body[1].size - 24))
		if err := owner.reserve(ctx, uint64(size)+metadataRecordChunkBytes); err != nil {
			return err
		}
		base.BinaryState = make([]byte, size)
		decoder := base64.NewDecoder(base64.StdEncoding.Strict(), input)
		count, err := io.ReadFull(decoder, base.BinaryState)
		if err != nil && err != io.ErrUnexpectedEOF {
			return err
		}
		base.BinaryState = base.BinaryState[:count]
		var trailing [1]byte
		if _, err := decoder.Read(trailing[:]); err != io.EOF {
			return ErrMetadataRecordQuery
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = revisions.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		rev, _, err := checkpointBodyFrames(ctx, node)
		if err != nil {
			return err
		}
		for i := range body {
			same, err := equalCheckpointFrame(ctx, body[i], rev[i])
			if err != nil || !same {
				return err
			}
		}
		header, err := owner.projectNode(ctx, node, "ID")
		if err == nil {
			base.AliasedRevisions = append(base.AliasedRevisions, header.Interface().(domain.DocumentRevision).ID)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return base, nil
}

func checkpointBodyFrames(ctx context.Context, node metadataLogicalNode) (body [3]metadataLogicalNode, revisions metadataLogicalNode, err error) {
	err = node.Children(ctx, func(key reflect.Value, value metadataLogicalNode) error {
		switch key.String() {
		case "Content":
			body[0] = value
		case "ContentState":
			body[1] = value
		case "ContentData":
			body[2] = value
		case "Revisions":
			revisions = value
		}
		return nil
	})
	return
}

func equalCheckpointFrame(ctx context.Context, a, b metadataLogicalNode) (bool, error) {
	if a.size != b.size {
		return false, nil
	}
	ar, br := metadataLogicalByteReader{ctx, a.source, a.offset}, metadataLogicalByteReader{ctx, b.source, b.offset}
	var x, y [metadataRecordChunkBytes]byte
	for remaining := a.size; remaining > 0; {
		length := min(remaining, int64(len(x)))
		if _, err := io.ReadFull(&ar, x[:length]); err != nil {
			return false, err
		}
		if _, err := io.ReadFull(&br, y[:length]); err != nil {
			return false, err
		}
		if !bytes.Equal(x[:length], y[:length]) {
			return false, nil
		}
		remaining -= length
	}
	return true, nil
}

func writeCheckpointFrameJSON(ctx context.Context, owner *ResourceRead, node metadataLogicalNode, out io.Writer) (err error) {
	stream := &logicalJSONStream{
		ctx: ctx, owner: owner, view: &WebhookAggregateRead{store: owner.store},
		out: bufio.NewWriterSize(out, metadataRecordChunkBytes),
	}
	defer func() {
		for _, release := range stream.view.releases {
			release()
		}
		if stream.stage != nil {
			err = errors.Join(err, stream.stage.Close())
		}
	}()
	if err := stream.write(webhookJSONValue{node: node}, 0); err != nil {
		return err
	}
	return stream.out.Flush()
}

func (fold *documentCheckpointWrite) hasBase() bool {
	return fold.options.PackedBefore != nil || fold.options.InlineBefore != nil
}

var ErrDocumentCheckpointNeedsBody = errors.New("checkpoint publication needs the full document")

type documentCheckpointWriteKey struct{}

// WithDocumentCheckpointWrite supplies the callback's result and its validated
// rich JSON projection to the record writer. It avoids encoding the document
// and every revision into a large intermediate record before splitting them.
func WithDocumentCheckpointWrite(ctx context.Context, result *domain.Document, options DocumentCheckpointWriteOptions) context.Context {
	return context.WithValue(ctx, documentCheckpointWriteKey{}, &documentCheckpointWrite{document: result, options: options})
}

func checkpointDocumentWrite(ctx context.Context) *documentCheckpointWrite {
	write, _ := ctx.Value(documentCheckpointWriteKey{}).(*documentCheckpointWrite)
	return write
}

func (s *SQLiteStore) CanFoldPackedCheckpoint() bool {
	return s.db.searchMaxChars > 0
}

func (s *SQLiteStore) DocumentCheckpointSearchLimit() int {
	return s.db.searchMaxChars
}

func (fold *documentCheckpointWrite) documentPreimage(ctx context.Context, owner *ResourceRead, node metadataLogicalNode) (reflect.Value, error) {
	value := reflect.New(node.typ).Elem()
	fold.previousRevisionIDs = make(map[string]bool)
	err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		name := key.String()
		switch name {
		case "Content", "ContentData", "ContentState":
			return nil
		case "Revisions":
			absent, err := child.isNil(ctx)
			if err != nil || absent {
				return err
			}
			revisions := []domain.DocumentRevision{}
			err = child.Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
				header, err := owner.projectNode(ctx, item, "ID")
				if err != nil {
					return err
				}
				var revision reflect.Value
				if slices.Contains(fold.options.AliasesBefore, header.FieldByName("ID").String()) {
					revision, err = owner.projectNode(ctx, item, "ID", "DocumentID", "Title", "Author", "BotActor", "AuthorIDs", "CreatedAt", "StartedAt")
				} else {
					revision, err = cycleScheduleNativeValue(ctx, owner, item)
				}
				if err != nil {
					return err
				}
				if err := owner.reserve(ctx, 2048); err != nil {
					return err
				}
				row := revision.Interface().(domain.DocumentRevision)
				fold.previousRevisionIDs[row.ID] = true
				if slices.Contains(fold.options.AliasesBefore, row.ID) {
					ref := domain.ContentRef{}
					if fold.options.PackedBefore != nil {
						ref = *fold.options.PackedBefore
					}
					row.Offloaded = domain.OffloadedContent{"body": ref}
				}
				revisions = append(revisions, row)
				return nil
			})
			value.FieldByName(name).Set(reflect.ValueOf(revisions))
			return err
		default:
			member, err := cycleScheduleNativeValue(ctx, owner, child)
			if err == nil {
				value.FieldByName(name).Set(member)
			}
			return err
		}
	})
	return value, err
}

// lockPackedCheckpointBase proves that the callback's read image still names
// the installed row. The receipt is checked again by the journal at commit.
func (p *legacyMetadataWritePlan) lockPackedCheckpointBase(ctx context.Context, f *legacyMetadataWriteField, row *legacyMetadataWriteRow) (bool, error) {
	fold := checkpointDocumentWrite(ctx)
	if fold == nil || f.field.name != "documents" || fold.document.ID != row.id ||
		row.deleted || row.before.typ == nil || row.next.typ == nil ||
		p.tx.database.searchMaxChars <= 0 {
		return false, nil
	}
	fold.previous = nil
	stamp, err := readMetadataStamp(ctx, p.tx, p.workspace)
	if err != nil {
		return false, err
	}
	if stamp != p.requested.Stamp() {
		if fold.hasBase() {
			return false, ErrConcurrentWrite
		}
		return false, nil
	}
	lock := ""
	if p.tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var raw []byte
	var order int64
	query := `SELECT CASE WHEN LENGTH(data)<=? THEN data END,collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?` + lock
	if err := p.tx.QueryRowContext(ctx, query, MetadataRecordPageMaxBytes, p.workspace, row.id).Scan(&raw, &order); err != nil {
		return false, err
	}
	packed := isPackedDocumentRecord("documents", raw)
	inline := fold.options.InlineBefore != nil
	if !packed && !inline {
		if fold.hasBase() {
			return false, ErrDocumentCheckpointConflict
		}
		return false, nil
	}
	if packed && inline {
		return false, ErrDocumentCheckpointConflict
	}
	previous := map[string]json.RawMessage{}
	if packed {
		if err := json.Unmarshal(raw, &previous); err != nil {
			return false, err
		}
	}
	if fold.options.PackedBefore != nil {
		var ref domain.ContentRef
		if err := json.Unmarshal(previous[packedDocumentMarker], &ref); err != nil {
			return false, err
		}
		if ref != *fold.options.PackedBefore {
			return false, ErrDocumentCheckpointConflict
		}
	}
	if packed {
		var version, contentVersion int64
		if err := json.Unmarshal(previous["version"], &version); err != nil {
			return false, err
		}
		if err := json.Unmarshal(previous["contentVersion"], &contentVersion); err != nil {
			return false, err
		}
		if version != fold.document.Version-1 || contentVersion >= fold.document.ContentVersion {
			return false, ErrDocumentCheckpointConflict
		}
	}
	key := metadataRecordKey{"documents", row.id}
	if p.tx.rebasedMetadata == nil {
		p.tx.rebasedMetadata = map[metadataRecordKey]bool{}
	}
	p.tx.rebasedMetadata[key] = true
	if p.tx.dialect == "sqlite" && p.tx.database.journalReady.Load() {
		p.tx.journalOrder = recordJournalOrder{p.workspace, key.field, key.key, order, true}
	}
	fold.previous = previous
	return true, nil
}

func (p *legacyMetadataWritePlan) writePackedCheckpointRow(ctx context.Context, field string, row *legacyMetadataWriteRow, order int) (bool, error) {
	fold := checkpointDocumentWrite(ctx)
	if fold == nil || fold.previous == nil || field != "documents" || row.id != fold.document.ID {
		return false, nil
	}
	doc := *fold.document
	owner := &ResourceRead{store: p.store}
	defer owner.Close()
	if err := owner.reserve(ctx, 8<<20); err != nil {
		return true, err
	}
	var oldRef domain.ContentRef
	if fold.options.InlineBefore != nil {
		var err error
		oldRef, err = writePackedCheckpointBody(ctx, p.tx, p.workspace, oldRef, doc, DocumentCheckpointWriteOptions{Streams: fold.options.InlineBefore})
		if err != nil {
			return true, err
		}
	} else if err := json.Unmarshal(fold.previous[packedDocumentMarker], &oldRef); err != nil {
		return true, err
	}
	ref, err := writePackedCheckpointBody(ctx, p.tx, p.workspace, oldRef, doc, fold.options)
	if err != nil {
		return true, err
	}
	revisions, err := fold.packedRevisions(ctx, owner, doc, oldRef)
	if err != nil {
		return true, err
	}
	if fold.options.Streams != nil {
		// The callback's document carries only the capped search text.
		// Publish the full logical postimage from the same verified streams.
		doc.Revisions = slices.Clone(doc.Revisions)
		for i, raw := range revisions {
			if bytes.Contains(raw, documentMarkerBytes) {
				doc.Revisions[i].Content = ""
				doc.Revisions[i].Offloaded = domain.OffloadedContent{"body": ref}
			} else if previous, ok := doc.Revisions[i].Offloaded["body"]; ok && previous.Key == "" {
				doc.Revisions[i].Offloaded = domain.OffloadedContent{"body": oldRef}
			}
		}
		row.next, err = p.packedCheckpointPostimage(doc, fold.options.Streams)
		if err != nil {
			return true, err
		}
	}
	header, err := packedDocumentRow(doc, ref, revisions, p.tx.database.searchMaxChars)
	if err != nil {
		return true, err
	}
	if err := writeMetadataRecordRow(ctx, p.tx, p.workspace, metadataRecordKey{field, row.id}, metadataRecord{data: header, order: order}, nil); err != nil {
		return true, err
	}
	p.tx.checkpointPacked = true
	if fold.options.PackedAfter != nil {
		*fold.options.PackedAfter = ref
	}
	if fold.options.AliasesAfter != nil {
		*fold.options.AliasesAfter = nil
		for _, raw := range revisions {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return true, err
			}
			if bytes.Equal(fields[offloadMarker], []byte(`{"body":"document"}`)) {
				*fold.options.AliasesAfter = append(*fold.options.AliasesAfter, jsonString(fields["id"]))
			}
		}
	}
	return true, nil
}

func packedDocumentRow(doc domain.Document, ref domain.ContentRef, revisions []json.RawMessage, searchLimit int) ([]byte, error) {
	doc.Content = capSearchText(doc.Content, searchLimit)
	doc.ContentState, doc.ContentData, doc.Revisions = "", nil, nil
	header, err := marshalMetadataJSON(struct {
		domain.Document
		Ref       domain.ContentRef `json:"_documentBody"`
		Revisions []json.RawMessage `json:"revisions"`
	}{Document: doc, Ref: ref, Revisions: revisions})
	if err != nil {
		return nil, err
	}
	// The packed reader recognizes the marker at the start of the row.
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(header, &stored); err != nil {
		return nil, err
	}
	return marshalMetadataRawObject(stored)
}

type packedCheckpointDocumentNode struct {
	metadataAggregateNativeNode
	content, state, rich metadataLogicalNode
}

func (n packedCheckpointDocumentNode) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.metadataAggregateNativeNode.nodeChildren(ctx, func(field reflect.Value, child metadataAggregateNode) error {
		switch field.String() {
		case "Content":
			child = metadataAggregateStoredNode{n.content}
		case "ContentState":
			child = metadataAggregateStoredNode{n.state}
		case "ContentData":
			child = metadataAggregateStoredNode{n.rich}
		}
		return visit(field, child)
	})
}

func (p *legacyMetadataWritePlan) packedCheckpointPostimage(doc domain.Document, streams *DocumentCheckpointStreams) (metadataLogicalNode, error) {
	b := p.frames
	content, err := b.writeCheckpointString(streams.MarkdownText)
	if err != nil {
		return metadataLogicalNode{}, err
	}
	state, err := b.writeCheckpointString(func(out io.Writer) error {
		encoder := base64.NewEncoder(base64.StdEncoding, out)
		if err := streams.State(encoder); err != nil {
			return err
		}
		return encoder.Close()
	})
	if err != nil {
		return metadataLogicalNode{}, err
	}
	rich, err := b.writeCheckpointJSON(p.store, streams.Rich)
	if err != nil {
		return metadataLogicalNode{}, err
	}
	return b.writeAggregateNode(packedCheckpointDocumentNode{
		metadataAggregateNativeNode: metadataAggregateNativeNode{reflect.ValueOf(doc)},
		content:                     content, state: state, rich: rich,
	}, 0)
}

func (b *metadataLogicalBuilder) writeCheckpointString(stream func(io.Writer) error) (metadataLogicalNode, error) {
	typ := reflect.TypeFor[string]()
	node := metadataLogicalNode{source: b.storage, offset: b.offset, typ: typ}
	if err := b.write(make([]byte, 24)); err != nil {
		return node, err
	}
	if err := stream(metadataLogicalWriter{b}); err != nil {
		return node, err
	}
	node.size = b.offset - node.offset
	length := uint64(node.size - 24)
	node.cost = uint64(typ.Size())*2 + 192 + length*2
	var header [8]byte
	binary.LittleEndian.PutUint64(header[:], length)
	if err := b.storage.writeAt(header[:], node.offset+16); err != nil {
		return node, err
	}
	return node, b.patch(node)
}

func (b *metadataLogicalBuilder) writeCheckpointJSON(s *SQLiteStore, stream func(io.Writer) error) (metadataLogicalNode, error) {
	typ := reflect.TypeFor[map[string]any]()
	node := metadataLogicalNode{source: b.storage, offset: b.offset, typ: typ, generic: true}
	if err := b.write(make([]byte, 16)); err != nil {
		return node, err
	}
	if err := stream(metadataLogicalWriter{b}); err != nil {
		return node, err
	}
	node.size = b.offset - node.offset
	if b.storage.genericStore == nil {
		b.storage.genericStore = s
	}
	err := metadataGenericJSONWork(b.ctx, s, func(work *metadataAggregateTraversal) error {
		var err error
		node.cost, err = metadataGenericJSONCost(b.ctx, typ, node.genericPart(), work)
		return err
	})
	if err != nil {
		return node, err
	}
	return node, b.patch(node)
}

func (fold *documentCheckpointWrite) packedRevisions(ctx context.Context, owner *ResourceRead, doc domain.Document, oldRef domain.ContentRef) ([]json.RawMessage, error) {
	var prior []map[string]json.RawMessage
	if raw := fold.previous["revisions"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &prior); err != nil {
			return nil, err
		}
	}
	byID := make(map[string]map[string]json.RawMessage, len(prior))
	for _, old := range prior {
		byID[jsonString(old["id"])] = old
	}
	var revisions []json.RawMessage
	for i, revision := range doc.Revisions {
		old, existed := byID[revision.ID]
		existed = existed || fold.previousRevisionIDs[revision.ID]
		if i == 0 && revision.Content == doc.Content && revision.ContentState == doc.ContentState {
			revision.Content, revision.ContentState, revision.ContentData, revision.Offloaded = "", "", nil, nil
			raw, err := marshalMetadataJSON(struct {
				domain.DocumentRevision
				Content string            `json:"content,omitempty"`
				Ref     map[string]string `json:"_offloaded"`
			}{DocumentRevision: revision, Ref: map[string]string{"body": "document"}})
			if err != nil {
				return nil, err
			}
			revisions = append(revisions, raw)
			continue
		}
		aliased := bytes.Equal(old[offloadMarker], []byte(`{"body":"document"}`)) || slices.Contains(fold.options.AliasesBefore, revision.ID)
		if !existed && revision.StartedAt == nil || aliased {
			revision.Content, revision.ContentState, revision.ContentData = "", "", nil
			revision.Offloaded = domain.OffloadedContent{"body": oldRef}
		}
		// Old packed refs or small inline revision bodies stay as they were.
		raw, err := encodeRetainedMetadataRecord(ctx, owner, reflect.ValueOf(revision))
		if err != nil {
			return nil, err
		}
		revisions = append(revisions, raw)
	}
	return revisions, nil
}

func streamPackedDocumentParts(ctx context.Context, reader metadataReader, workspace string, parts []packedDocumentPart, dest io.Writer) error {
	const batch = 16
	for start := 0; start < len(parts); start += batch {
		group := parts[start:min(start+batch, len(parts))]
		keys := make([]string, 0, len(group))
		for _, part := range group {
			if part.Size < 1 || part.Size > packedDocumentMaxCut || !strings.HasPrefix(part.Key, packedDocumentChunk) {
				return ErrMetadataRecordQuery
			}
			keys = append(keys, part.Key)
		}
		where, args := bindList("blob_key", keys)
		rows, err := reader.QueryContext(ctx, `SELECT blob_key,data FROM metadata_blobs WHERE workspace_key=? AND size<=? AND LENGTH(data)<=? AND `+where,
			append([]any{workspace, packedDocumentMaxCut, packedDocumentMaxCut}, args...)...)
		if err != nil {
			return err
		}
		bodies := make(map[string][]byte, len(group))
		for rows.Next() {
			var key string
			var raw []byte
			if err := rows.Scan(&key, &raw); err != nil {
				rows.Close()
				return err
			}
			sum := sha256.Sum256(raw)
			if key != packedDocumentChunk+hex.EncodeToString(sum[:]) {
				rows.Close()
				return ErrMetadataRecordQuery
			}
			bodies[key] = raw
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, part := range group {
			raw := bodies[part.Key]
			if len(raw) != part.Size {
				return io.ErrUnexpectedEOF
			}
			if _, err := dest.Write(raw); err != nil {
				return err
			}
		}
	}
	return nil
}

func unpackDocumentRecord(ctx context.Context, reader metadataReader, workspace string, raw []byte, admit func(int) error) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var ref domain.ContentRef
	if err := json.Unmarshal(fields[packedDocumentMarker], &ref); err != nil {
		return nil, err
	}
	body, err := loadPackedDocumentBody(ctx, reader, workspace, ref, admit)
	if err != nil {
		return nil, fmt.Errorf("load document body: %w", err)
	}
	if err := jsoniter.ConfigCompatibleWithStandardLibrary.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	delete(fields, packedDocumentMarker)
	return marshalMetadataRawObject(fields)
}

// Decode a packed row without joining the three large JSON fields or
// materializing an extra JSON copy of the latest revision.
func decodePackedDocument(ctx context.Context, reader metadataReader, workspace string, raw []byte, admit func(int) error) (domain.Document, error) {
	var doc domain.Document
	var header map[string]json.RawMessage
	if err := json.Unmarshal(raw, &header); err != nil {
		return doc, err
	}
	var ref domain.ContentRef
	if err := json.Unmarshal(header[packedDocumentMarker], &ref); err != nil {
		return doc, err
	}
	delete(header, packedDocumentMarker)
	delete(header, "content")
	var aliases []int
	if bytes.Contains(header["revisions"], documentMarkerBytes) {
		var revisions []map[string]json.RawMessage
		if err := json.Unmarshal(header["revisions"], &revisions); err != nil {
			return doc, err
		}
		for i, revision := range revisions {
			if bytes.Equal(revision[offloadMarker], []byte(`{"body":"document"}`)) {
				aliases = append(aliases, i)
				delete(revision, offloadMarker)
			}
		}
		var err error
		header["revisions"], err = marshalMetadataRawObjects(revisions)
		if err != nil {
			return doc, err
		}
	}
	raw, err := marshalMetadataRawObject(header)
	if err != nil {
		return doc, err
	}
	if err := unmarshalMetadataRecord(raw, &doc); err != nil {
		return doc, err
	}
	if ref.Size < 3 || ref.Size > metadataWorkBytes()/2 {
		return doc, ErrMetadataWorkBudget
	}
	manifest, err := readPackedDocumentManifest(ctx, reader, workspace, ref.Key)
	if err != nil {
		return doc, err
	}
	size, err := manifest.wireSize()
	if err != nil {
		return doc, err
	}
	if size != ref.Size {
		return doc, ErrMetadataRecordQuery
	}
	if err := admit(size); err != nil {
		return doc, err
	}
	for i, field := range manifest {
		if len(field.Parts) == 0 {
			continue
		}
		size, _ := field.wireSize()
		switch i {
		case 0:
			doc.Content, err = field.readString(ctx, reader, workspace, size)
		case 1:
			doc.ContentState, err = field.readString(ctx, reader, workspace, size)
		case 2:
			var rich []byte
			rich, err = field.readJSON(ctx, reader, workspace, size)
			if err == nil {
				err = unmarshalMetadataRecord(rich, &doc.ContentData)
			}
		}
		if err != nil {
			return doc, err
		}
	}
	for _, i := range aliases {
		doc.Revisions[i].Content, doc.Revisions[i].ContentState, doc.Revisions[i].ContentData = doc.Content, doc.ContentState, doc.ContentData
	}
	return doc, nil
}

func loadPackedDocumentBody(ctx context.Context, reader metadataReader, workspace string, ref domain.ContentRef, admit func(int) error) ([]byte, error) {
	if ref.Size < 3 || ref.Size > metadataWorkBytes()/2 {
		return nil, ErrMetadataWorkBudget
	}
	if err := admit(ref.Size); err != nil {
		return nil, err
	}
	body := documentRevisionWireBuffer{raw: make([]byte, ref.Size)}
	if err := streamPackedDocumentBody(ctx, reader, workspace, ref.Key, &body); err != nil {
		return nil, err
	}
	if body.used != ref.Size {
		return nil, ErrMetadataRecordQuery
	}
	return body.raw, nil
}

// Rebuild the search projection when the configured cap changes. The
// canonical Markdown remains in its manifest throughout the change.
func (s *SQLiteStore) refreshPackedDocumentSearch(ctx context.Context) error {
	if !s.db.packedDocuments.Load() {
		return nil
	}
	lastWorkspace, lastID := "", ""
	packed := s.jsonText("data", packedDocumentMarker+".key")
	for {
		var workspace, id string
		err := s.db.QueryRowContext(ctx, `SELECT workspace_key,record_key FROM workspace_metadata_records
			WHERE field='documents' AND `+packed+` IS NOT NULL AND (workspace_key>? OR (workspace_key=? AND record_key>?))
			ORDER BY workspace_key,record_key LIMIT 1`, lastWorkspace, lastWorkspace, lastID).Scan(&workspace, &id)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.refreshPackedDocumentSearchRow(ctx, workspace, id); err != nil {
			return err
		}
		lastWorkspace, lastID = workspace, id
	}
}

func (s *SQLiteStore) refreshPackedDocumentSearchRow(ctx context.Context, workspace, id string) error {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var raw []byte
	var order int
	err = tx.QueryRowContext(ctx, `SELECT data,collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`+lock, workspace, id).Scan(&raw, &order)
	if err == sql.ErrNoRows || err == nil && !isPackedDocumentRecord("documents", raw) {
		return nil
	}
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	var ref domain.ContentRef
	if err := json.Unmarshal(fields[packedDocumentMarker], &ref); err != nil {
		return err
	}
	manifest, err := readPackedDocumentManifest(ctx, tx, workspace, ref.Key)
	if err != nil {
		return err
	}
	size, err := manifest[0].wireSize()
	if err != nil || size > metadataWorkBytes()/8 {
		return ErrMetadataWorkBudget
	}
	content, err := manifest[0].readJSON(ctx, tx, workspace, size)
	if err != nil {
		return err
	}
	var text string
	if err := jsoniter.ConfigCompatibleWithStandardLibrary.Unmarshal(content, &text); err != nil {
		return err
	}
	fields["content"], err = marshalMetadataJSON(capSearchText(text, s.db.searchMaxChars))
	if err != nil {
		return err
	}
	header, err := marshalMetadataRawObject(fields)
	if err != nil {
		return err
	}
	if bytes.Equal(header, raw) {
		return nil
	}
	key := metadataRecordKey{"documents", id}
	if err := writeMetadataRecordRow(ctx, tx, workspace, key, metadataRecord{data: header, order: order}, nil); err != nil {
		return err
	}
	return tx.Commit()
}
