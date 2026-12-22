package store

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"

	"flow/api/internal/domain"
)

// The document resolver prefers the first current ID or slug over any old
// slug. Keep that ordering and all ordinals for a duplicate stored ID.
type documentPointIndex struct {
	attachment       *documentAttachmentProof // one checked version, only for this immutable document frame
	frame            metadataLogicalNode
	present          bool
	rows             []documentPointHeader
	current, aliases map[string]int
	byID             map[string][]int
	bytes            int64
}

type documentPointHeader struct {
	node          metadataLogicalNode
	id, slug      string
	previousSlugs []string
}

var documentPointIndexBytes atomic.Int64

const documentPointIndexLimit = 16 << 20

func (frame metadataLogicalNode) documentPointIndex() *documentPointIndex {
	if frame.source == nil {
		return nil
	}
	frame.window = nil
	frame.source.memoMu.Lock()
	defer frame.source.memoMu.Unlock()
	if index := frame.source.documentPoints; index != nil && index.frame == frame {
		return index
	}
	return nil
}

func (i *documentPointIndex) reserve(bytes int64) error {
	if !reserveMetadataLogicalBytes(&documentPointIndexBytes, bytes, documentPointIndexLimit) {
		return ErrMetadataWorkBudget
	}
	i.bytes += bytes
	return nil
}

func (i *documentPointIndex) resolve(ref string) (int, []int) {
	ordinal, found := i.current[ref]
	if !found {
		ordinal, found = i.aliases[ref]
	}
	if !found {
		return -1, nil
	}
	return ordinal, i.byID[i.rows[ordinal].id]
}

func buildDocumentPointIndex(ctx context.Context, frame metadataLogicalNode, prior *documentPointIndex, changes []residentRecordChange) (*documentPointIndex, error) {
	if frame.source == nil || frame.generic || frame.blocked || frame.unavailable {
		return nil, nil
	}
	frame.window = nil
	storage := frame.source
	if installed := frame.documentPointIndex(); installed != nil {
		return installed, nil
	}
	count, present, err := metadataLogicalCollectionSize(ctx, frame)
	if err != nil {
		return nil, err
	}
	index := &documentPointIndex{frame: frame, present: present}
	if count > documentPointIndexLimit/320 {
		return nil, nil
	}
	if err := index.reserve(512 + int64(count)*320); err != nil {
		return nil, nil
	}
	kept := false
	defer func() {
		if !kept {
			documentPointIndexBytes.Add(-index.bytes)
		}
	}()
	index.rows = make([]documentPointHeader, 0, count)
	index.current = make(map[string]int, count)
	index.aliases = make(map[string]int)
	index.byID = make(map[string][]int, count)
	patches := map[int]domain.Document{}
	if prior != nil && len(prior.rows) == count && prior.present == present {
		for _, change := range changes {
			if change.field == "documents" {
				patches[change.ordinal] = change.after.(domain.Document)
			}
		}
	} else {
		prior = nil
	}
	remember := func(values map[string]int, key string, ordinal int) {
		if _, found := values[key]; !found {
			values[key] = ordinal
		}
	}
	visit := func(ordinal int, node metadataLogicalNode) error {
		node.window = nil
		row := documentPointHeader{node: node}
		if doc, changed := patches[ordinal]; changed {
			row.id, row.slug, row.previousSlugs = doc.ID, doc.SlugID, doc.PreviousSlugIDs
		} else if prior != nil {
			previous := prior.rows[ordinal]
			row.id, row.slug, row.previousSlugs = previous.id, previous.slug, previous.previousSlugs
		} else {
			var err error
			row, err = index.readHeader(ctx, node)
			if err != nil {
				return err
			}
		}
		if err := index.reserve(int64(len(row.id) + len(row.slug))); err != nil {
			return err
		}
		index.rows = append(index.rows, row)
		index.byID[row.id] = append(index.byID[row.id], ordinal)
		remember(index.current, row.id, ordinal)
		remember(index.current, row.slug, ordinal)
		for _, alias := range row.previousSlugs {
			if err := index.reserve(80 + int64(len(alias))); err != nil {
				return err
			}
			if alias != "" {
				remember(index.aliases, alias, ordinal)
			}
		}
		return nil
	}
	if headers, found := storage.childIndex(frame.offset, frame.size, frame.offset+metadataLogicalCollectionHeaderBytes, count); found {
		for ordinal, header := range headers {
			if err = ctx.Err(); err != nil {
				break
			}
			if err = visit(ordinal, header.node(storage, frame.typ.Elem())); err != nil {
				break
			}
		}
	} else {
		err = frame.Children(ctx, func(ordinal reflect.Value, node metadataLogicalNode) error {
			return visit(int(ordinal.Int()), node)
		})
	}
	if errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, ErrBoundedMetadataCoverage) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(index.rows) != count {
		return nil, ErrMetadataRecordQuery
	}
	storage.pendingMu.Lock()
	defer storage.pendingMu.Unlock()
	storage.memoMu.Lock()
	defer storage.memoMu.Unlock()
	if storage.closed || !storage.settled || frame.offset+frame.size > storage.logicalSizeLocked() {
		return nil, nil
	}
	if other := storage.documentPoints; other != nil {
		if other.frame == frame {
			return other, nil
		}
		return nil, nil
	}
	storage.documentPoints, kept = index, true
	return index, nil
}

func (i *documentPointIndex) readHeader(ctx context.Context, record metadataLogicalNode) (documentPointHeader, error) {
	row := documentPointHeader{node: record}
	read := func(node metadataLogicalNode) (string, error) {
		if node.typ == nil {
			return "", nil
		}
		if err := i.reserve(node.size); err != nil {
			return "", err
		}
		value, plain, err := metadataLogicalPlainString(ctx, node)
		if err == nil && !plain {
			err = ErrBoundedMetadataCoverage
		}
		return value, err
	}
	for _, field := range []struct {
		name string
		dst  *string
	}{{"ID", &row.id}, {"SlugID", &row.slug}} {
		node, err := legacyMetadataRecordField(ctx, record, field.name)
		if err != nil {
			return row, err
		}
		if *field.dst, err = read(node); err != nil {
			return row, err
		}
	}
	aliases, err := legacyMetadataRecordField(ctx, record, "PreviousSlugIDs")
	if err != nil || aliases.typ == nil {
		return row, err
	}
	err = aliases.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		if err := i.reserve(32); err != nil {
			return err
		}
		value, err := read(node)
		if err == nil {
			row.previousSlugs = append(row.previousSlugs, value)
		}
		return err
	})
	return row, err
}
