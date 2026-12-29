package store

import (
	"cmp"
	"context"
	"reflect"

	"flow/api/internal/domain"
)

// KeepIssueResults owns already-materialized native response values through
// ctx's output lifetime. A transactional producer must call it before commit.
func (s *SQLiteStore) KeepIssueResults(ctx context.Context, issues []domain.Issue, affected []domain.IssueVersion) error {
	if !s.BoundedMetadataEnabled() || !metadataOutputOwnerPresent(ctx) {
		return ErrBoundedMetadataCoverage
	}
	// Mirror the native slice charge, counting identical views of the first label array once.
	cost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(issues[:0]), 0)
	if err != nil {
		return err
	}
	for i, issue := range issues {
		first, labels := issues[0].Labels, issue.Labels
		if i > 0 && len(labels) > 0 && len(labels) == len(first) && cap(labels) == cap(first) && &labels[0] == &first[0] {
			issue.Labels = nil
		}
		part, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(issue), 1)
		cost += uint64(reflect.TypeFor[domain.Issue]().Size())*2 + 64 + part
		if err != nil || cost > uint64(metadataWorkBytes()) {
			return cmp.Or(err, ErrMetadataWorkBudget)
		}
	}
	var extra uint64
	if len(issues) > 0 {
		// The handler attaches this sidecar only after optional triage.
		// Meter it on a detached header without changing that timing.
		head := issues[0]
		head.AffectedIssues = affected
		extra, err = metadataAggregateNativeCost(ctx, reflect.ValueOf(head.AffectedIssues), 0)
		if err != nil {
			return err
		}
	}
	if cost > uint64(metadataWorkBytes())-4096 || extra > uint64(metadataWorkBytes())-4096-cost {
		return ErrMetadataWorkBudget
	}
	owner := &ResourceRead{store: s}
	if err := owner.reserve(ctx, cost+extra+4096); err != nil {
		owner.Close()
		return err
	}
	owner.Data.Issues = issues
	if !registerMetadataOutputClose(ctx, owner.Close) {
		owner.Close()
		return ErrBoundedMetadataCoverage
	}
	return nil
}
