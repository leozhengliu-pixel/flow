package store

import (
	"context"
	"encoding/json"
	"reflect"

	segmentjson "github.com/segmentio/encoding/json"
)

// Offline only, after largeRowTypedJSONWork has checked json.Valid.
// Neither SQL JSON conversion nor the typed Go projection can tell us
// whether the original record repeated an object field. Inspect the raw
// keys before either interpretation can be used to approve a cutover.
func projectSplitChildKeys(ctx context.Context, owner *ResourceRead, raw []byte, typ reflect.Type) error {
	type key struct {
		field int
		name  string
	}
	type scope struct {
		object reflect.Type
		next   reflect.Type
		seen   map[key]struct{}
	}
	var stack [metadataLogicalDepth + 1]scope
	stack[0].next = typ
	stream := segmentjson.NewTokenizer(raw)
	defer stream.Reset(nil)
	// Charge for keys and maps only. Token values borrow the already
	// admitted input, even when a description fills the entire page.
	cost := uint64(32 << 10)
	for stream.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if stream.Depth >= len(stack) {
			return ErrMetadataWorkBudget
		}
		if stream.IsKey {
			cost += uint64(len(stream.Value))*8 + 256
		} else if stream.Delim == '{' {
			cost += 1024
		}
		if cost > uint64(metadataWorkBytes()) {
			return ErrMetadataWorkBudget
		}
	}
	if stream.Err != nil {
		return errProjectSplitMismatch
	}
	release, err := owner.retain(ctx, cost)
	if err != nil {
		return err
	}
	defer release()
	stream.Reset(raw)
	for stream.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		parent := &stack[stream.Depth]
		if stream.IsKey {
			var k key
			if err := json.Unmarshal(stream.Value, &k.name); err != nil {
				return err
			}
			// Struct aliases can merge even when their spelling differs.
			// Maps (including opaque body data) keep case-sensitive keys.
			if parent.object != nil && parent.object.Kind() == reflect.Struct {
				parent.next = nil
				if field, ok := resourceWindowJSONField(parent.object, k.name); ok {
					k = key{field: field.Index[0] + 1}
					parent.next = field.Type
				}
			}
			if _, found := parent.seen[k]; found {
				return errProjectSplitMismatch
			}
			parent.seen[k] = struct{}{}
			continue
		}
		if stream.Delim != '{' && stream.Delim != '[' {
			continue
		}
		if stream.Depth >= metadataLogicalDepth {
			return ErrMetadataWorkBudget
		}
		t := parent.next
		for t != nil && t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		child := scope{}
		if stream.Delim == '{' {
			child.object = t
			child.seen = make(map[key]struct{})
			if t != nil && t.Kind() == reflect.Map {
				child.next = t.Elem()
			}
		} else if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			child.next = t.Elem()
		}
		stack[stream.Depth+1] = child
	}
	if stream.Err != nil {
		return errProjectSplitMismatch
	}
	return ctx.Err()
}
