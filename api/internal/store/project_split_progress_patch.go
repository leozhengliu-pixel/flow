package store

import (
	"context"
	"encoding/json"
	"strings"
)

// The progress worker scans the project once in its pinned snapshot. Keep
// at most six value ranges in document order, never the unrelated bodies.
type splitProgressRanges struct {
	parts         [len(projectProgressJSONFields) + 1]metadataCollectionRange
	order         [len(projectProgressJSONFields) + 1]int
	count         int
	closeAt, size int64
	invalid       bool
	target        compactProgressTarget
}

func (r *splitProgressRanges) record(name string, part metadataCollectionRange) {
	if strings.EqualFold(name, projectSplitCompactKey) {
		if name != projectSplitCompactKey || r.target.span.size != 0 {
			r.invalid = true
		}
		r.target.span = part
		return
	}
	for i := range r.parts {
		field := "_flowProgressCompact"
		if i < len(projectProgressJSONFields) {
			field = projectProgressJSONFields[i]
		}
		if !strings.EqualFold(field, name) {
			continue
		}
		if field != name || r.parts[i].size != 0 {
			r.invalid = true
			return
		}
		r.parts[i] = part
		r.order[r.count] = i
		r.count++
		return
	}
}

// lockTarget has checked the parent, version and journal generation. SQL
// JSON conversion could change numeric values in untouched comment bodies.
// Replace only the history values, preserving every other byte.
func (r *splitProgressRanges) patch(ctx context.Context, a *smallRecordAttempt, id string, fields []string, values []any) error {
	if r.invalid || r.closeAt <= 0 || r.closeAt >= r.size || len(fields) != len(values) || len(fields) > len(r.parts) {
		return errProjectSplitProgress
	}
	budget := boundedDiscussionAttempt{owner: a.owner}
	var encoded [len(projectProgressJSONFields) + 1][]byte
	for i, value := range values {
		if err := budget.reserveValue(ctx, value); err != nil {
			return err
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		encoded[i] = raw
	}
	var pieces []string
	var args []any
	column, placeholder := "data", "?"
	switch a.tx.dialect {
	case "sqlite":
		column = "CAST(data AS BLOB)"
	case "postgres":
		placeholder = "?::bytea"
	}
	var start int64
	add := func(part metadataCollectionRange, value []byte) error {
		if part.offset < start || part.size < 0 || part.offset+part.size > r.closeAt {
			return errProjectSplitProgress
		}
		pieces = append(pieces, "SUBSTR("+column+",?,?)", placeholder)
		args = append(args, start+1, part.offset-start, value)
		start = part.offset + part.size
		return nil
	}
	for _, i := range r.order[:r.count] {
		if i < len(fields) {
			if err := add(r.parts[i], encoded[i]); err != nil {
				return err
			}
		}
	}
	for i, name := range fields {
		if r.parts[i].size != 0 {
			continue
		}
		// A valid target already has its project ID.
		prefix := ",\"" + name + "\":"
		if err := a.owner.reserve(ctx, uint64(len(prefix)+len(encoded[i]))); err != nil {
			return err
		}
		if err := add(metadataCollectionRange{offset: r.closeAt}, append([]byte(prefix), encoded[i]...)); err != nil {
			return err
		}
	}
	pieces = append(pieces, "SUBSTR("+column+",?)")
	args = append(args, start+1, a.workspace, "projects", id, r.size)
	expr := "CAST(" + strings.Join(pieces, " || ") + " AS BLOB)"
	switch a.tx.dialect {
	case "mysql":
		expr = "CONCAT(" + strings.Join(pieces, ",") + ")"
	case "postgres":
		expr = strings.Join(pieces, " || ")
	}
	a.tx.metadataWritten = true
	result, err := a.tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data="+expr+" WHERE workspace_key=? AND field=? AND "+a.store.metadataRecordKeyEquals("record_key", "?")+" AND "+metadataByteLength(a.tx.dialect, "data")+"=?", args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConcurrentWrite
	}
	return nil
}
