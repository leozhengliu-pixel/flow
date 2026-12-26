package main

import (
	"context"
	"errors"
	"log"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// workflowSchedulerLeader names the leader lock of the workflow scheduler.
const workflowSchedulerLeader = "workflow-scheduler"

// workflowScheduleInterval is the scheduler's tick period.
const workflowScheduleInterval = 15 * time.Second

// electedWorkflowScheduleTick runs a scheduler tick on one replica. With a
// coordinator (every deployment of more than one replica has one) only the
// replica that takes the scheduler's leader lock runs it, as the recurring
// issue and delivery schedulers do, and it keeps the lock until hold has
// passed since it took it. A replica whose ticker fires later in the same
// interval then skips its tick instead of running the due workflows again
// from an image that may not have the leader's runs yet (it waited for the
// workspace lock, up to 5 s, reloaded the leader's commit under it and found
// the run no longer due).
//
// A run stays due until its run commits, so nothing is lost when the leader
// stops: its lock expires (redis.lockTtl) and the next elected tick runs what
// is due. Two leaders (a lock that lapsed while a tick ran) still run a
// workflow once, because runWorkflow checks it is due under the workspace
// write lock. Without a coordinator (a single process) the tick always runs.
func (s *server) electedWorkflowScheduleTick(ctx context.Context, hold time.Duration, tick func()) {
	if s.coordinator == nil {
		tick()
		return
	}
	_, err := s.coordinator.WithLeaderLock(ctx, workflowSchedulerLeader, func() error {
		taken := time.Now()
		tick()
		if rest := hold - time.Since(taken); rest > 0 {
			timer := time.NewTimer(rest)
			defer timer.Stop()
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Workflow scheduler: %v", err)
	}
}

func (s *server) boundedWorkflowScheduleTick(ctx context.Context, now time.Time) {
	for _, key := range s.store.WorkspaceKeys() {
		func() {
			read, found, err := s.store.BeginWorkflowScheduleRead(ctx, key)
			if err != nil || !found {
				return
			}
			defer read.Close()
			_ = read.VisitDue(ctx, now, func(item store.WorkflowScheduleItem) error {
				runCtx, closeOutput := beginIndependentMetadataOutputReads(ctx)
				defer closeOutput()
				var occurrence []string
				if item.OccurrenceID != "" {
					occurrence = []string{item.OccurrenceID}
				}
				_, err := s.runWorkflow(runCtx, key, item.WorkflowID, item.Trigger, item.ResourceType, item.ResourceID, true, occurrence...)
				if errors.Is(err, errScheduleConsumed) {
					scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "workflowDefinitions", ID: item.WorkflowID}}}
					_ = s.store.MutateWorkspaceScoped(store.WithScopedSelectionWrite(runCtx), key, "workflow_definition.updated", item.WorkflowID, nil, scope, func(data *domain.Bootstrap) error {
						for i := range data.WorkflowDefinitions {
							d := &data.WorkflowDefinitions[i]
							if d.ID == item.WorkflowID && d.Enabled && d.Trigger == "schedule" && d.NextRunAt != nil && d.LastRunAt != nil && !d.NextRunAt.After(*d.LastRunAt) {
								after := now
								if d.LastRunAt.After(after) {
									after = d.LastRunAt.UTC()
								}
								advanceWorkflowSchedule(d, after)
								d.UpdatedAt = now
								return nil
							}
						}
						return store.ErrNoMutation
					})
				}
				return nil
			})
		}()
	}
}
