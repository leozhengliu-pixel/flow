package store

import (
	"context"
	"flow/api/internal/domain"
)

// Offline only. The caller has indexed the original, canonical field names
// and proved that the one stored row equals projectSplitProgressImage(p)
// in this snapshot. That row always encodes nil and false. A compact parent
// would need these six presence bits to preserve omitted fields as well.
func projectSplitExactProgress(ctx context.Context, owner *ResourceRead, fields map[string]legacySessionJSONPart, p *domain.Project) (uint8, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if owner == nil || owner.closed || owner.store == nil || p == nil || !validProjectChildID(p.ID) {
		return 0, ErrMetadataRecordQuery
	}
	values := projectSplitProgressImage(p)
	// Bit positions are persistent. Append only.
	checks := [...]struct {
		name  string
		value any
		zero  bool
	}{
		{"issueCountHistory", values.IssueCountHistory, values.IssueCountHistory == nil},
		{"scopeHistory", values.ScopeHistory, values.ScopeHistory == nil},
		{"completedScopeHistory", values.CompletedScopeHistory, values.CompletedScopeHistory == nil},
		{"inProgressScopeHistory", values.InProgressScopeHistory, values.InProgressScopeHistory == nil},
		{"progressHistory", values.ProgressHistory, values.ProgressHistory == nil},
		{"_flowProgressCompact", values.Compact, !values.Compact},
	}
	var mask uint8
	var total int64
	for i, c := range checks {
		part, ok := fields[c.name]
		if !ok {
			if !c.zero {
				return 0, errProjectSplitMismatch
			}
			continue
		}
		if part.input == nil || part.start < 0 || part.size <= 0 {
			return 0, errProjectSplitMismatch
		}
		if part.size > projectSplitBatchBytes-total {
			return 0, ErrMetadataWorkBudget
		}
		total += part.size
		if err := func() error {
			scratch := &ResourceRead{store: owner.store, allowance: owner.allowance}
			defer scratch.Close()
			left, err := largeRowPartBytes(ctx, scratch, part, 1)
			if err != nil {
				return err
			}
			right, err := encodeOwnedMetadataValue(ctx, scratch, c.value)
			if err != nil {
				return err
			}
			return projectSplitExactJSON(ctx, scratch, left, right)
		}(); err != nil {
			return 0, err
		}
		mask |= 1 << i
	}
	return mask, ctx.Err()
}
