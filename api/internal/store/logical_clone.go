package store

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
)

// cloneMetadataLogicalSnapshot is cloneBootstrap's immutable-frame boundary.
// Struct values lose exported json:"-" fields; map keys remain exact native
// keys. Sharing unchanged frames is safe because every materialization owns
// its mutable containers. Time and dynamic-type registries remain native.
func cloneMetadataLogicalSnapshot(ctx context.Context, source *metadataLogicalSource) (*metadataLogicalSource, error) {
	return cloneMetadataLogicalSnapshotExcept(ctx, source, "")
}

// Callers that project an excluded field apply the clone to the selected
// values at materialization time.
func cloneMetadataLogicalSnapshotExcept(ctx context.Context, source *metadataLogicalSource, excluded string) (*metadataLogicalSource, error) {
	if source == nil {
		return nil, ErrBoundedMetadataCoverage
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = metadataLogicalSourceScratchContext(ctx, source)
	cloned, err := source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == excluded {
			return metadataAggregateStoredNode{node}, false, nil
		}
		return metadataLogicalSnapshotCloneNode(ctx, node)
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		if cloned != nil {
			cloned.Release()
		}
		return nil, ctxErr
	}
	return cloned, err
}

// Use cloneSnapshotValue's existing struct plan instead of a separate cache.
// Interfaces require an instance visit; map keys are deliberately excluded.
func metadataLogicalSnapshotCloneType(typ reflect.Type, path []reflect.Type) bool {
	if len(path) >= metadataLogicalDepth {
		return true
	}
	for _, parent := range path {
		if parent == typ {
			return false
		}
	}
	path = append(path, typ)
	switch typ.Kind() {
	case reflect.Interface:
		return true
	case reflect.Pointer, reflect.Array, reflect.Slice:
		return metadataLogicalSnapshotCloneType(typ.Elem(), path)
	case reflect.Map:
		return metadataLogicalSnapshotCloneType(typ.Elem(), path)
	case reflect.Struct:
		plan := structPlanFor(typ)
		if len(plan.zero) != 0 {
			return true
		}
		for _, index := range plan.deep {
			if metadataLogicalSnapshotCloneType(typ.Field(index).Type, path) {
				return true
			}
		}
	}
	return false
}

var metadataLogicalSnapshotCloneTypes sync.Map

// metadataLogicalSnapshotCloneTypeChecked is metadataLogicalSnapshotCloneType
// of a frame's type, computed once per type.
func metadataLogicalSnapshotCloneTypeChecked(typ reflect.Type) bool {
	if checked, found := metadataLogicalSnapshotCloneTypes.Load(typ); found {
		return checked.(bool)
	}
	var path [metadataLogicalDepth]reflect.Type
	checked := metadataLogicalSnapshotCloneType(typ, path[:0])
	metadataLogicalSnapshotCloneTypes.Store(typ, checked)
	return checked
}

// metadataLogicalCloneState is the snapshot clone check's answer for a frame
// the builder wrote (writeValue), ordered so that the larger of two answers
// is the answer for both: a frame is Dropped (rewritten) when a member is,
// and Unknown (the check walks it) when any member is.
type metadataLogicalCloneState uint8

const (
	metadataLogicalCloneKept metadataLogicalCloneState = iota
	metadataLogicalCloneDropped
	metadataLogicalCloneUnknown
)

// metadataLogicalDroppedZeroClone is the check's answer for a dropped field
// writeValue wrote as its zero value (metadataLogicalSnapshotCloneZero): nil
// and zero scalars are zero, a struct or array is rewritten without a look.
func metadataLogicalDroppedZeroClone(kind reflect.Kind) metadataLogicalCloneState {
	switch kind {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return metadataLogicalCloneKept
	case reflect.Struct, reflect.Array:
		return metadataLogicalCloneDropped
	}
	return metadataLogicalCloneUnknown
}

// storeWrittenCloneCheck remembers the clone check of a frame the builder
// has just written completely, which the first clone of a generation read
// from SQL otherwise learns by walking it under the write lock (2-4 s for a
// 111 MB projects field). writeValue never writes a dropped value outside a
// map key, so the answer follows from the type and the zero values written.
// Writers keep it for a field and its records, or a record and its members:
// as many entries as the check itself would keep.
func (b *metadataLogicalBuilder) storeWrittenCloneCheck(node metadataLogicalNode, clone metadataLogicalCloneState) {
	if clone == metadataLogicalCloneUnknown || node.unavailable || node.blocked || node.size < metadataLogicalCloneMemoBytes ||
		!metadataLogicalSnapshotCloneTypeChecked(node.typ) {
		return
	}
	b.storage.storeCloneCheck(node, clone == metadataLogicalCloneDropped)
	metadataLogicalWrittenCloneChecks.Add(1)
}

// metadataLogicalWrittenCloneChecks counts the checks writers remembered
// (tests).
var metadataLogicalWrittenCloneChecks atomic.Int64

