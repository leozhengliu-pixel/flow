package store

import (
	"bytes"
	"context"
	"encoding/json"
	"unicode/utf8"

	segmentjson "github.com/segmentio/encoding/json"
)

// expected is the full encoding of a Go project. SQL JSON patches can reorder
// object keys, insert whitespace or render an integral float with a decimal.
// Never compare by decoding into a map that silently drops duplicate keys.
func (s *SQLiteStore) projectEventJSONEqual(ctx context.Context, raw, expected []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(raw) == 0 || len(expected) == 0 || len(raw) > ProjectEventProofBytes || len(expected) > ProjectEventProofBytes {
		return false, nil
	}
	if bytes.Equal(raw, expected) {
		return true, nil
	}
	// Each key occupies at least four bytes in a valid object. Bound both the
	// total index and the number of live tokenizer stacks in the slow path.
	keys := min(2048, len(expected)/4)
	work, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 32<<10+8*(len(raw)+len(expected))+256*keys)
	if err != nil {
		return false, err
	}
	defer release()
	if !utf8.Valid(raw) || !json.Valid(raw) || !json.Valid(expected) {
		return false, nil
	}
	c := projectJSONComparison{ctx: work, keys: keys}
	same := c.equal(raw, expected, 0)
	if err := work.Err(); err != nil {
		return false, err
	}
	return same, nil
}

type projectJSONComparison struct {
	ctx  context.Context
	keys int
}

// Both inputs have already passed syntax validation. Return the current
// complete value, consuming the end delimiter for nested containers.
func projectJSONPart(t *segmentjson.Tokenizer, input []byte) []byte {
	start := len(input) - t.Remaining() - len(t.Value)
	if t.Delim == '{' || t.Delim == '[' {
		depth := t.Depth
		for {
			if !t.Next() || t.Depth > 32 {
				return nil
			}
			if t.Depth == depth && (t.Delim == '}' || t.Delim == ']') {
				break
			}
		}
	}
	return input[start : len(input)-t.Remaining()]
}

func (c *projectJSONComparison) equal(a, b []byte, depth int) bool {
	if depth > 32 || len(a) == 0 || len(b) == 0 || c.ctx.Err() != nil {
		return false
	}
	if bytes.Equal(a, b) {
		return true
	}
	left, right := segmentjson.NewTokenizer(a), segmentjson.NewTokenizer(b)
	defer left.Reset(nil)
	defer right.Reset(nil)
	if !left.Next() || !right.Next() || left.Delim != right.Delim {
		return false
	}
	switch left.Delim {
	case '{':
		fields := make(map[string][]byte)
		for right.Next() && right.Delim != '}' {
			if right.Delim == ',' {
				continue
			}
			if !right.IsKey || c.keys == 0 {
				return false
			}
			c.keys--
			key := string(right.Value)
			if _, ok := fields[key]; ok || !right.Next() || right.Delim != ':' || !right.Next() {
				return false
			}
			value := projectJSONPart(right, b)
			if value == nil {
				return false
			}
			fields[key] = value
		}
		if right.Delim != '}' || right.Err != nil {
			return false
		}
		for left.Next() && left.Delim != '}' {
			if left.Delim == ',' {
				continue
			}
			if !left.IsKey {
				return false
			}
			// Project field names are unescaped ASCII in the expected encoding.
			key := string(left.Value)
			target, ok := fields[key]
			if !ok || !left.Next() || left.Delim != ':' || !left.Next() {
				return false
			}
			delete(fields, key)
			if !c.equal(projectJSONPart(left, a), target, depth+1) {
				return false
			}
		}
		return left.Err == nil && left.Delim == '}' && len(fields) == 0
	case '[':
		for left.Next() && right.Next() {
			if left.Delim == ']' || right.Delim == ']' {
				return left.Delim == right.Delim
			}
			if left.Delim == ',' && right.Delim == ',' {
				continue
			}
			if !c.equal(projectJSONPart(left, a), projectJSONPart(right, b), depth+1) {
				return false
			}
		}
		return false
	case 0:
		if left.Value.String() && right.Value.String() {
			x, y := left.String(), right.String()
			return !bytes.ContainsRune(x, utf8.RuneError) && bytes.Equal(x, y)
		}
		if left.Value.Number() && right.Value.Number() {
			return bytes.Equal(projectDecimal(left.Value), projectDecimal(right.Value))
		}
		return bytes.Equal(left.Value, right.Value)
	}
	return false
}

func projectDecimal(b []byte) []byte {
	if bytes.IndexByte(b, '.') < 0 || bytes.IndexAny(b, "eE") >= 0 {
		return b
	}
	b = bytes.TrimRight(b, "0")
	return bytes.TrimSuffix(b, []byte("."))
}
