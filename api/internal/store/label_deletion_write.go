package store

import (
	"context"
	"encoding/json"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// mutateBoundedLabelDeletion is MutateLabelDeletion for a bounded store: the
// deletion patches the installed source with exactly the records it
// changed in SQL and publishes the committed event to both sinks.
func (s *SQLiteStore) mutateBoundedLabelDeletion(ctx context.Context, workspace, eventType, id string, group bool, mutate func(*domain.Bootstrap) error) error {
	return s.smallRecordWrite(ctx, workspace, false, func(ctx context.Context, a *smallRecordAttempt) error {
		var beforeMetadata func() error
		var holdsMetadata bool
		releaseMetadata := func() {
			if holdsMetadata {
				s.db.labelDeleteMetadata.Release(1)
				holdsMetadata = false
			}
		}
		defer func() {
			if holdsMetadata {
				// On failure, release the SQL locks before the next delete.
				_ = a.tx.Rollback()
				releaseMetadata()
			}
		}()
		if !group && a.tx.dialect != "sqlite" {
			// The label row is already locked. Fence the metadata scan from
			// its own start, after waiting for the preceding label delete.
			beforeMetadata = func() error {
				if err := s.db.labelDeleteMetadata.Acquire(ctx, 1); err != nil {
					return err
				}
				holdsMetadata = true
				stamp, err := readMetadataStamp(ctx, a.tx, a.workspace)
				if err != nil {
					return err
				}
				if stamp.workspaceID != a.base.workspaceID {
					return ErrConcurrentWrite
				}
				if stamp != a.source.Stamp() || a.source.behind.Load() {
					source, err := s.retainMetadataLogicalSource(ctx, a.workspace)
					if err != nil {
						return err
					}
					if source.Stamp().workspaceID != stamp.workspaceID {
						source.Release()
						return ErrConcurrentWrite
					}
					a.owner.source.Release()
					a.owner.source, a.source = source, source
				}
				a.base = stamp
				return nil
			}
		}
		event, changes, job, err := s.labelDeletionWrite(ctx, a.tx, a.workspace, eventType, id, group, mutate, a.owner, beforeMetadata)
		if err != nil {
			return err
		}
		if err := a.owner.reserve(ctx, 4*uint64(len(event.Payload))+256); err != nil {
			return err
		}
		if err := insertLabelDeletionEvent(ctx, a.tx, event, a.workspace, a.base.workspaceID, job); err != nil {
			return err
		}
		candidate, err := labelDeletionCandidate(ctx, a.source, changes)
		if err != nil {
			return err
		}
		// Once the directory is installed, event numbering and delivery can
		// overlap the next delete's transaction.
		if err := a.commitChecked(ctx, candidate, nil, releaseMetadata); err != nil {
			return err
		}
		s.publishLabelDeletion(ctx, a.workspace, event)
		return nil
	})
}

func (s *SQLiteStore) publishLabelDeletion(ctx context.Context, workspace string, event domain.DomainEvent) {
	s.invalidateHotCache(ctx, workspace, event.Type, event.AggregateID)
	if sink := s.webhook(); sink != nil {
		sink(workspace, event)
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: event.Payload, CreatedAt: event.CreatedAt})
	}
}

func labelDeletionEvent(eventType, id string, ids []string, base domain.Bootstrap, issueLabels bool) (domain.DomainEvent, error) {
	fields := map[string]any{"labelIds": ids}
	if issueLabels {
		// Authorize realtime removal from issue projections after the
		// directory rows are gone.
		scopes := make(map[string]string, len(ids))
		for _, label := range base.Labels {
			scopes[label.ID] = label.Scope
		}
		scope := scopes[id]
		if len(base.LabelGroups) != 0 {
			scope = base.LabelGroups[0].Scope
		}
		fields["deletedScope"] = scope
		fields["deletedLabelScopes"] = scopes
	}
	payload, err := json.Marshal(fields)
	return domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: id, Payload: payload, CreatedAt: time.Now().UTC()}, err
}

func insertLabelDeletionEvent(ctx context.Context, tx *sqlTx, event domain.DomainEvent, workspace, workspaceID string, cascade *PostCommitJob) error {
	if cascade != nil {
		tx.labelDeletionWorkspace = workspace
		// Stage the cascade after the metadata callbacks. Defer their
		// suggestion prune until the cascade has recorded issue history.
		previous, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan)
		var plan *PostCommitPlan
		ctx, plan = WithPostCommitPlan(ctx, event.Type)
		if previous != nil && previous.event == event.Type {
			for _, job := range previous.jobs {
				if job.Kind == PostCommitPrune && job.Subject == "label" {
					cascade.Subject, cascade.Before = job.Subject, job.Before
					continue
				}
				plan.Add(job)
			}
		}
		// Leave room for other deletes in the same burst to acknowledge.
		cascade.AvailableAt = event.CreatedAt.Add(2 * time.Second)
		plan.Add(*cascade)
	}
	_, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID,
		Payload: event.Payload, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceKey: workspace, WorkspaceID: workspaceID})
	return err
}

func labelDeletionCandidate(ctx context.Context, source *metadataLogicalSource, changes map[string]map[string]json.RawMessage) (*metadataLogicalSource, error) {
	var patches []metadataLogicalRecordPatch
	for _, field := range sortedKeys(changes) {
		for _, key := range sortedKeys(changes[field]) {
			raw := changes[field][key]
			if len(raw) == 0 {
				raw = nil
			}
			patches = append(patches, metadataLogicalRecordPatch{key: metadataRecordKey{field, key}, raw: raw})
		}
	}
	return metadataLogicalPatchRecords(ctx, source, patches)
}
