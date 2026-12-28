package store

import (
	"context"
	"errors"
	"reflect"

	"flow/api/internal/domain"
)

// MarkAgentSessionRead keeps the route's full session response while updating
// only the read stamp in the stored record.
func (s *SQLiteStore) MarkAgentSessionRead(ctx context.Context, workspace, ref string, mutate func(*domain.Bootstrap) error) error {
	const event = "agent.session_read"
	legacy := func() error { return s.MutateWorkspace(ctx, workspace, "agent.session_read", ref, nil, mutate) }
	actor, hasActor := actorFromContext(ctx)
	if !s.SmallRecordWritesEnabled() || !hasActor || !metadataOutputOwnerPresent(ctx) {
		return legacy()
	}
	err := s.smallRecordWrite(ctx, workspace, true, func(ctx context.Context, a *smallRecordAttempt) error {
		var data domain.Bootstrap
		if err := a.loadActorRole(ctx, &data, actor); err != nil {
			return err
		}
		field, _, _ := metadataLogicalField("agentSessions")
		ordinal := -1
		var original domain.AgentSession
		output := &ResourceRead{store: s}
		transferred := false
		defer func() {
			if !transferred {
				output.Close()
			}
		}()
		err := a.source.fields[field].Children(ctx, func(position reflect.Value, node metadataLogicalNode) error {
			return a.owner.withHeader(ctx, node, []string{"ID", "SlugID", "UserID", "DeletedAt"}, func(value reflect.Value) error {
				header := value.Interface().(domain.AgentSession)
				if (header.ID != ref && header.SlugID != ref) || header.UserID != actor.ID || header.DeletedAt != nil {
					return nil
				}
				if err := a.lockArrayRecord(ctx, "agentSessions", header.ID); err != nil {
					return err
				}
				if err := a.current(ctx); err != nil {
					return err
				}
				value, err := output.node(ctx, node, false)
				if err != nil {
					return err
				}
				ordinal = int(position.Int())
				original = value.Interface().(domain.AgentSession)
				data.AgentSessions = []domain.AgentSession{original}
				return ErrMetadataIterationDone
			})
		})
		if err != nil && !errors.Is(err, ErrMetadataIterationDone) {
			return err
		}
		if err := mutate(&data); err != nil {
			if errors.Is(err, ErrNoMutation) {
				transferred = registerMetadataOutputClose(ctx, output.Close)
			}
			return err
		}
		if ordinal < 0 || len(data.AgentSessions) != 1 || data.AgentSessions[0].LastReadAt == nil {
			return ErrBoundedMetadataCoverage
		}
		session := data.AgentSessions[0]
		if err := a.patchOffloadedRecordJSON(ctx, "agentSessions", session.ID, []string{"lastReadAt"}, []any{session.LastReadAt}); err != nil {
			return err
		}
		candidate, err := a.replaceFields(ctx, "agentSessions", ordinal, map[string]reflect.Value{"LastReadAt": reflect.ValueOf(session.LastReadAt)})
		if err != nil {
			return err
		}
		if layout := a.source.fields[field].sessionLayout(); layout != nil {
			candidate.fields[field].keepSessionLayout(ctx, layout)
		}
		// The callback changes only the read stamp. Keep the event keyed by
		// the route reference, including the empty entity for a slug.
		resolve := func(prior bool) (metadataAggregateNode, error) {
			if original.ID != ref {
				return nil, ctx.Err()
			}
			entity := original
			if !prior {
				entity.LastReadAt = session.LastReadAt
			}
			return metadataAggregateNativeNode{value: reflect.ValueOf(entity)}, ctx.Err()
		}
		if err := a.commitResolvedEvent(ctx, candidate, event, ref, nil, resolve, nil, nil); err != nil {
			return err
		}
		transferred = registerMetadataOutputClose(ctx, output.Close)
		return nil
	})
	if errors.Is(err, ErrMetadataFieldInline) {
		return legacy()
	}
	return err
}
