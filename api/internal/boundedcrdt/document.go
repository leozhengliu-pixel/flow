package boundedcrdt

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/boundedcrdt/internal/block"
	"flow/api/internal/boundedcrdt/internal/encoding"
	"flow/api/internal/boundedcrdt/internal/meter"
)

// ValidateDocumentUpdate checks the complete wire frame without loading the
// document. The result indicates whether the edit may change mention identity.
func ValidateDocumentUpdate(ctx context.Context, admit Admission, raw []byte) (_ bool, err error) {
	m, err := meter.NewMeter(ctx, admit)
	if err != nil {
		return false, err
	}
	defer m.Close()
	defer recoverError(&err)
	update, rest, err := encoding.DecodeUpdate(m, raw)
	if err != nil || len(rest) != 0 {
		return false, ErrInvalidUpdate
	}
	possibleMention := false
	for _, blocks := range update.Blocks {
		for _, entry := range blocks {
			m.Step()
			item := entry.Item
			if item == nil {
				continue
			}
			if item.ParentSub != nil {
				switch *item.ParentSub {
				case "id", "userId", "mentionType", "entityType", "type", "kind":
					possibleMention = true
				}
			}
			if item.Content.Branch != nil && item.Content.Branch.Name == "mention" {
				possibleMention = true
			}
		}
	}
	return possibleMention, nil
}

func (d *Doc) HasPending() (_ bool, err error) {
	if d == nil || d.engine == nil {
		return false, ErrClosed
	}
	defer recoverError(&err)
	t := d.engine.ReadTxn(d.meter)
	defer t.Close(d.meter)
	return encoding.HasPending(d.meter, t), nil
}

// DocumentJSON projects the editor XML, including typed attributes and
// formatted text runs. Its borrowed strings remain charged until Doc.Close.
func (d *Doc) DocumentJSON() (_ map[string]any, err error) {
	if d == nil || d.engine == nil {
		return nil, ErrClosed
	}
	defer recoverError(&err)
	m := d.meter
	root := d.engine.Branch(m, "prosemirror")
	return richElement(m, root, "doc"), nil
}

func richElement(m *meter.Meter, branch *block.Branch, name string) map[string]any {
	m.Enter()
	defer m.Leave()
	node := meter.MakeMap[map[string]any, string, any](m, 3)
	meter.Set(m, node, "type", any(name))
	if len(branch.Map) > 0 {
		attrs := meter.MakeMap[map[string]any, string, any](m, uint64(len(branch.Map)))
		for key, item := range branch.Map {
			m.Step()
			if !item.IsDeleted(m) && item.Content.Kind == block.KindAny && len(item.Content.Anys) == 1 {
				meter.Set(m, attrs, key, item.Content.Anys[0])
			}
		}
		if len(attrs) > 0 {
			meter.Set(m, node, "attrs", any(attrs))
		}
	}
	var children []any
	for item := branch.Start; item != nil; item = item.Right {
		m.Step()
		child := item.Content.Branch
		if item.IsDeleted(m) || item.Content.Kind != block.KindType || child == nil {
			continue
		}
		switch child.TypeRef {
		case block.TypeRefXmlElement:
			children = meter.Append(m, children, any(richElement(m, child, child.Name)))
		case block.TypeRefXmlText:
			children = appendRichText(m, children, child)
		}
	}
	if len(children) > 0 {
		meter.Set(m, node, "content", any(children))
	}
	return node
}

func appendRichText(m *meter.Meter, children []any, span *block.Branch) []any {
	formats := meter.MakeMap[map[string]any, string, any](m, 0)
	var text strings.Builder
	var marks []any
	flush := func() {
		if text.Len() == 0 {
			return
		}
		node := meter.MakeMap[map[string]any, string, any](m, 3)
		meter.Set(m, node, "type", any("text"))
		meter.Set(m, node, "text", any(text.String()))
		if len(marks) > 0 {
			meter.Set(m, node, "marks", any(marks))
		}
		children = meter.Append(m, children, any(node))
		text = strings.Builder{}
	}
	for item := span.Start; item != nil; item = item.Right {
		m.Step()
		if item.IsDeleted(m) {
			continue
		}
		switch content := item.Content; content.Kind {
		case block.KindFormat:
			if len(content.Anys) == 0 {
				continue
			}
			if value := content.Anys[0]; value != nil {
				meter.Set(m, formats, content.FormatKey, value)
			} else {
				delete(formats, content.FormatKey)
			}
		case block.KindString:
			active := richTextMarks(m, formats)
			if !reflect.DeepEqual(marks, active) {
				flush()
				marks = active
			}
			if text.Cap()-text.Len() < len(content.Str) {
				m.Reserve(uint64(text.Cap()*2 + len(content.Str) + 64))
				text.Grow(len(content.Str))
			}
			text.WriteString(content.Str)
		}
	}
	flush()
	return children
}

var editorMarkOrder = []string{"link", "code", "italic", "strike", "underline", "bold", "inlineComment"}

func richTextMarks(m *meter.Meter, formats map[string]any) []any {
	if len(formats) == 0 {
		return nil
	}
	keys := meter.MakeSlice[[]string, string](m, 0, uint64(len(formats)))
	keys = slices.AppendSeq(keys, maps.Keys(formats))
	slices.SortFunc(keys, func(a, b string) int {
		m.Step()
		aType, _, _ := strings.Cut(a, "--")
		bType, _, _ := strings.Cut(b, "--")
		ai, bi := slices.Index(editorMarkOrder, aType), slices.Index(editorMarkOrder, bType)
		if ai != bi {
			return ai - bi
		}
		return strings.Compare(a, b)
	})
	marks := meter.MakeSlice[[]any, any](m, 0, uint64(len(formats)))
	for _, key := range keys {
		name, _, _ := strings.Cut(key, "--")
		mark := meter.MakeMap[map[string]any, string, any](m, 2)
		meter.Set(m, mark, "type", any(name))
		if attrs, ok := formats[key].(map[string]any); ok && len(attrs) > 0 {
			meter.Set(m, mark, "attrs", any(attrs))
		}
		marks = append(marks, mark)
	}
	return marks
}
