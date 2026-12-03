package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"flow/api/internal/boundedcrdt"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

var errInvalidDocumentDelta = errors.New("invalid or unsupported document snapshot delta")

func validDocumentDeltaInput(input documentInput) bool {
	delta := input.SnapshotDelta
	return delta != nil && input.ExpectedVersion != nil && input.ExpectedContentVersion != nil &&
		input.Content == nil && input.ContentData == nil && input.ContentState == nil &&
		input.TemplateID == nil && input.Title == nil && input.Icon == nil && input.Color == nil &&
		input.ProjectIDs == nil && input.TeamIDs == nil && input.IssueID == nil &&
		input.SubscriberIDs == nil && input.Favorite == nil && input.Archived == nil &&
		delta.StateUpdate != "" && len(input.DocumentUpdateIDs) <= 128
}

// The one-entry cache holds the last acknowledged body or its installed base.
// A miss can always replay the bounded durable log. The cache is never a
// source of authority for the version, receipt, or permissions.
type documentSnapshotCache struct {
	mu    sync.Mutex
	entry *documentSnapshotEntry
}

type documentSnapshotEntry struct {
	key     documentSnapshotKey
	body    documentSnapshot
	refs    int
	release func()
	expires time.Time
}

type documentSnapshotKey struct {
	workspace, id, receipt  string
	version, contentVersion int64
}

type documentSnapshot struct {
	content, data, state, pendingState string
	binaryState                        []byte
	contentWidth                       int64
	dataDigest                         [32]byte
	baseContentDigest, baseDataDigest  [32]byte
	packed                             *domain.ContentRef
	inline                             bool
	inlineBase                         *store.DocumentCheckpointStreams
	aliasedRevisions                   []string
	updateBytes                        int
	currentRevision                    bool
	structuralEdit                     bool
	deriveProjections                  bool
	editedAt                           time.Time
	editor                             domain.User
}

func (c *documentSnapshotCache) get(key documentSnapshotKey) (documentSnapshot, func(), bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entry
	if entry == nil || entry.key != key {
		return documentSnapshot{}, func() {}, false
	}
	entry.refs++
	entry.expires = time.Now().Add(time.Minute)
	return entry.body, sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		entry.close()
	}), true
}

func (s *server) cacheDocumentSnapshot(ctx context.Context, key documentSnapshotKey, body documentSnapshot) {
	size := len(body.content) + len(body.data) + len(body.state) + len(body.pendingState) + 1024
	if size > 128<<20 {
		return
	}
	release, err := s.store.RetainDocumentSnapshot(ctx, size)
	if err != nil {
		return
	}
	c := &s.documentSnapshots
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evict()
	c.entry = &documentSnapshotEntry{key: key, body: body, refs: 1, release: release, expires: time.Now().Add(time.Minute)}
}

func (c *documentSnapshotCache) forget(key documentSnapshotKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entry != nil && c.entry.key == key {
		c.evict()
	}
}

func (c *documentSnapshotCache) releaseIdle(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entry != nil && now.After(c.entry.expires) {
		c.evict()
	}
}

func (c *documentSnapshotCache) evict() {
	if c.entry != nil {
		c.entry.close()
		c.entry = nil
	}
}

func (e *documentSnapshotEntry) close() {
	e.refs--
	if e.refs == 0 {
		e.body = documentSnapshot{}
		e.release()
	}
}

func (s *server) loadDocumentSnapshot(ctx context.Context, key documentSnapshotKey, stateOnly bool) (documentSnapshot, func(), error) {
	// The canonical row is selected only after the document's policy checks.
	// Keep its size probe and byte read in the same database snapshot.
	view, err := s.store.BeginDocumentCheckpointBase(ctx, key.workspace, key.id, key.version, key.contentVersion, stateOnly)
	if err != nil {
		return documentSnapshot{}, nil, err
	}
	body := documentSnapshot{
		content: view.Content, data: view.Data, state: view.State, currentRevision: view.CurrentRevision,
		packed: view.Packed, inline: view.Inline, aliasedRevisions: view.AliasedRevisions, binaryState: view.BinaryState,
		inlineBase: view.InlineStreams,
	}
	if stateOnly && (view.Packed != nil || view.Inline) {
		return body, view.Close, nil
	}
	body.contentWidth = documentJSONStringWidth(body.content)
	body.dataDigest = sha256.Sum256([]byte(body.data))
	body.baseContentDigest, body.baseDataDigest = sha256.Sum256([]byte(body.content)), body.dataDigest
	return body, view.Close, nil
}

