package store

import (
	"context"
	"errors"
	"reflect"
)

// Transient issue/content inputs are removed at the same boundary as
// collectionMetadata. Import input bodies are also request-only storage.
func metadataLogicalInstalledCandidate(ctx context.Context, source *metadataLogicalSource) (*metadataLogicalSource, error) {
	return source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		switch name {
		case "issues", "comments", "activities", "notifications", "notificationDeliveries":
			return metadataAggregateNativeNode{reflect.Zero(node.typ)}, true, nil
		case "importJobs", "migrationJobs":
			return metadataLogicalCompactJobs(ctx, node, name)
		default:
			return metadataAggregateStoredNode{node}, false, nil
		}
	})
}

// Inspect only the input headers so an already compact collection retains
// its frame, even when another field in the candidate changes.
func metadataLogicalCompactJobs(ctx context.Context, node metadataLogicalNode, field string) (metadataAggregateNode, bool, error) {
	base := metadataAggregateStoredNode{node}
	compact := metadataLogicalCompactCollection{base: base, field: field}
	excluded := compact.inputField()
	err := node.children(ctx, false, func(_ reflect.Value, record metadataLogicalNode) error {
		return record.children(ctx, false, func(key reflect.Value, child metadataLogicalNode) error {
			if key.String() != excluded {
				return nil
			}
			if child.unavailable || child.blocked {
				return errMetadataAggregateStop
			}
			nilValue, err := child.isNil(ctx)
			if err != nil || nilValue {
				return err
			}
			return errMetadataAggregateStop
		})
	})
	if errors.Is(err, errMetadataAggregateStop) {
		return compact, true, nil
	}
	return base, false, err
}

type metadataLogicalCompactCollection struct {
	base  metadataAggregateNode
	field string
}

func (n metadataLogicalCompactCollection) nodeType() reflect.Type { return n.base.nodeType() }
func (n metadataLogicalCompactCollection) logicalBase() metadataLogicalNode {
	return n.base.(metadataAggregateStoredNode).value
}
func (n metadataLogicalCompactCollection) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}
func (n metadataLogicalCompactCollection) inputField() string {
	if n.field == "migrationJobs" {
		return "Bundle"
	}
	return "Rows"
}
func (n metadataLogicalCompactCollection) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	excluded := n.inputField()
	return n.base.nodeChildren(ctx, func(key reflect.Value, child metadataAggregateNode) error {
		return visit(key, metadataLogicalCompactRecord{base: child, excluded: excluded})
	})
}

type metadataLogicalCompactRecord struct {
	base     metadataAggregateNode
	excluded string
}

func (n metadataLogicalCompactRecord) nodeType() reflect.Type { return n.base.nodeType() }
func (n metadataLogicalCompactRecord) logicalBase() metadataLogicalNode {
	return n.base.(metadataAggregateStoredNode).value
}
func (n metadataLogicalCompactRecord) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}
func (n metadataLogicalCompactRecord) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.base.nodeChildren(ctx, func(key reflect.Value, child metadataAggregateNode) error {
		if key.String() == n.excluded {
			child = metadataAggregateNativeNode{reflect.Zero(child.nodeType())}
		}
		return visit(key, child)
	})
}
