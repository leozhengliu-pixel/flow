package store

import (
	"context"
	"encoding/json"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// mutateBoundedLabelDeletion is MutateLabelDeletion for a bounded store: the
// label cascade patches the installed source with exactly the records it
// changed in SQL and publishes the committed event to both sinks.
func (s *SQLiteStore) mutateBoundedLabelDeletion(ctx context.Context, workspace, eventType, id string, group bool, mutate func(*domain.Bootstrap) error) error {
	return s.smallRecordWrite(ctx, workspace, false, func(ctx context.Context, a *smallRecordAttempt) error {
		var beforeMetadata func() error
		var holdsMetadata bool
		defer func() {
			if holdsMetadata {
				// Release the SQL locks before admitting the next metadata tail,
				// including when this attempt must roll back.
				_ = a.tx.Rollback()
				s.db.labelDeleteMetadata.Release(1)
			}
		}()
		if !group && a.tx.dialect != "sqlite" {
			// The label row is already locked. Fence the metadata scan from
			// its own start so unrelated writes during issue cleanup do not
			// force the entire cascade to run again.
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
		ids, changes, err := s.labelDeletionWrite(ctx, a.tx, a.workspace, id, group, mutate, a.owner, beforeMetadata)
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
		event, err := labelDeletionEvent(eventType, id, ids)
		if err != nil {
			return err
		}
		if err := insertLabelDeletionEvent(ctx, a.tx, event, a.workspace, a.base.workspaceID); err != nil {
			return err
		}
		candidate, err := labelDeletionCandidate(ctx, a.source, changes)
		if err != nil {
			return err
		}
		if err := a.commit(ctx, candidate); err != nil {
			return err
		}
		s.publishLabelDeletion(ctx, a.workspace, event)
		return nil
	})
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

func insertLabelDeletionEvent(ctx context.Context, tx *sqlTx, event domain.DomainEvent, workspace, workspaceID string) error {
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
