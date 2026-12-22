package store

import (
	"bufio"
	"context"
	"errors"
	"math"
	"reflect"

	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"

	"flow/api/internal/domain"
)

// Offline, phase 2 only. The caller reserves 64 KiB through the last use
// of the returned spans for the scanner, UTF-8 check, stack and field map.
// The input must be the same immutable parent spool used by index. Only
// top-level names are checked here, not the contents of ordinary headers.
func projectSplitExactParentFields(ctx context.Context, part legacySessionJSONPart) (map[string]legacySessionJSONPart, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if part.input == nil || part.start < 0 || part.size <= 0 || part.start > math.MaxInt64-part.size {
		return nil, ErrMetadataRecordQuery
	}
	if part.size > metadataLogicalFrameBytes {
		return nil, ErrMetadataWorkBudget
	}
	valid := transform.NewReader(part.reader(), encoding.UTF8Validator)
	s := metadataCollectionScanner{ctx: ctx, offset: part.start, input: bufio.NewReaderSize(valid, metadataRecordChunkBytes)}
	if err := s.spaces(); err != nil {
		return nil, errors.Join(errProjectSplitMismatch, err)
	}
	fields := make(map[string]legacySessionJSONPart, len(projectSplitParentNames))
	// Reject long keys instead of skipping them. An escaped spelling of
	// inProgressScopeHistory alone can occupy 134 bytes with its quotes.
	var buf [128]byte
	err := s.object(func(key, value metadataCollectionRange) error {
		if key.size < 2 || key.size > int64(len(buf)) {
			return errProjectSplitMismatch
		}
		raw := buf[:key.size]
		if _, err := part.input.ReadAt(raw, key.offset); err != nil {
			return err
		}
		// Match the quoted wire spelling before decoding can normalize
		// escapes or fold a case alias onto an existing struct field.
		name, ok := projectSplitParentNames[string(raw)]
		if !ok {
			return errProjectSplitMismatch
		}
		if _, duplicate := fields[name]; duplicate {
			return errProjectSplitMismatch
		}
		fields[name] = legacySessionJSONPart{input: part.input, start: value.offset, size: value.size}
		return nil
	}, 0)
	if err == nil {
		err = s.end()
	}
	if err != nil {
		return nil, errors.Join(errProjectSplitMismatch, err)
	}
	if s.offset != part.start+part.size {
		return nil, errProjectSplitMismatch
	}
	for _, name := range []string{"id", "teamIds", "comments", "descriptionRevisions", "milestones"} {
		if _, ok := fields[name]; !ok {
			return nil, errProjectSplitMismatch
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return fields, nil
}

var projectSplitParentNames = func() map[string]string {
	typ := reflect.TypeFor[domain.Project]()
	names := make(map[string]string, typ.NumField())
	for i := range typ.NumField() {
		field := typ.Field(i)
		name := jsonFieldName(field)
		if field.IsExported() && name != "" && name != "-" {
			names[`"`+name+`"`] = name
		}
	}
	return names
}()

// indexParts validates each complete collection and counts its entries
// from this same spool. Both null and [] may have a nil index, so recover
// their distinction from the first byte of the original JSON value.
func projectSplitExactParentShape(ctx context.Context, fields map[string]legacySessionJSONPart, parts map[string][]legacySessionJSONPart) (projectSplitParentShape, error) {
	var shape, none projectSplitParentShape
	for _, c := range []struct {
		name, kind string
		count      *int
		isNil      *bool
	}{
		{"comments", projectCommentKind, &shape.comments, &shape.commentsNil},
		{"descriptionRevisions", projectRevisionKind, &shape.revisions, &shape.revisionsNil},
		{"milestones", projectMilestoneField, &shape.milestones, &shape.milestonesNil},
	} {
		if err := ctx.Err(); err != nil {
			return none, err
		}
		part := fields[c.name]
		items, ok := parts[c.kind]
		if !ok || part.input == nil || part.start < 0 || part.size < 2 {
			return none, errProjectSplitMismatch
		}
		var prefix [1]byte
		if _, err := part.input.ReadAt(prefix[:], part.start); err != nil {
			return none, err
		}
		switch prefix[0] {
		case 'n':
			if part.size != 4 || len(items) != 0 {
				return none, errProjectSplitMismatch
			}
			*c.isNil = true
		case '[':
			*c.count = len(items)
		default:
			return none, errProjectSplitMismatch
		}
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	return shape, nil
}
