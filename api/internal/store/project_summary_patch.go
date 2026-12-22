package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

type summaryReplacement struct {
	metadataCollectionRange
	field, prefix string
}

// The project already fits one record page. Retain only the two top-level
// spans in document order. Missing values go just before the closing brace.
func summaryReplacements(ctx context.Context, raw []byte) ([2]summaryReplacement, error) {
	var spans [2]summaryReplacement
	if err := ctx.Err(); err != nil {
		return spans, err
	}
	if !utf8.Valid(raw) {
		return spans, ErrMetadataRecordQuery
	}
	s := metadataCollectionScanner{ctx: ctx, input: bufio.NewReaderSize(bytes.NewReader(raw), metadataRecordChunkBytes)}
	if err := s.spaces(); err != nil {
		return spans, err
	}
	fields := [2]string{"summary", "updatedAt"}
	var seen [2]bool
	n, comma := 0, ""
	err := s.object(func(k, v metadataCollectionRange) error {
		comma = ","
		// The longer name has nine characters, each at most six bytes
		// as a JSON escape, including case-fold aliases.
		if k.size > int64(2+6*len("updatedAt")) {
			return nil
		}
		var name string
		if err := json.Unmarshal(raw[k.offset:k.offset+k.size], &name); err != nil {
			return err
		}
		for i, field := range fields {
			if !strings.EqualFold(name, field) {
				continue
			}
			if seen[i] || name != field {
				return ErrMetadataRecordQuery
			}
			seen[i] = true
			spans[n] = summaryReplacement{metadataCollectionRange: v, field: field}
			n++
		}
		return nil
	}, 0)
	if err != nil {
		return spans, err
	}
	for i, field := range fields {
		if !seen[i] {
			spans[n] = summaryReplacement{metadataCollectionRange: metadataCollectionRange{offset: s.offset - 1}, field: field, prefix: comma + "\"" + field + "\":"}
			n++
			comma = ","
		}
	}
	return spans, s.end()
}

// The caller must lock and validate the same project version before executing
// this statement. Binary substrings preserve unknown fields and signed zeros.
func (a *smallRecordAttempt) prepareSummaryPatch(ctx context.Context, id any, raw []byte, updated domain.Project) (func() error, error) {
	if err := a.owner.reserve(ctx, 64<<10); err != nil {
		return nil, err
	}
	spans, err := summaryReplacements(ctx, raw)
	if err != nil {
		return nil, err
	}
	var values [2][]byte
	budget := boundedDiscussionAttempt{owner: a.owner}
	for i, span := range spans {
		var value any = updated.Summary
		if span.field == "updatedAt" {
			value = updated.UpdatedAt
		}
		if err := budget.reserveValue(ctx, value); err != nil {
			return nil, err
		}
		b, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		if span.prefix != "" {
			if err := a.owner.reserve(ctx, uint64(len(span.prefix)+len(b))); err != nil {
				return nil, err
			}
			b = append([]byte(span.prefix), b...)
		}
		values[i] = b
	}
	first, second := spans[0], spans[1]
	middle := first.offset + first.size
	args := []any{first.offset, values[0], middle + 1, second.offset - middle, values[1], second.offset + second.size + 1}
	expr := "CAST(SUBSTR(CAST(data AS BLOB),1,?) || ? || SUBSTR(CAST(data AS BLOB),?,?) || ? || SUBSTR(CAST(data AS BLOB),?) AS BLOB)"
	switch a.store.dialect {
	case "mysql":
		expr = "CONCAT(SUBSTR(data,1,?),?,SUBSTR(data,?,?),?,SUBSTR(data,?))"
	case "postgres":
		expr = "SUBSTR(data,1,?) || ?::bytea || SUBSTR(data,?,?) || ?::bytea || SUBSTR(data,?)"
	}
	return a.recordPatch(ctx, "projects", id, expr, args), nil
}