func spliceBounds(base string, splice *domain.DocumentSplice) bool {
	return splice.Offset >= 0 && splice.Offset <= len(base) && splice.Delete >= 0 &&
		splice.Delete <= len(base)-splice.Offset &&
		(splice.Offset == len(base) || utf8.RuneStart(base[splice.Offset])) &&
		(splice.Offset+splice.Delete == len(base) || utf8.RuneStart(base[splice.Offset+splice.Delete]))
}

func spliceDocumentString(base string, splice *domain.DocumentSplice) string {
	return base[:splice.Offset] + splice.Insert + base[splice.Offset+splice.Delete:]
}

// A splice confined to plain text needs no full JSON scan. Escaped strings
// and structural changes use the general validator.
func documentTextSplice(base string, patch *domain.DocumentSplice) bool {
	const prefix = `"text":"`
	quote := strings.LastIndexByte(base[:patch.Offset], '"')
	if quote < len(prefix)-1 || !strings.HasSuffix(base[:quote+1], prefix) {
		return false
	}
	field := quote + 1 - len(prefix)
	// In canonical JSON a property is preceded by an opening brace or
	// comma. A quoted string containing this spelling escapes its quotes.
	if field == 0 || base[field-1] != '{' && base[field-1] != ',' {
		return false
	}
	if strings.ContainsAny(base[quote+1:patch.Offset+patch.Delete], "\"\\") {
		return false
	}
	raw := `"` + patch.Insert + `"`
	var insert string
	if json.Unmarshal([]byte(raw), &insert) != nil {
		return false
	}
	encoded, err := json.Marshal(insert)
	return err == nil && string(encoded) == raw
}

// The validator borrows work for one CRDT engine until its document folds,
// another document needs it, or the cache goes idle. Its key advances only
// when the new patch commits. Reads and recovery replay the durable log.
type documentCheckpointValidator struct {
	mu      sync.Mutex
	key     documentSnapshotKey
	doc     *boundedcrdt.Doc
	ctx     context.Context
	cancel  context.CancelFunc
	expires time.Time
}

func (v *documentCheckpointValidator) clear() {
	if v.doc != nil {
		v.doc.Close()
		v.cancel()
		v.doc = nil
	}
	v.key = documentSnapshotKey{}
	v.ctx = nil
}

func (v *documentCheckpointValidator) releaseIdle(now time.Time) {
	if v.mu.TryLock() {
		defer v.mu.Unlock()
		if now.After(v.expires) {
			v.clear()
		}
	}
}

// take hands the already validated engine to the fold for this exact receipt.
// Simultaneous requests can rebuild from the log if they need the same base.
func (v *documentCheckpointValidator) take(ctx context.Context, key documentSnapshotKey) (*boundedcrdt.Doc, func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.doc == nil || v.key != key || v.ctx.Err() != nil {
		return nil, nil
	}
	doc, cancel := v.doc, v.cancel
	v.doc, v.ctx, v.cancel = nil, nil, nil
	v.key = documentSnapshotKey{}
	stop := context.AfterFunc(ctx, cancel)
	return doc, func() {
		stop()
		doc.Close()
		cancel()
	}
}

func (s *server) validateAndStageCheckpoint(ctx context.Context, read *store.DocumentRead, key documentSnapshotKey, body, next documentSnapshot, edits []documentCheckpointPayload, update string, payload []byte, collaboration store.DocumentCollaborationUpdate) (store.DocumentCheckpoint, error) {
	v := &s.documentValidator
	v.mu.Lock()
	defer v.mu.Unlock()
	rebuild := v.doc == nil || v.key != key || v.ctx.Err() != nil
	if rebuild {
		v.clear()
		v.ctx, v.cancel = context.WithCancel(context.Background())
		limit := uint64(min(s.store.MetadataRecordBytesLimit()*4, 384<<20))
		doc, err := boundedcrdt.NewDoc(v.ctx, s.documentCRDTAdmission(v.ctx, limit))
		if err != nil {
			v.cancel()
			return store.DocumentCheckpoint{}, err
		}
		v.doc = doc
	}
	stop := context.AfterFunc(ctx, v.cancel)
	defer stop()
	if rebuild {
		if err := replayCheckpointState(v.doc, body.state, edits); err != nil {
			v.clear()
			return store.DocumentCheckpoint{}, err
		}
	}
	if err := v.doc.ApplyCompleteState(update); err != nil {
		v.clear()
		return store.DocumentCheckpoint{}, err
	}
	if err := verifyCheckpointBody(v.doc, next); err != nil {
		v.clear()
		return store.DocumentCheckpoint{}, err
	}
	receipt, err := s.store.StageDocumentCheckpoint(ctx, read, key.id, key.receipt, payload, collaboration)
	if err != nil {
		v.clear()
		return receipt, err
	}
	key.receipt = receipt.Receipt
	v.key, v.expires = key, time.Now().Add(documentCheckpointIdle)
	return receipt, nil
}

