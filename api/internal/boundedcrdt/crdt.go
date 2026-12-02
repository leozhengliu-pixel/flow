// Package boundedcrdt provides the temporary, admitted CRDT documents used by
// bounded metadata callbacks. The legacy dependency remains unchanged.
package boundedcrdt

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"flow/api/internal/boundedcrdt/internal/block"
	"flow/api/internal/boundedcrdt/internal/doc"
	"flow/api/internal/boundedcrdt/internal/encoding"
	"flow/api/internal/boundedcrdt/internal/meter"
	"flow/api/internal/boundedcrdt/internal/types"
)

type Admission = meter.Admission

var ErrInvalidUpdate = errors.New("invalid collaboration update")
var ErrInvalidState = fmt.Errorf("%w: invalid collaboration state", ErrInvalidUpdate)
var ErrClosed = meter.ErrClosed
var ErrRuntimeLayout = meter.ErrRuntimeLayout

// CheckRuntime reports whether the process can admit the pinned engine's
// native map operations. Unsupported runtimes remain safe to import.
func CheckRuntime() error { return meter.RuntimeError() }

// Doc owns its admitted engine, decoder, and extracted trees until Close.
// Like a request callback, it is used by one goroutine at a time.
type Doc struct {
	engine *doc.Doc
	meter  *meter.Meter
	ctx    context.Context
	admit  Admission
}

func recoverError(err *error) {
	if value := recover(); value != nil {
		if abort, ok := value.(*meter.Abort); ok {
			*err = abort.Err
		} else {
			*err = ErrInvalidUpdate
		}
	}
}

func NewDoc(ctx context.Context, admit Admission) (_ *Doc, err error) {
	m, err := meter.NewMeter(ctx, admit)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			m.Close()
		}
	}()
	defer recoverError(&err)
	engine := doc.NewDoc(m)
	return &Doc{engine: engine, meter: m, ctx: ctx, admit: admit}, nil
}

func (d *Doc) Close() {
	if d != nil {
		d.engine = nil
		d.meter.Close()
		d.ctx = nil
		d.admit = nil
	}
}

func (d *Doc) ApplyState(state string) (err error) {
	return d.applyState(state, false)
}

// ApplyCompleteState is for persistence logs whose dependencies must already
// be present. On error the caller must discard the document.
func (d *Doc) ApplyCompleteState(state string) error {
	return d.applyState(state, true)
}

func (d *Doc) applyState(state string, complete bool) (err error) {
	if d == nil || d.engine == nil {
		return ErrClosed
	}
	if state == "" {
		return nil
	}
	scratch, err := meter.NewMeter(d.ctx, d.admit)
	if err != nil {
		return err
	}
	defer scratch.Close()
	defer recoverError(&err)
	// DecodeString's output capacity and its possible input string conversion
	// are separate from the engine's subsequently admitted allocations.
	scratch.Reserve(meter.Add(64, meter.Add(uint64(base64.StdEncoding.DecodedLen(len(state))), uint64(len(state)))))
	decoder := base64.StdEncoding
	if complete {
		decoder = decoder.Strict()
	}
	raw, decodeErr := decoder.DecodeString(state)
	if decodeErr != nil {
		return ErrInvalidState
	}
	if complete {
		return d.ApplyCompleteUpdate(raw)
	}
	return d.ApplyUpdate(raw)
}

// ApplyCompleteUpdate applies a binary V1 snapshot whose dependencies must
// already be present. The caller discards the document on failure.
func (d *Doc) ApplyCompleteUpdate(raw []byte) (err error) {
	if d == nil || d.engine == nil {
		return ErrClosed
	}
	defer recoverError(&err)
	if err := encoding.ApplyCompleteUpdate(d.meter, d.engine, raw); err != nil {
		return ErrInvalidUpdate
	}
	t := d.engine.ReadTxn(d.meter)
	defer t.Close(d.meter)
	if encoding.HasPending(d.meter, t) {
		return ErrInvalidUpdate
	}
	return nil
}

// CoversUpdate checks whether the snapshot already represents the update's
// client clocks and deletes. A malformed update is never covered.
func (d *Doc) CoversUpdate(raw []byte) (_ bool, err error) {
	if d == nil || d.engine == nil {
		return false, ErrClosed
	}
	defer recoverError(&err)
	m, err := meter.NewMeter(d.ctx, d.admit)
	if err != nil {
		return false, err
	}
	defer m.Close()
	encoded, rest, err := encoding.DecodeUpdate(m, raw)
	if err != nil || len(rest) != 0 {
		return false, nil
	}
	t := d.engine.ReadTxn(m)
	defer t.Close(m)
	return encoded.CoveredBy(m, t.Store(m)), nil
}

