package store

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"

	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"
)

// Replace [offset, offset+size) in the original bytes with prefix followed
// by the encoded value of field. Apply both entries in the returned order,
// including when two insertions share the closing brace's offset.
type projectSplitPatchRange struct {
	offset, size  int64
	field, prefix string
}

// The caller supplies one version-pinned record, allows 64 KiB for the
// scanner, and rechecks the version before applying these byte offsets.
// One forward pass retains two spans only. No body is decoded or buffered
// beyond the scanner window, even when a key or value spans many chunks.
func projectSplitPatchRanges(ctx context.Context, input io.Reader, size int64) ([2]projectSplitPatchRange, error) {
	var empty, plan [2]projectSplitPatchRange
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if input == nil || size <= 0 {
		return empty, ErrMetadataRecordQuery
	}
	if size > metadataLogicalFrameBytes {
		return empty, ErrMetadataWorkBudget
	}
	valid := transform.NewReader(io.LimitReader(input, size+1), encoding.UTF8Validator)
	s := metadataCollectionScanner{ctx: ctx, input: bufio.NewReaderSize(valid, metadataRecordChunkBytes)}
	if err := s.spaces(); err != nil {
		return empty, err
	}
	if err := s.expect('{'); err != nil {
		return empty, err
	}
	fields := [2]string{"resources", "updatedAt"}
	var seen [2]bool
	var count int
	comma := ""
	for {
		if err := s.spaces(); err != nil {
			return empty, err
		}
		b, err := s.peek()
		if err != nil {
			return empty, err
		}
		if b == '}' {
			break
		}
		if comma != "" {
			if err := s.expect(','); err != nil {
				return empty, err
			}
			if err := s.spaces(); err != nil {
				return empty, err
			}
		}
		name, err := projectSplitPatchName(&s)
		if err != nil {
			return empty, err
		}
		if err := s.spaces(); err != nil {
			return empty, err
		}
		if err := s.expect(':'); err != nil {
			return empty, err
		}
		value, err := s.value(1)
		if err != nil {
			return empty, err
		}
		for i, field := range fields {
			if !strings.EqualFold(name, field) {
				continue
			}
			if seen[i] || name != field {
				return empty, errProjectChildRows
			}
			seen[i] = true
			plan[count] = projectSplitPatchRange{offset: value.offset, size: value.size, field: field}
			count++
		}
		comma = ","
	}
	for i, field := range fields {
		if !seen[i] {
			plan[count] = projectSplitPatchRange{offset: s.offset, field: field, prefix: comma + "\"" + field + "\":"}
			count++
			comma = ","
		}
	}
	if err := s.expect('}'); err != nil {
		return empty, err
	}
	if err := s.end(); err != nil {
		return empty, err
	}
	if s.offset != size {
		return empty, ErrConcurrentWrite
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	return plan, nil
}

// Both names are nine ASCII characters. Each character, including any
// simple case-fold alias, uses at most six bytes when escaped. Save that
// prefix before scanning the key so even a one-way reader never seeks.
func projectSplitPatchName(s *metadataCollectionScanner) (string, error) {
	var buf [2 + 6*len("resources")]byte
	p, err := s.input.Peek(len(buf))
	if err != nil && err != io.EOF {
		return "", err
	}
	n := copy(buf[:], p)
	start := s.offset
	if err := s.string(); err != nil {
		return "", err
	}
	size := s.offset - start
	if size > int64(n) {
		return "", nil
	}
	var name string
	if err := json.Unmarshal(buf[:size], &name); err != nil {
		return "", err
	}
	return name, nil
}