// Compare both wire projections to the same CRDT. Rich content that needs
// Tiptap-specific rendering uses the full-save path.
func verifyCheckpointBody(doc *boundedcrdt.Doc, body documentSnapshot) error {
	markdown, rich := body.content, body.data
	take := func(value *string, prefix string) bool {
		if !strings.HasPrefix(*value, prefix) {
			return false
		}
		*value = (*value)[len(prefix):]
		return true
	}
	if !take(&rich, `{"content":[`) {
		return errInvalidDocumentDelta
	}
	first := true
	ok, err := doc.VisitPlainParagraphs(func() bool {
		if !first && (!take(&markdown, "\n\n") || !take(&rich, `","type":"text"}],"type":"paragraph"},`)) {
			return false
		}
		first = false
		return take(&rich, `{"content":[{"text":"`)
	}, func(text string) bool {
		// Escapes, formatting and block punctuation need the full writer.
		return checkpointPlainText(text) && take(&markdown, text) && take(&rich, text)
	})
	if err != nil {
		return err
	}
	if !ok || markdown != "" || rich != `","type":"text"}],"type":"paragraph"}],"type":"doc"}` {
		return errInvalidDocumentDelta
	}
	return nil
}

func checkpointPlainText(text string) bool {
	return !strings.ContainsAny(text, "\"\\`*_[]~<>&\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f") &&
		!strings.Contains(text, "\u2028") && !strings.Contains(text, "\u2029")
}

// Verified plain paragraphs have one deterministic Markdown and rich JSON
// representation. Keep the output borrowed until it reaches the chunk writer.
func walkCheckpointProjections(doc *boundedcrdt.Doc, proof *documentCheckpointProof, wireMarkdown bool, markdown, rich func(string) error) error {
	var markdownBytes, richBytes int
	var outputErr error
	write := func(out func(string) error, size *int, limit int, value string) bool {
		if len(value) > limit-*size {
			return false
		}
		*size += len(value)
		if out != nil {
			outputErr = out(value)
		}
		return outputErr == nil
	}
	markdownLimit, separator := proof.ContentBytes, "\n\n"
	if wireMarkdown {
		markdownLimit, separator = int(proof.WireContentBytes), `\n\n`
	}
	richText := func(value string) bool { return write(rich, &richBytes, proof.RichBytes, value) }
	markdownText := func(value string) bool { return write(markdown, &markdownBytes, markdownLimit, value) }
	if wireMarkdown && !markdownText(`"`) {
		return errors.Join(errInvalidDocumentDelta, outputErr)
	}
	if !richText(`{"content":[`) {
		return errors.Join(errInvalidDocumentDelta, outputErr)
	}
	first := true
	ok, err := doc.VisitPlainParagraphs(func() bool {
		if !first && (!markdownText(separator) || !richText(`","type":"text"}],"type":"paragraph"},`)) {
			return false
		}
		first = false
		return richText(`{"content":[{"text":"`)
	}, func(text string) bool {
		return checkpointPlainText(text) && markdownText(text) && richText(text)
	})
	if err != nil {
		return err
	}
	if !ok || wireMarkdown && !markdownText(`"`) || !richText(`","type":"text"}],"type":"paragraph"}],"type":"doc"}`) ||
		markdownBytes != markdownLimit || richBytes != proof.RichBytes {
		return errors.Join(errInvalidDocumentDelta, outputErr)
	}
	return nil
}

