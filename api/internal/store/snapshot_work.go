package store

import (
	"context"
	"testing"

	"flow/api/internal/telemetry"
)

// tryAdmitAdditionalMetadataWork reserves an independent child allowance without
// waiting while a caller owns a SQL snapshot. The parent's allowance is neither
// reused nor enlarged; both remain charged until their separate releases.
func (s *SQLiteStore) tryAdmitAdditionalMetadataWork(ctx context.Context, bytes int) (context.Context, func(), error) {
<<<<<<< HEAD
	switch family := ctx.Value(issueFamilyWorkKey{}).(type) {
	case func():
		if next, release, err := s.tryMetadataWork(ctx, bytes, true); err != ErrMetadataWorkBudget {
			return next, release, err
		}
		family() // Drop optional rows and retry just this admission.
	case *resourceReadAllowance:
		if release := family.reserve(uint64(bytes)); release != nil {
			return ctx, release, nil
		}
=======
	if b, _ := ctx.Value(inboxGroupLockKey{}).(*issueInbox); b != nil && (b.notices != nil || b.channels != nil) {
		if next, release, err := s.tryMetadataWork(ctx, bytes, true); err != ErrMetadataWorkBudget {
			return next, release, err
		}
		b.notices, b.channels = nil, nil
		b.owner.Close()
>>>>>>> lr/later-fresh-notices
	}
	return s.tryMetadataWork(ctx, bytes, false)
}

// A declined optimization must not advertise a failed mandatory allocation
// or make a writer wait for room it does not need.
func (s *SQLiteStore) tryMetadataWork(ctx context.Context, bytes int, optional bool) (context.Context, func(), error) {
	return s.trySnapshotWork(ctx, bytes, optional, false)
}

// tryAdmitSnapshotWork never queues while a SQL reader is held. A nested
// operation may reuse an existing allowance only within its original size.
func (s *SQLiteStore) tryAdmitSnapshotWork(ctx context.Context, bytes int, reuse bool) (context.Context, func(), error) {
	return s.trySnapshotWork(ctx, bytes, false, reuse)
}

func (s *SQLiteStore) trySnapshotWork(ctx context.Context, bytes int, optional, reuse bool) (context.Context, func(), error) {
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
	if parent, ok := ctx.Value(metadataWorkLeaseKey{}).(*metadataWorkLease); ok && parent.budget == budget {
		if !parent.live || (reuse && bytes > parent.bytes) {
			admission.Refused(false)
			return ctx, nil, ErrMetadataWorkBudget
		}
		if reuse {
			return ctx, func() {}, nil
		}
	}
	demand := metadataWorkDemandFrom(ctx)
	class := metadataWorkClassFrom(ctx)
	fit, protected := budget.admits(bytes, class)
	fitsAlone := bytes > 0 && demand.fits(bytes, budget.limit)
	// The single oversized operation exception in admits also applies
	// when one refresh acquired the idle budget in several pieces.
	if class == workRefresh && !fit && fitsAlone && demand != nil && budget.refreshCanBorrow() {
		demand.mu.Lock()
		fit = demand.active == budget.used
		demand.mu.Unlock()
	}
	if testing.Testing() && budget.observeAdmission != nil {
		(*budget.observeAdmission)(ctx, bytes, !fitsAlone || !fit)
	}
	if !fitsAlone || !fit {
		page, _ := ctx.Value(issueContentPageKey{}).(*issueContentBatch)
		if optional || ctx.Value(optionalReferenceProjection{}) == true || ctx.Value(optionalResourceWindowKey{}) == true ||
			page != nil && page.limit > 1 || ctx.Value(inboxGroupLockKey{}) == true {
			return ctx, nil, ErrMetadataWorkBudget
		}
		if fitsAlone && demand != nil {
			// The attempt would fit the budget: other work holds the room
			// this admission needs.
			demand.refuseSnapshot(bytes, class)
			admission.Refused(true)
			WriteAdmissionFrom(ctx).Refuse(telemetry.WorkAdmission, "work_budget")
			return ctx, nil, errMetadataWorkContended
		}
		admission.Refused(false)
		return ctx, nil, ErrMetadataWorkBudget
	}
	lease := budget.charge(demand, admission, bytes, class, protected)
	return context.WithValue(ctx, metadataWorkLeaseKey{}, lease), lease.releaser(demand, admission), nil
}
