package store

import (
	"context"
	"encoding/json"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// mutateBoundedLabelDeletion is MutateLabelDeletion for a bounded store: the
// same transaction (labelDeletionWrite's label cascade over the one-record
// projections it selects in SQL, and the label.deleted or
// label_group.deleted event without previous values), under the bounded
// writers' lock and stamp protocol. The legacy writer replaced the changed
// records in its full in-memory snapshot; here the installed logical source
// is patched with exactly the metadata records the transaction wrote or
// deleted (as a reload decodes them) and installed at the commit's stamp, so
// no workspace image is decoded. Issue rows are not part of the installed
// image. Publication is the legacy writer's: the committed event to the
// webhook sink and its payload to the realtime sink.
func (s *SQLiteStore) mutateBoundedLabelDeletion(ctx context.Context, workspace, eventType, id string, group bool, mutate func(*domain.Bootstrap) error) error {
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	if s.SmallRecordWritesEnabled() {
		return s.smallRecordWrite(ctx, workspace, false, func(ctx context.Context, a *smallRecordAttempt) error {
			ids, changes, err := s.labelDeletionWrite(ctx, a.tx, workspace, id, group, mutate, a.owner)
			if err != nil {
				return err
			}
			work := uint64(256)
			for _, deleted := range ids {
				work += 8*uint64(len(deleted)) + 32
			}
			if err := a.owner.reserve(ctx, work); err != nil {
				return err
			}
			candidate, err := labelDeletionCandidate(ctx, a.source, changes)
			if err != nil {
				return err
			}
			defer func() {
				if candidate != nil {
					candidate.Release()
				}
			}()
			event, err := labelDeletionEvent(eventType, id, ids)
			if err != nil {
				return err
			}
			if err := insertLabelDeletionEvent(ctx, a.tx, event, a.base.workspaceID); err != nil {
				return err
			}
			committing := candidate
			candidate = nil
			if err := a.commit(ctx, committing); err != nil {
				return err
			}
			s.publishLabelDeletion(ctx, workspace, event)
			return nil
		})
	}
	ctx = trackMetadataWorkDemand(metadataLogicalUnpinnedContext(ctx))
	ctx, release, err := s.admitMetadataWork(ctx, 8<<20+metadataPolicyBytes)
	if err != nil {
		return err
	}
	defer release()
	var event domain.DomainEvent
	apply := func(ctx context.Context) error {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		if s.coordinator != nil {
			if err := s.reloadResidentWorkspace(ctx, workspace); err != nil {
				return err
			}
		}
		source, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		defer source.Release()
		workspaceID, err := s.WorkspaceIDForKey(ctx, workspace)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.metadataResidency.requireCoverage {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				return err
			}
		}
		baseStamp, err := readMetadataStamp(ctx, tx, workspace)
		if err != nil {
			return err
		}
		if baseStamp.workspaceID != workspaceID {
			return ErrResourceAccessChanged
		}
		exactSource := baseStamp == source.Stamp()
		if s.coordinator != nil && !exactSource {
			return ErrConcurrentWrite
		}
		ids, changes, err := s.labelDeletionWrite(ctx, tx, workspace, id, group, mutate, nil)
		if err != nil {
			return err
		}
		event, err = labelDeletionEvent(eventType, id, ids)
		if err != nil {
			return err
		}
		if err := insertLabelDeletionEvent(ctx, tx, event, workspaceID); err != nil {
			return err
		}
		candidate, err := labelDeletionCandidate(ctx, source, changes)
		if err != nil {
			return err
		}
		defer func() {
			if candidate != nil {
				candidate.Release()
			}
		}()
		capture := tx.captureMetadataCommitStampFrom(workspace, baseStamp)
		policy, cost, err := s.metadataLogicalPolicy(ctx, candidate)
		if err != nil {
			return err
		}
		s.metadataResidency.mu.Lock()
		total := cost
		for key, bytes := range s.metadataResidency.policy {
			if key != workspace {
				total += bytes
			}
		}
		limit := s.metadataResidency.policyLimit
		s.metadataResidency.mu.Unlock()
		if total > limit {
			return ErrMetadataWorkBudget
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		finalStamp, ready := capture.result()
		if !ready {
			return ErrBoundedMetadataCoverage
		}
		sourceStamp := copyStamp{workspaceID: finalStamp.workspaceID, revision: -1}
		if exactSource {
			sourceStamp = finalStamp
		}
		if err := candidate.setStamp(sourceStamp); err != nil {
			return err
		}
		if err := s.installResidentPolicySource(workspace, policy, finalStamp, 0, cost, true, candidate); err != nil {
			return err
		}
		candidate = nil
		return nil
	}
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		if s.coordinator != nil {
			return s.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return apply(ctx) })
		}
		return apply(ctx)
	}, s.refreshConflictedLogicalMetadata(ctx, workspace))
	if err != nil {
		return err
	}
	s.dropMetadataCache(ctx, workspace)
	s.publishLabelDeletion(ctx, workspace, event)
	return nil
}

func (s *SQLiteStore) publishLabelDeletion(ctx context.Context, workspace string, event domain.DomainEvent) {
	if sink := s.webhook(); sink != nil {
		sink(workspace, event)
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: event.Payload, CreatedAt: event.CreatedAt})
	}
}

func labelDeletionEvent(eventType, id string, ids []string) (domain.DomainEvent, error) {
	payload, err := json.Marshal(map[string]any{"labelIds": ids})
	return domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: id, Payload: payload, CreatedAt: time.Now().UTC()}, err
}

func insertLabelDeletionEvent(ctx context.Context, tx *sqlTx, event domain.DomainEvent, workspaceID string) error {
	_, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID,
		Payload: event.Payload, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: workspaceID})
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
