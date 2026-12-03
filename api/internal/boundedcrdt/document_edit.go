package boundedcrdt

import (
	"reflect"
	"unicode/utf8"

	"flow/api/internal/boundedcrdt/internal/doc"
	"flow/api/internal/boundedcrdt/internal/encoding"
	"flow/api/internal/boundedcrdt/internal/meter"
	"flow/api/internal/boundedcrdt/internal/types"
)

// InsertDocumentBlock inserts an atom into the document root and returns its V1 update.
// The returned bytes are owned by the document until Close.
func (d *Doc) InsertDocumentBlock(name string, attrs map[string]any, prepend bool) (_ []byte, err error) {
	if d == nil || d.engine == nil {
		return nil, ErrClosed
	}
	defer recoverError(&err)
	m := d.meter
	root := types.NewXmlFragment(m, d.engine.Branch(m, "prosemirror"))
	index := root.Length(m)
	if prepend {
		index = 0
	}
	txn := d.engine.WriteTxn(m)
	defer txn.Abort()
	node := root.InsertXmlElement(m, txn, index, name)
	for key, value := range attrs {
		node.SetAttributeValue(m, txn, key, value)
	}
	txn.Commit(m)
	return encoding.EncodeTransactionUpdate(m, txn), nil
}

type documentXML interface {
	Get(*meter.Meter, uint64) any
	InsertXmlText(*meter.Meter, *doc.TransactionMut, uint64) *types.XmlText
	InsertXmlElement(*meter.Meter, *doc.TransactionMut, uint64, string) *types.XmlElement
	Delete(*meter.Meter, *doc.TransactionMut, uint64, uint64)
}

// ReconcileDocumentJSON edits the installed editor tree with CRDT operations.
// It preserves unchanged nodes (and the unchanged ends of a changed text run),
// so collaborative edits can still reference those nodes and text positions.
func (d *Doc) ReconcileDocumentJSON(target map[string]any) (err error) {
	if d == nil || d.engine == nil {
		return ErrClosed
	}
	defer recoverError(&err)
	before, err := d.DocumentJSON()
	if err != nil {
		return err
	}
	m := d.meter
	root := types.NewXmlFragment(m, d.engine.Branch(m, "prosemirror"))
	txn := d.engine.WriteTxn(m)
	defer txn.Commit(m)
	return reconcileDocumentChildren(m, txn, root, before, target)
}

type documentChild struct {
	element map[string]any
	text    []map[string]any
}

func documentChildGroups(m *meter.Meter, parent map[string]any) []documentChild {
	nodes, _ := parent["content"].([]any)
	var groups []documentChild
	for _, value := range nodes {
		m.Step()
		node, _ := value.(map[string]any)
		if node["type"] != "text" {
			groups = meter.Append(m, groups, documentChild{element: node})
			continue
		}
		if len(groups) == 0 || groups[len(groups)-1].element != nil {
			groups = meter.Append(m, groups, documentChild{})
		}
		group := &groups[len(groups)-1]
		group.text = meter.Append(m, group.text, node)
	}
	return groups
}

