package store

import (
	"context"

	"flow/api/internal/telemetry"
)

// tryAdmitAdditionalMetadataWork reserves an independent child allowance without
// waiting while a caller owns a SQL snapshot. The parent's allowance is neither
// reused nor enlarged; both remain charged until their separate releases.
func (s *SQLiteStore) tryAdmitAdditionalMetadataWork(ctx context.Context, bytes int) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	if s.metadataResidency == nil {
		return ctx, func() {}, nil
	}
	budget := s.metadataResidency.work
	admission := budget.recorder.BeginAdmission(ctx)
	defer admission.End()
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	if parent, ok := ctx.Value(metadataWorkLeaseKey{}).(*metadataWorkLease); ok && parent.budget == budget && !parent.live {
		admission.Refused(false)
		return ctx, nil, ErrMetadataWorkBudget
	}
	demand := metadataWorkDemandFrom(ctx)
	// An interactive write may use the write reserve (metadataWorkBudget).
	fit, queued := budget.admits(bytes, metadataWorkClassFrom(ctx))
	if bytes <= 0 || bytes > budget.limit || !fit {
		if bytes > 0 && demand != nil && demand.fits(bytes, budget.limit) {
			// The attempt would fit the budget: other work holds the room
			// this admission needs.
			demand.refuse(bytes)
			admission.Refused(true)
			WriteAdmissionFrom(ctx).Refuse(telemetry.WorkAdmission, "work_budget")
			return ctx, nil, errMetadataWorkContended
		}
		admission.Refused(false)
		return ctx, nil, ErrMetadataWorkBudget
	}
	lease := budget.charge(ctx, demand, admission, bytes, queued)
	return context.WithValue(ctx, metadataWorkLeaseKey{}, lease), lease.releaser(demand, admission), nil
}