func metadataLogicalSnapshotCloneNode(ctx context.Context, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
	original := metadataAggregateStoredNode{value: node}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if node.typ == nil {
		return nil, false, ErrMetadataRecordQuery
	}
	if !metadataLogicalSnapshotCloneTypeChecked(node.typ) {
		return original, false, nil
	}
	if node.blocked {
		return nil, false, ErrBoundedMetadataCoverage
	}
	memo := node.source != nil && node.size >= metadataLogicalCloneMemoBytes
	var origin metadataLogicalNode
	if memo {
		changed, found := node.source.cloneCheck(node)
		if !found {
			// A new generation copies unchanged frames verbatim into its own
			// spool, where nothing is remembered yet. The frame they were
			// copied from holds the same bytes and type, so its check
			// answers for the copy.
			origin = metadataLogicalFrameOrigin(node)
			if origin.source != node.source || origin.offset != node.offset {
				if changed, found = origin.source.cloneCheck(origin); found {
					node.source.storeCloneCheck(node, changed)
				}
			} else {
				origin = metadataLogicalNode{}
			}
		}
		if found {
			if changed {
				return metadataLogicalSnapshotCloneNodeView{base: node}, true, nil
			}
			return original, false, nil
		}
	}
	changed := false
	visit := func(child metadataLogicalNode) error {
		_, childChanged, err := metadataLogicalSnapshotCloneNode(ctx, child)
		if err != nil {
			return err
		}
		if childChanged {
			changed = true
			return ErrMetadataIterationDone
		}
		return nil
	}
	var err error
	if node.typ.Kind() == reflect.Map {
		err = node.MapEntries(ctx, func(_, value metadataLogicalNode) error {
			return visit(value)
		})
	} else {
		// The clone check skips bodies whose types cannot change.
		scan := node
		scan.sparse = true
		err = scan.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
			if node.typ.Kind() == reflect.Struct {
				field, found := node.typ.FieldByName(key.String())
				if !found {
					return ErrMetadataRecordQuery
				}
				if field.PkgPath == "" && field.Tag.Get("json") == "-" {
					zero, err := metadataLogicalSnapshotCloneZero(ctx, child)
					if err != nil {
						return err
					}
					if !zero {
						changed = true
						return ErrMetadataIterationDone
					}
					return nil
				}
			}
			return visit(child)
		})
	}
	if err != nil && !errors.Is(err, ErrMetadataIterationDone) {
		return nil, false, err
	}
	if memo {
		node.source.storeCloneCheck(node, changed)
		if origin.source != nil {
			origin.source.storeCloneCheck(origin, changed)
		}
	}
	if changed {
		return metadataLogicalSnapshotCloneNodeView{base: node}, true, nil
	}
	return original, false, nil
}

// Recognize already-zero common dropped fields without decoding containers or
// strings. Other composite values can safely take the streaming rewrite path.
func metadataLogicalSnapshotCloneZero(ctx context.Context, node metadataLogicalNode) (bool, error) {
	if node.blocked {
		return false, ctx.Err()
	}
	switch node.typ.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice:
		return node.isNil(ctx)
	case reflect.String:
		cursor := metadataLogicalCursor{node, node.offset + 16, ctx}
		size, err := cursor.uint()
		return size == 0, err
	case reflect.Struct, reflect.Array:
		return false, ctx.Err()
	default:
		value, err := node.Value(ctx, 4096)
		if err != nil {
			return false, err
		}
		return value.IsZero(), nil
	}
}

type metadataLogicalSnapshotCloneNodeView struct {
	base metadataLogicalNode
}

func (n metadataLogicalSnapshotCloneNodeView) nodeType() reflect.Type {
	return n.base.typ
}

func (n metadataLogicalSnapshotCloneNodeView) logicalBase() metadataLogicalNode {
	return n.base
}

func (n metadataLogicalSnapshotCloneNodeView) nodeValue(context.Context, int) (reflect.Value, error) {
	// This wrapper is a streaming transform, including interfaces and arrays.
	// A codec fallback must not materialize a complete selected body.
	return reflect.Value{}, ErrBoundedMetadataCoverage
}

func (n metadataLogicalSnapshotCloneNodeView) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.base.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if n.base.typ.Kind() == reflect.Struct {
			field, found := n.base.typ.FieldByName(key.String())
			if !found {
				return ErrMetadataRecordQuery
			}
			if field.PkgPath == "" && field.Tag.Get("json") == "-" {
				return visit(key, metadataAggregateNativeNode{value: reflect.Zero(field.Type)})
			}
		}
		value, _, err := metadataLogicalSnapshotCloneNode(ctx, child)
		if err != nil {
			return err
		}
		return visit(key, value)
	})
}

func (n metadataLogicalSnapshotCloneNodeView) logicalMapEntries(ctx context.Context, visit func(metadataAggregateNode, metadataAggregateNode) error) error {
	return n.base.MapEntries(ctx, func(key, child metadataLogicalNode) error {
		value, _, err := metadataLogicalSnapshotCloneNode(ctx, child)
		if err != nil {
			return err
		}
		return visit(metadataAggregateStoredNode{value: key}, value)
	})
}