func reconcileDocumentChildren(m *meter.Meter, txn *doc.TransactionMut, parent documentXML, before, after map[string]any) error {
	m.Enter()
	defer m.Leave()
	old, next := documentChildGroups(m, before), documentChildGroups(m, after)
	start, end := 0, 0
	for start < min(len(old), len(next)) && reflect.DeepEqual(old[start], next[start]) {
		m.Step()
		start++
	}
	for end < min(len(old), len(next))-start && reflect.DeepEqual(old[len(old)-end-1], next[len(next)-end-1]) {
		m.Step()
		end++
	}
	old, next = old[start:len(old)-end], next[start:len(next)-end]
	for i, child := range next {
		m.Step()
		index := uint64(start + i)
		var prior documentChild
		if i < len(old) {
			prior = old[i]
		}
		if child.element != nil {
			name, _ := child.element["type"].(string)
			if name == "" || name == "doc" {
				return ErrInvalidUpdate
			}
			var element *types.XmlElement
			if prior.element["type"] == name {
				element, _ = parent.Get(m, index).(*types.XmlElement)
			}
			if element == nil {
				if i < len(old) {
					parent.Delete(m, txn, index, 1)
				}
				element = parent.InsertXmlElement(m, txn, index, name)
				prior = documentChild{}
			}
			oldAttrs, _ := prior.element["attrs"].(map[string]any)
			attrs, _ := child.element["attrs"].(map[string]any)
			for key := range oldAttrs {
				if attrs[key] == nil {
					element.RemoveAttribute(m, txn, key)
				}
			}
			for key, value := range attrs {
				if value != nil && !reflect.DeepEqual(oldAttrs[key], value) {
					element.SetAttributeValue(m, txn, key, value)
				}
			}
			if err := reconcileDocumentChildren(m, txn, element, prior.element, child.element); err != nil {
				return err
			}
			continue
		}
		var span *types.XmlText
		if len(prior.text) > 0 {
			span, _ = parent.Get(m, index).(*types.XmlText)
		}
		if span == nil {
			if i < len(old) {
				parent.Delete(m, txn, index, 1)
			}
			span = parent.InsertXmlText(m, txn, index)
		}
		if err := reconcileDocumentText(m, txn, span, prior.text, child.text); err != nil {
			return err
		}
	}
	if len(old) > len(next) {
		parent.Delete(m, txn, uint64(start+len(next)), uint64(len(old)-len(next)))
	}
	return nil
}

func reconcileDocumentText(m *meter.Meter, txn *doc.TransactionMut, span *types.XmlText, before, after []map[string]any) error {
	if len(before) == 1 && len(after) == 1 && reflect.DeepEqual(before[0]["marks"], after[0]["marks"]) {
		old, _ := before[0]["text"].(string)
		next, _ := after[0]["text"].(string)
		prefix, suffix := commonDocumentText(m, old, next)
		index := uint16Width(old[:prefix])
		if count := uint16Width(old[prefix : len(old)-suffix]); count != 0 {
			if err := span.Delete(m, txn, index, count); err != nil {
				return err
			}
		}
		return span.InsertWithAttributes(m, txn, index, next[prefix:len(next)-suffix], documentMarkAttrs(m, after[0]))
	}
	if err := span.Delete(m, txn, 0, span.Length(m)); err != nil {
		return err
	}
	var index uint64
	for _, run := range after {
		text, _ := run["text"].(string)
		if err := span.InsertWithAttributes(m, txn, index, text, documentMarkAttrs(m, run)); err != nil {
			return err
		}
		index += uint16Width(text)
	}
	return nil
}

func documentMarkAttrs(m *meter.Meter, node map[string]any) types.Attrs {
	marks, _ := node["marks"].([]any)
	attrs := meter.MakeMap[types.Attrs, string, any](m, uint64(len(marks)))
	for _, value := range marks {
		mark, _ := value.(map[string]any)
		name, _ := mark["type"].(string)
		if name != "" {
			properties, ok := mark["attrs"].(map[string]any)
			if !ok {
				properties = meter.MakeMap[map[string]any, string, any](m, 0)
			}
			meter.Set(m, attrs, name, any(properties))
		}
	}
	return attrs
}

func uint16Width(text string) uint64 {
	var count uint64
	for _, r := range text {
		count++
		if r >= 1<<16 {
			count++
		}
	}
	return count
}

func commonDocumentText(m *meter.Meter, old, next string) (prefix, suffix int) {
	for prefix < min(len(old), len(next)) && old[prefix] == next[prefix] {
		m.Step()
		prefix++
	}
	for prefix > 0 && prefix < len(old) && !utf8.RuneStart(old[prefix]) {
		prefix--
	}
	for suffix < min(len(old), len(next))-prefix && old[len(old)-suffix-1] == next[len(next)-suffix-1] {
		m.Step()
		suffix++
	}
	for suffix > 0 && !utf8.RuneStart(old[len(old)-suffix]) {
		suffix--
	}
	return prefix, suffix
}