// EncodeState returns a V1 snapshot. The document owns the returned string
// until it closes, so the caller keeps the document alive while using it.
func (d *Doc) EncodeState() (_ string, err error) {
	if d == nil || d.engine == nil {
		return "", ErrClosed
	}
	defer recoverError(&err)
	raw := encoding.EncodeStateAsUpdate(d.meter, d.engine)
	size := base64.StdEncoding.EncodedLen(len(raw))
	d.meter.Reserve(meter.Add(uint64(size), 4096))
	var encoded strings.Builder
	encoded.Grow(size)
	writer := base64.NewEncoder(base64.StdEncoding, &encoded)
	_, _ = writer.Write(raw)
	_ = writer.Close()
	return encoded.String(), nil
}

// WriteState writes a full binary V1 snapshot without a document-sized
// encoding buffer. The writer must consume each slice before returning.
func (d *Doc) WriteState(out io.Writer) (err error) {
	if d == nil || d.engine == nil {
		return ErrClosed
	}
	defer recoverError(&err)
	scratch, err := meter.NewMeter(d.ctx, d.admit)
	if err != nil {
		return err
	}
	defer scratch.Close()
	return encoding.WriteStateAsUpdate(scratch, d.engine, out)
}

func (d *Doc) ApplyUpdate(raw []byte) (err error) {
	defer recoverError(&err)
	if d == nil || d.engine == nil {
		return ErrClosed
	}
	d.meter.Check()
	if err := encoding.ApplyUpdate(d.meter, d.engine, raw); err != nil {
		return ErrInvalidUpdate
	}
	d.meter.Check()
	return nil
}

// VisitPlainParagraphs exposes borrowed, unformatted text segments without
// building an XML string or a JSON tree. The checkpoint caller must fall back
// to a full save when it cannot verify this document shape.
func (d *Doc) VisitPlainParagraphs(paragraph func() bool, text func(string) bool) (_ bool, err error) {
	if d == nil || d.engine == nil {
		return false, ErrClosed
	}
	defer recoverError(&err)
	m, err := meter.NewMeter(d.ctx, d.admit)
	if err != nil {
		return false, err
	}
	defer m.Close()
	root := d.engine.Branch(m, "prosemirror")
	if len(root.Map) != 0 {
		return false, nil
	}
	count := 0
	for item := root.Start; item != nil; item = item.Right {
		m.Step()
		if item.IsDeleted(m) {
			continue
		}
		node := item.Content.Branch
		if item.Content.Kind != block.KindType || node == nil || node.TypeRef != block.TypeRefXmlElement ||
			node.Name != "paragraph" || len(node.Map) != 0 || !paragraph() {
			return false, nil
		}
		count++
		hasText := false
		for child := node.Start; child != nil; child = child.Right {
			m.Step()
			if child.IsDeleted(m) {
				continue
			}
			span := child.Content.Branch
			if child.Content.Kind != block.KindType || span == nil || span.TypeRef != block.TypeRefXmlText || len(span.Map) != 0 {
				return false, nil
			}
			for part := span.Start; part != nil; part = part.Right {
				m.Step()
				if part.IsDeleted(m) {
					continue
				}
				if part.Content.Kind != block.KindString || !text(part.Content.Str) {
					return false, nil
				}
				hasText = hasText || part.Content.Str != ""
			}
		}
		if !hasText {
			return false, nil
		}
	}
	return count > 0, nil
}

func (d *Doc) MentionDocument() (_ map[string]any, err error) {
	defer recoverError(&err)
	if d == nil || d.engine == nil {
		return nil, ErrClosed
	}
	d.meter.Check()
	m := d.meter
	var children func(interface {
		Range(*meter.Meter, func(uint64, any) bool)
	}) []any
	children = func(parent interface {
		Range(*meter.Meter, func(uint64, any) bool)
	}) []any {
		m.Enter()
		defer m.Leave()
		result := meter.MakeSlice[[]any, any](m, 0, 0)
		parent.Range(m, func(_ uint64, child any) bool {
			m.Step()
			if element, ok := child.(*types.XmlElement); ok {
				attrs := meter.MakeMap[map[string]any, string, any](m, 0)
				for key, value := range element.Attributes(m) {
					m.Step()
					meter.Set(m, attrs, key, any(value))
				}
				node := meter.MakeMap[map[string]any, string, any](m, 3)
				meter.Set(m, node, "type", any(element.NodeName(m)))
				meter.Set(m, node, "attrs", any(attrs))
				meter.Set(m, node, "content", any(children(element)))
				result = meter.Append(m, result, any(node))
			}
			return true
		})
		return result
	}
	root := meter.MakeMap[map[string]any, string, any](m, 2)
	meter.Set(m, root, "type", any("doc"))
	fragment := types.NewXmlFragment(m, d.engine.Branch(m, "prosemirror"))
	meter.Set(m, root, "content", any(children(fragment)))
	return root, nil
}

// DecodeJSON preserves encoding/json's acceptance and values while keeping
// its output and parsing work owned until release is called.
func DecodeJSON(ctx context.Context, admit Admission, raw []byte) (value any, release func(), err error) {
	m, err := meter.NewMeter(ctx, admit)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			m.Close()
		}
	}()
	defer recoverError(&err)
	if err := meter.Unmarshal(m, raw, &value); err != nil {
		return nil, nil, ErrInvalidUpdate
	}
	return value, m.Close, nil
}
