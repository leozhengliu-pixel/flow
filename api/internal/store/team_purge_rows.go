package store

import (
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"io"
	"slices"
)

// Keep one page per input. Larger purges sort runs on the existing scratch
// quota. Only the globally merged order may be used for row locks.
type teamPurgeRows[T string | RecordKey | issueStatsKey] struct {
	owner   ResourceRead
	ctx     context.Context
	compare func(T, T) int
	page    []T
	bytes   int
	file    *RecordSpool
	runs    []teamPurgeRun
}

type teamPurgeRun struct {
	start, end int64
	level      int
}

func (r *teamPurgeRows[T]) close() {
	_ = r.file.Close()
	r.owner.Close()
	r.file, r.page, r.runs = nil, nil, nil
}

func (r *teamPurgeRows[T]) add(item T, size int) error {
	if r.page == nil && r.file == nil {
		// One page plus slice growth, bounded merge heads and SQL binds.
		if err := r.owner.reserve(r.ctx, 4*MetadataRecordPageMaxBytes); err != nil {
			return err
		}
	}
	if size > MetadataRecordPageMaxBytes {
		return ErrMetadataWorkBudget
	}
	if r.bytes+size > MetadataRecordPageMaxBytes {
		if err := r.spill(); err != nil {
			return err
		}
	}
	r.page = append(r.page, item)
	r.bytes += size
	return nil
}

// Each merge has at most 16 current rows. Consolidate equal-sized groups
// immediately so the directory grows only with the number of levels.
func (r *teamPurgeRows[T]) spill() error {
	if r.file == nil {
		var err error
		r.file, err = newMetadataLogicalRecordSpool(r.ctx)
		if err != nil {
			return err
		}
	}
	slices.SortFunc(r.page, r.compare)
	if err := r.writeRun(0); err != nil {
		return err
	}
	r.page, r.bytes = nil, 0
	for n := len(r.runs); n >= 16 && r.runs[n-16].level == r.runs[n-1].level; n = len(r.runs) {
		if err := r.writeRun(16); err != nil {
			return err
		}
	}
	return nil
}

func (r *teamPurgeRows[T]) writeRun(n int) error {
	run := teamPurgeRun{start: r.file.bytes}
	buf := bufio.NewWriterSize(r.file, 32<<10)
	// Gob stores length-prefixed string bytes, including non-UTF-8 keys.
	enc := gob.NewEncoder(buf)
	if n == 0 {
		for _, row := range r.page {
			if err := enc.Encode(row); err != nil {
				return err
			}
		}
	} else {
		i := len(r.runs) - n
		run.level = r.runs[i].level + 1
		if err := r.merge(r.runs[i:], func(row T) error { return enc.Encode(row) }); err != nil {
			return err
		}
		r.runs = r.runs[:i]
	}
	if err := buf.Flush(); err != nil {
		return err
	}
	run.end = r.file.bytes
	r.runs = append(r.runs, run)
	return nil
}

func (r *teamPurgeRows[T]) merge(runs []teamPurgeRun, visit func(T) error) error {
	readers := make([]*gob.Decoder, len(runs))
	heads := make([]T, len(runs))
	for i, run := range runs {
		readers[i] = gob.NewDecoder(io.NewSectionReader(r.file, run.start, run.end-run.start))
		if err := readers[i].Decode(&heads[i]); err != nil {
			return err
		}
	}
	for {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		first := -1
		for i, reader := range readers {
			if reader != nil && (first < 0 || r.compare(heads[i], heads[first]) < 0) {
				first = i
			}
		}
		if first < 0 {
			return nil
		}
		if err := visit(heads[first]); err != nil {
			return err
		}
		var empty T
		heads[first] = empty
		if err := readers[first].Decode(&heads[first]); errors.Is(err, io.EOF) {
			readers[first] = nil
		} else if err != nil {
			return err
		}
	}
}

// Each pass starts at the beginning, including a commit-tail savepoint retry.
func (r *teamPurgeRows[T]) batches(size int, visit func([]T) error) error {
	if r.file == nil {
		slices.SortFunc(r.page, r.compare)
		for batch := range slices.Chunk(r.page, size) {
			if err := visit(batch); err != nil {
				return err
			}
		}
		return nil
	}
	if len(r.page) > 0 {
		if err := r.spill(); err != nil {
			return err
		}
	}
	for len(r.runs) > 16 {
		if err := r.writeRun(16); err != nil {
			return err
		}
	}
	batch := make([]T, 0, size)
	err := r.merge(r.runs, func(row T) error {
		batch = append(batch, row)
		if len(batch) < size {
			return nil
		}
		err := visit(batch)
		batch = batch[:0]
		return err
	})
	if err != nil || len(batch) == 0 {
		return err
	}
	return visit(batch)
}
