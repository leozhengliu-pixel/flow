package store

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"

	"flow/api/internal/domain"
)

// Only labelIds belongs to the cascade. Re-encoding the project would
// discard explicit empty histories and unknown fields, changing the parent
// independently of its child rows. Splice the validated value into the
// locked preimage instead, and publish exactly the bytes persisted in SQL.
func projectLabelRemoval(ctx context.Context, work *ResourceRead, id string, before []byte, projects []domain.Project, removed map[string]bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(projects) != 1 || projects[0].ID != id {
		return nil, ErrMetadataRecordQuery
	}
	return spliceRemovedLabelIDs(ctx, work, before, projects[0].LabelIDs, removed)
}

// Project and initiative callbacks can only subtract the specified labels.
// Keep all other fields, including unknown members and implicit creators,
// byte-for-byte. Empty references in an unrelated literal match are a no-op.
func spliceRemovedLabelIDs(ctx context.Context, work *ResourceRead, before []byte, expected []string, removed map[string]bool) ([]byte, error) {
	if work != nil {
		release, err := work.retain(ctx, metadataRecordChunkBytes+4096)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	parts, err := projectBackfillFields(ctx, legacySessionJSONPart{input: bytes.NewReader(before), size: int64(len(before))}, "labelIds")
	if err != nil {
		return nil, err
	}
	part, present := parts["labelIds"]
	if !present {
		if len(expected) != 0 {
			return nil, ErrMetadataRecordQuery
		}
		return before, nil
	}
	if work != nil {
		release, err := work.retain(ctx, uint64(part.size)*16+uint64(len(before))+4096)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	end := part.start + part.size
	var labels []string
	if err := json.Unmarshal(before[part.start:end], &labels); err != nil {
		return nil, err
	}
	n := len(labels)
	labels = slices.DeleteFunc(labels, func(id string) bool { return removed[id] })
	if !slices.Equal(labels, expected) {
		return nil, ErrMetadataRecordQuery
	}
	if len(labels) == n {
		return before, nil
	}
	value, err := json.Marshal(labels)
	if err != nil {
		return nil, err
	}
	if len(StripJSONNUL(value)) != len(value) {
		return nil, ErrMetadataRecordQuery
	}
	out := make([]byte, 0, len(before)-int(part.size)+len(value))
	out = append(out, before[:part.start]...)
	out = append(out, value...)
	return append(out, before[end:]...), ctx.Err()
}