func (s *server) streamCheckpointProjections(ctx context.Context, doc *boundedcrdt.Doc, proof *documentCheckpointProof) (string, bool, *store.DocumentCheckpointStreams, func(), error) {
	if proof == nil || proof.ContentBytes < 1 || proof.RichBytes < 1 ||
		int64(proof.ContentBytes) > s.documentBodyLimit()-int64(proof.RichBytes) ||
		proof.WireContentBytes < 2 || proof.WireContentBytes > s.documentBodyLimit() {
		return "", false, nil, nil, errInvalidDocumentDelta
	}
	chars := min(s.store.DocumentCheckpointSearchLimit(), proof.ContentBytes)
	release, err := s.store.AdmitRequestBodyWork(ctx, int64(chars)*8+64<<10)
	if err != nil {
		return "", false, nil, nil, err
	}
	var search strings.Builder
	contentDigest, dataDigest := sha256.New(), sha256.New()
	err = walkCheckpointProjections(doc, proof, false, func(text string) error {
		writeCheckpointPieces(contentDigest, []string{text})
		if chars == 0 {
			return ctx.Err()
		}
		for i := range text {
			if chars == 0 {
				text = text[:i]
				break
			}
			chars--
		}
		search.WriteString(text)
		return ctx.Err()
	}, func(text string) error {
		writeCheckpointPieces(dataDigest, []string{text})
		return ctx.Err()
	})
	if err != nil {
		release()
		return "", false, nil, nil, err
	}
	var contentSum, dataSum [32]byte
	contentDigest.Sum(contentSum[:0])
	dataDigest.Sum(dataSum[:0])
	changed := contentSum != proof.BaseContent || dataSum != proof.BaseData
	writeTo := func(out io.Writer) func(string) error {
		return func(text string) error {
			_, err := io.WriteString(out, text)
			return err
		}
	}
	streams := &store.DocumentCheckpointStreams{
		Markdown:     func(out io.Writer) error { return walkCheckpointProjections(doc, proof, true, writeTo(out), nil) },
		MarkdownText: func(out io.Writer) error { return walkCheckpointProjections(doc, proof, false, writeTo(out), nil) },
		Rich:         func(out io.Writer) error { return walkCheckpointProjections(doc, proof, false, nil, writeTo(out)) },
		State:        doc.WriteState,
	}
	return search.String(), changed, streams, release, nil
}

func (s *server) documentCRDTAdmission(ctx context.Context, limit uint64) boundedcrdt.Admission {
	var used uint64
	return func(size uint64) (func(), error) {
		if size > limit-used {
			return nil, store.ErrMetadataWorkBudget
		}
		release, err := s.store.AdmitRequestBodyWork(ctx, int64(size))
		if err != nil {
			return nil, err
		}
		used += size
		return func() {
			used -= size
			release()
		}, nil
	}
}

