package main

import (
	"context"
	"errors"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// startLoopRun selects the loop and its target, commits the version stamp,
// then hands the run to a local or remote worker.
func (s *server) startLoopRun(ctx context.Context, workspace, loopID string, trigger loopTrigger, actorID string) (domain.LoopRun, error) {
	for range 3 {
		run, err := s.tryStartLoopRun(ctx, workspace, loopID, trigger, actorID)
		if !errors.Is(err, store.ErrLoopStartChanged) {
			return run, err
		}
	}
	return domain.LoopRun{}, store.ErrLoopStartChanged
}

// loopStartReadError lets the queue repeat a start whose read was interrupted.
func loopStartReadError(err error) error {
	if errors.Is(err, context.Canceled) || isRetryableBusy(err) || databaseUnavailable(err) || store.IsDatabaseLockConflict(err) {
		return errors.Join(store.ErrEventReceiversUnavailable, err)
	}
	return err
}

func (s *server) tryStartLoopRun(ctx context.Context, workspace, loopID string, trigger loopTrigger, actorID string) (domain.LoopRun, error) {
	read, ok, err := s.store.BeginLoopRunStartRead(ctx, workspace, loopID)
	if err != nil {
		return domain.LoopRun{}, err
	}
	if !ok {
		return domain.LoopRun{}, errNotFound
	}
	defer read.Close()
	data := read.Data
	workspace = data.Workspace.URLKey
	loop := loopByID(&data, loopID)
	if loop == nil {
		return domain.LoopRun{}, errNotFound
	}
	if !trigger.scheduleNext.IsZero() && (loop.TriggerType != "schedule" || !loopLive(*loop) ||
		loop.NextRunAt == nil || !loop.NextRunAt.Equal(trigger.scheduleNext) || loopScheduleKey(*loop) != trigger.scheduleConfig) {
		return domain.LoopRun{}, errConflict
	}
	if err := s.loopRunnable(data, *loop); err != nil {
		return domain.LoopRun{}, err
	}
	guardKey := loopID + "|" + trigger.EntityID
	if !loopGuards.claim(guardKey, trigger.Kind == "event", time.Now(), func(id string) bool {
		var previous domain.LoopRun
		previous, err = s.store.LoopRun(ctx, workspace, id)
		return err == nil && previous.Status != "running"
	}) {
		if trigger.Kind == "schedule" && err != nil && !errors.Is(err, store.ErrLoopRunNotFound) {
			return domain.LoopRun{}, errors.Join(store.ErrEventReceiversUnavailable, err)
		}
		return domain.LoopRun{}, errConflict
	}
	now := time.Now().UTC()
	run := domain.LoopRun{ID: firstNonEmpty(trigger.bulkRunID, idgen.New("loop_run_")), LoopID: loopID, Status: "running", Trigger: trigger.Kind, EventType: trigger.EventType, EntityType: trigger.EntityType, EntityID: trigger.EntityID, ActorID: actorID, StartedAt: now}
	if trigger.EntityType == "issue" {
		if issue, err := s.store.IssueRecord(ctx, workspace, trigger.EntityID); err == nil && (trigger.bulkRunID == "" || issue.ID == trigger.EntityID) {
			run.EntityIdentifier = issue.Identifier
		} else if trigger.bulkRunID != "" {
			if err = loopStartReadError(err); !errors.Is(err, store.ErrEventReceiversUnavailable) {
				err = errors.Join(errConflict, err)
			}
			loopGuards.abandon(guardKey, err)
			return domain.LoopRun{}, err
		}
	} else if trigger.EntityID != "" {
		if err := read.LoadEntity(ctx, trigger.EntityType, trigger.EntityID); err != nil {
			loopGuards.abandon(guardKey, err)
			return domain.LoopRun{}, err
		}
		run.EntityIdentifier = loopEventEntityName(read.Data, loopEvent{EntityType: trigger.EntityType, EntityID: trigger.EntityID})
	}
	run.TriggerLabel = loopTriggerLabel(trigger, run.EntityIdentifier)
	run.TriggerReason, run.TriggerValue = trigger.Reason.Code, trigger.Reason.Value
	run.Occurrence = loopRunOccurrence(*loop, trigger, now)
	trigger.Occurrence = run.Occurrence
	if loop.WebSearch && !s.webSearchAvailable() {
		run.Notices = append(run.Notices, loopWebSearchUnavailable)
	}
	if contract, ok := loopStoredContract(*loop); ok {
		run.ExpectedOutputs = loopContractRequiredKinds(contract)
	}
	limits := s.loopLimits()
	registry := s.loopRunRegistry()
	onWorker := s.loopRunsOnWorker()
	// Keep the start's cancellation without borrowing request values.
	// MutationContext carries the input read's work demand to the stamp.
	writeCtx := context.Background()
	if ctx.Done() != nil {
		var stop context.CancelFunc
		writeCtx, stop = bindLifetime(writeCtx, ctx)
		defer stop()
	}
	var budgetErr error
	if onWorker {
		budgetErr = s.reserveWorkerLoopRun(writeCtx, workspace, limits, &run)
		if errors.Is(budgetErr, errConflict) || errors.Is(budgetErr, store.ErrEventReceiversUnavailable) {
			loopGuards.abandon(guardKey, budgetErr)
			return domain.LoopRun{}, budgetErr
		}
	} else {
		budgetErr = registry.reserve(workspace, limits)
	}
	stampCtx, err := read.MutationContext(writeCtx)
	if err == nil {
		err = s.store.MutateLoopRunStart(stampCtx, workspace, loopID, map[string]any{"runId": run.ID, "trigger": trigger.Kind}, func(data *domain.Bootstrap) error {
			item := loopByID(data, loopID)
			if item == nil {
				return errNotFound
			}
			if !trigger.scheduleNext.IsZero() && (item.NextRunAt == nil || !item.NextRunAt.Equal(trigger.scheduleNext)) {
				return errConflict
			}
			version := ensureLoopVersion(data, item)
			run.VersionID, run.Version = version.ID, version.Version
			item.LastRunAt = &now
			return nil
		})
	}
	if err != nil {
		if budgetErr == nil && !onWorker {
			registry.unreserve(workspace)
		}
		loopGuards.abandon(guardKey, err)
		return domain.LoopRun{}, err
	}
	if budgetErr != nil {
		loopGuards.finishing(guardKey, run.ID)
		defer loopGuards.releaseRun(guardKey, run.ID)
		run.Status, run.FailureReason, run.Error, run.FinishedAt = "failed", "budget_exhausted", budgetErr.Error(), &now
		if err := s.store.CreateLoopRun(writeCtx, workspace, run, store.LoopRunLease{}); err != nil {
			return domain.LoopRun{}, err
		}
		s.publishLoopRunEvent(workspace, "loop_run.finished", run)
		return run, nil
	}
	if onWorker {
		defer loopGuards.release(guardKey)
		return s.queueLoopRunOnWorker(writeCtx, workspace, *loop, trigger, run, limits)
	}
	// The local run keeps the captured loop, so it keeps the loop's allowance.
	releaseLoop, err := read.ExecutionLease()
	if err != nil {
		registry.unreserve(workspace)
		loopGuards.release(guardKey)
		return domain.LoopRun{}, err
	}
	run.HeartbeatAt = &now
	work := s.registerLoopWork(workspace, run.ID, limits)
	if err := s.store.CreateLoopRun(writeCtx, workspace, run, store.LoopRunLease{Owner: s.loopInstanceID(), ExpiresAt: now.Add(limits.LeaseTTL)}); err != nil {
		releaseLoop()
		work.abandon()
		loopGuards.release(guardKey)
		return domain.LoopRun{}, err
	}
	current := *loop
	if !s.goBackground(func(context.Context) {
		defer releaseLoop()
		recorder := &loopRunRecorder{s: s, workspace: workspace, run: run}
		s.runLoopWork(work, workspace, limits, func(ctx context.Context) error {
			return s.executeLoopRun(ctx, workspace, current, trigger, recorder)
		}, func(ctx context.Context, runErr error) {
			loopGuards.finishing(guardKey, run.ID)
			defer loopGuards.releaseRun(guardKey, run.ID)
			s.finishLoopRun(ctx, workspace, current, recorder, runErr)
		})
	}) {
		releaseLoop()
		work.abandon()
		loopGuards.release(guardKey)
	}
	return run, nil
}
