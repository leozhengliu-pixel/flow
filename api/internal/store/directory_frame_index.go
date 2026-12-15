package store

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
)

const directoryIndexLimit = 16 << 20

var (
	directoryIndexBytes   atomic.Int64
	errDirectoryIndexFull = errors.New("directory frame index is full")
)

// directoryIndexKey names one index of a frame: several readers index the
// same collection frame differently (label counts, directory policy).
type directoryIndexKey struct {
	offset int64
	use    string
}

type directoryFrameIndex struct {
	size, bytes int64
	ready       chan struct{}
	value       any
}

// Reuse one parser and release each temporary header's allowance after its
// visitor retains the fields it needs in the index.
func visitDirectoryHeaders(ctx context.Context, owner *ResourceRead, field string, names []string, visit func(metadataLogicalNode, reflect.Value) error) error {
	scratch := &ResourceRead{store: owner.store, allowance: owner.allowance}
	defer scratch.Close()
	return owner.visitNative(ctx, field, func(_ int, node metadataLogicalNode) error {
		value, err := scratch.projectNode(ctx, node, names...)
		if err == nil {
			err = visit(node, value)
		}
		for _, release := range scratch.release {
			release()
		}
		clear(scratch.release)
		scratch.release = scratch.release[:0]
		return err
	})
}

// A published frame can outlive the generation that built its index. Keep the
// index with the frame, and let concurrent readers share a single build.
func directoryIndexFor[T any](ctx context.Context, owner *ResourceRead, field string, build func(func(int64) error) (T, error)) (T, error) {
	return directoryIndexForUse(ctx, owner, field, "", build)
}

// directoryIndexForUse is directoryIndexFor for one named use of the frame.
func directoryIndexForUse[T any](ctx context.Context, owner *ResourceRead, field, use string, build func(func(int64) error) (T, error)) (T, error) {
	index, _, _ := metadataLogicalField(field)
	return directoryIndexForFrame(ctx, owner.source.fields[index], use, build)
}

func directoryIndexForFrame[T any](ctx context.Context, frame metadataLogicalNode, use string, build func(func(int64) error) (T, error)) (T, error) {
	var zero T
	storage := frame.source
	if storage == nil || frame.blocked {
		return zero, ErrBoundedMetadataCoverage
	}
	key := directoryIndexKey{offset: frame.offset, use: use}
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		storage.memoMu.Lock()
		entry := storage.directoryIndexes[key]
		if entry != nil {
			ready, value := entry.ready, entry.value
			storage.memoMu.Unlock()
			if ready == nil {
				return value.(T), nil
			}
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-ready:
				continue
			}
		}
		const base = 512
		if !reserveMetadataLogicalBytes(&directoryIndexBytes, base, directoryIndexLimit) {
			storage.memoMu.Unlock()
			return zero, errDirectoryIndexFull
		}
		entry = &directoryFrameIndex{size: frame.size, bytes: base, ready: make(chan struct{})}
		if storage.directoryIndexes == nil {
			storage.directoryIndexes = make(map[directoryIndexKey]*directoryFrameIndex)
		}
		storage.directoryIndexes[key] = entry
		storage.memoMu.Unlock()

		value, err := build(func(bytes int64) error {
			if !reserveMetadataLogicalBytes(&directoryIndexBytes, bytes, directoryIndexLimit) {
				return errDirectoryIndexFull
			}
			entry.bytes += bytes
			return nil
		})
		storage.memoMu.Lock()
		if storage.directoryIndexes[key] != entry {
			err = ErrResourceAccessChanged
		} else if err != nil {
			delete(storage.directoryIndexes, key)
		}
		if err == nil {
			entry.value = value
		} else {
			directoryIndexBytes.Add(-entry.bytes)
		}
		close(entry.ready)
		entry.ready = nil
		storage.memoMu.Unlock()
		return value, err
	}
}