func replayCheckpointState(doc *boundedcrdt.Doc, base string, edits []documentCheckpointPayload) error {
	if err := doc.ApplyCompleteState(base); err != nil {
		return err
	}
	for _, edit := range edits {
		if err := doc.ApplyCompleteState(edit.Delta.StateUpdate); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) replayCheckpointProjections(ctx context.Context, body documentSnapshot, edits []documentCheckpointPayload) (documentSnapshot, func(), error) {
	content := checkpointProjection{pieces: []string{body.content}, size: len(body.content)}
	data := checkpointProjection{pieces: []string{body.data}, size: len(body.data)}
	contentChanged, dataChanged := false, false
	digest := body.dataDigest
	for _, edit := range edits {
		if err := ctx.Err(); err != nil {
			return documentSnapshot{}, nil, err
		}
		if patch := edit.Delta.Content; patch != nil {
			removedWidth, ok := content.splice(patch)
			if !ok {
				return documentSnapshot{}, nil, errInvalidDocumentDelta
			}
			body.contentWidth += documentJSONStringWidth(patch.Insert) - removedWidth
			contentChanged = true
		}
		if patch := edit.Delta.Data; patch != nil {
			if edit.Delta.DataBase != hex.EncodeToString(digest[:]) {
				return documentSnapshot{}, nil, errInvalidDocumentDelta
			}
			if _, ok := data.splice(patch); !ok {
				return documentSnapshot{}, nil, errInvalidDocumentDelta
			}
			digest = data.digest()
			dataChanged = true
		}
		body.updateBytes += len(edit.Delta.StateUpdate)
	}
	if body.updateBytes != 0 && body.state == "" {
		return documentSnapshot{}, nil, errInvalidDocumentDelta
	}
	release, err := s.store.AdmitRequestBodyWork(ctx, int64(content.size+data.size+len(body.state))+store.MaxDocumentCheckpointBytes)
	if err != nil {
		return documentSnapshot{}, nil, err
	}
	if contentChanged {
		body.content = content.join()
	}
	if dataChanged {
		body.data, body.dataDigest = data.join(), digest
	}
	return body, release, nil
}

// Each patch adds at most two pieces. Until the final join they are slices
// of the installed projections or strings from the admitted checkpoint log.
type checkpointProjection struct {
	pieces []string
	size   int
}

func (p *checkpointProjection) splice(patch *domain.DocumentSplice) (int64, bool) {
	start, end := patch.Offset, patch.Offset+patch.Delete
	if start < 0 || start > p.size || patch.Delete < 0 || patch.Delete > p.size-start || !utf8.ValidString(patch.Insert) {
		return 0, false
	}
	next := make([]string, 0, len(p.pieces)+2)
	push := func(piece string) {
		if piece != "" {
			next = append(next, piece)
		}
	}
	inserted, offset := false, 0
	var removedWidth int64
	for _, piece := range p.pieces {
		limit := offset + len(piece)
		if limit <= start || offset >= end && inserted {
			push(piece)
		} else {
			left, right := max(0, start-offset), min(len(piece), end-offset)
			if left < len(piece) && !utf8.RuneStart(piece[left]) || right < len(piece) && !utf8.RuneStart(piece[right]) {
				return 0, false
			}
			push(piece[:left])
			if !inserted {
				push(patch.Insert)
				inserted = true
			}
			removedWidth += documentJSONStringWidth(piece[left:right]) - 2
			push(piece[right:])
		}
		offset = limit
	}
	if !inserted {
		push(patch.Insert)
	}
	p.pieces = next
	p.size += len(patch.Insert) - patch.Delete
	return removedWidth + 2, true
}

func (p checkpointProjection) join() string {
	return strings.Join(p.pieces, "")
}

func (p checkpointProjection) digest() [32]byte {
	digest := sha256.New()
	var result [32]byte
	writeCheckpointPieces(digest, p.pieces)
	digest.Sum(result[:0])
	return result
}

func writeCheckpointPieces(digest hash.Hash, pieces []string) {
	var buffer [16 << 10]byte
	for _, piece := range pieces {
		for piece != "" {
			n := copy(buffer[:], piece)
			_, _ = digest.Write(buffer[:n])
			piece = piece[n:]
		}
	}
}

func (s *server) applySnapshotDelta(ctx context.Context, body documentSnapshot, delta *domain.DocumentSnapshotDelta, staging bool) (documentSnapshot, func(), error) {
	contentWidth := body.contentWidth
	dataSize := len(body.data)
	structural := false
	if patch := delta.Content; patch != nil {
		if !spliceBounds(body.content, patch) || !utf8.ValidString(patch.Insert) {
			return documentSnapshot{}, nil, errInvalidDocumentDelta
		}
		contentWidth += documentJSONStringWidth(patch.Insert) - documentJSONStringWidth(body.content[patch.Offset:patch.Offset+patch.Delete])
	}
	if patch := delta.Data; patch != nil {
		if delta.DataBase != hex.EncodeToString(body.dataDigest[:]) ||
			!spliceBounds(body.data, patch) || !utf8.ValidString(patch.Insert) {
			return documentSnapshot{}, nil, errInvalidDocumentDelta
		}
		structural = !documentTextSplice(body.data, patch)
		dataSize += len(patch.Insert) - patch.Delete
	}
	if delta.StateUpdate != "" {
		if body.state == "" {
			return documentSnapshot{}, nil, errInvalidDocumentDelta
		}
		body.updateBytes += len(delta.StateUpdate)
	}
	stateSize := len(body.state) + body.updateBytes
	if staging {
		bodySize := contentWidth + int64(dataSize+stateSize) + 128
		if bodySize > s.documentBodyLimit() {
			return documentSnapshot{}, nil, errDocumentBodyTooLarge
		}
		previousSize := body.contentWidth + int64(len(body.data)+len(body.state)) + 128
		if max(bodySize, previousSize) > s.store.DocumentCheckpointFoldLimit() {
			return documentSnapshot{}, nil, errInvalidDocumentDelta
		}
	}
	release, err := s.store.AdmitRequestBodyWork(ctx, contentWidth+int64(dataSize+stateSize)*2+store.MaxDocumentCheckpointBytes)
	if err != nil {
		return documentSnapshot{}, nil, err
	}
	body.contentWidth = contentWidth
	body.pendingState = ""
	if patch := delta.Content; patch != nil {
		body.content = spliceDocumentString(body.content, patch)
	}
	if patch := delta.Data; patch != nil {
		body.data = spliceDocumentString(body.data, patch)
		if staging && structural {
			_, closeDecode, err := s.decodeCheckpointRichData(ctx, body.data)
			if err != nil {
				release()
				return documentSnapshot{}, nil, err
			}
			closeDecode()
		}
		body.structuralEdit = body.structuralEdit || structural
		body.dataDigest = sha256.Sum256([]byte(body.data))
	}
	return body, release, nil
}

func (s *server) decodeCheckpointRichData(ctx context.Context, raw string) (map[string]any, func(), error) {
	// Checkpoint acceptance verifies the plain paragraph projection. Borrow
	// these immutable text slices while rebuilding the small native tree.
	const paragraph = `{"content":[{"text":"`
	paragraphs := strings.Count(raw, paragraph)
	if paragraphs > 0 && strings.HasPrefix(raw, `{"content":[`+paragraph) {
		release, err := s.store.AdmitRequestBodyWork(ctx, int64(paragraphs)*1024+8192)
		if err != nil {
			return nil, nil, err
		}
		data, err := checkpointPlainRichData(ctx, raw, paragraphs)
		if err == nil && data != nil {
			return data, release, nil
		}
		release()
		if err != nil {
			return nil, nil, err
		}
	}
	// Receipts written before projection verification may contain general
	// rich text. Use the same bounded decoder as full snapshot validation.
	closeRaw, err := s.store.AdmitRequestBodyWork(ctx, int64(len(raw))+8192)
	if err != nil {
		return nil, nil, err
	}
	defer closeRaw()
	value, release, err := boundedcrdt.DecodeJSON(ctx, func(size uint64) (func(), error) {
		if size > uint64(s.store.MetadataRecordBytesLimit())*16 {
			return nil, store.ErrMetadataWorkBudget
		}
		return s.store.AdmitRequestBodyWork(ctx, int64(size))
	}, []byte(raw))
	if errors.Is(err, boundedcrdt.ErrInvalidUpdate) {
		return nil, nil, errInvalidDocumentDelta
	}
	if err != nil {
		return nil, nil, err
	}
	data, ok := value.(map[string]any)
	if !ok {
		release()
		return nil, nil, errInvalidDocumentDelta
	}
	return data, release, nil
}

func checkpointPlainRichData(ctx context.Context, raw string, count int) (map[string]any, error) {
	const (
		root      = `{"content":[`
		paragraph = `{"content":[{"text":"`
		end       = `,"type":"text"}],"type":"paragraph"}`
	)
	raw = raw[len(root):]
	content := make([]any, 0, count)
	for range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		prefix, ok := strings.CutPrefix(raw, paragraph)
		if !ok {
			return nil, nil
		}
		text, suffix, ok := strings.Cut(prefix, `"`)
		if !ok || strings.ContainsAny(text, "\\\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f") ||
			!utf8.ValidString(text) {
			return nil, nil
		}
		raw, ok = strings.CutPrefix(suffix, end)
		if !ok {
			return nil, nil
		}
		content = append(content, map[string]any{"type": "paragraph", "content": []any{
			map[string]any{"type": "text", "text": text},
		}})
		if raw == `],"type":"doc"}` {
			return map[string]any{"type": "doc", "content": content}, nil
		}
		raw, ok = strings.CutPrefix(raw, ",")
		if !ok {
			return nil, nil
		}
	}
	return nil, nil
}

func documentJSONStringWidth(text string) int64 {
	width := int64(len(text)) + 2 + 3*int64(strings.Count(text, "\u2028")+strings.Count(text, "\u2029"))
	for i := 0; i < len(text); {
		index := strings.IndexAny(text[i:], "\"\\\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f")
		if index < 0 {
			break
		}
		i += index
		switch text[i] {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			width++
		default:
			width += 5
		}
		i++
	}
	return width
}
