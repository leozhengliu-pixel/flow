package store

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"flow/api/internal/domain"
)

// UpdateChatDelivery changes the three health fields only. The caller holds
// the provider configuration lock, so a disconnect cannot race this update.
func (s *SQLiteStore) UpdateChatDelivery(ctx context.Context, workspace, id string, update func(*domain.IntegrationConnection) error) error {
	const field = "integrationConnections"
	// A historical ID can resolve an earlier nested object in event
	// snapshots. Keep the original scoped writer for those records and for
	// stores without point publication or with an inline collection.
	scoped := func() error {
		return s.MutateWorkspaceScoped(WithMetadataFields(ctx, field), workspace, "integration.updated", id, nil, MetadataRecordScope{Write: []RecordKey{{Kind: field, ID: id}}}, func(data *domain.Bootstrap) error {
			for i := range data.IntegrationConnections {
				if data.IntegrationConnections[i].ID == id {
					return update(&data.IntegrationConnections[i])
				}
			}
			return nil
		})
	}
	if !s.SmallRecordWritesEnabled() || !strings.HasPrefix(id, "chat_") {
		return scoped()
	}
	err := s.smallRecordWrite(ctx, workspace, true, func(ctx context.Context, a *smallRecordAttempt) error {
		a.owner.image = s.metadataResidency.cachedResidentImage(workspace)
		var node metadataLogicalNode
		ordinal := -1
		err := a.owner.visitNativeID(ctx, field, id, func(i int, selected metadataLogicalNode) error {
			ordinal, node = i, selected
			return ErrMetadataIterationDone
		})
		if err != nil {
			return err
		}
		if ordinal < 0 {
			// A connected provider can predate its display row. Keep the existing
			// notification without recreating a connection on a delivery result.
			candidate, err := a.source.Transform(ctx, func(_ string, n metadataLogicalNode) (metadataAggregateNode, bool, error) {
				return metadataAggregateStoredNode{n}, false, nil
			})
			if err != nil {
				return err
			}
			return a.commitResolvedEvent(ctx, candidate, "integration.updated", id, nil, func(bool) (metadataAggregateNode, error) { return nil, ctx.Err() }, nil, nil)
		}
		value, err := a.owner.projectNode(ctx, node, "LastDeliveryAt", "LastError", "UpdatedAt")
		if err != nil {
			return err
		}
		item := value.Interface().(domain.IntegrationConnection)
		if err := update(&item); err != nil {
			return err
		}
		changes := map[string]reflect.Value{
			"LastDeliveryAt": reflect.ValueOf(item.LastDeliveryAt),
			"LastError":      reflect.ValueOf(item.LastError),
			"UpdatedAt":      reflect.ValueOf(item.UpdatedAt),
		}
		patch, err := a.prepareRecordJSONPatch(ctx, field, id, []string{"lastDeliveryAt", "lastError", "updatedAt"}, []any{item.LastDeliveryAt, item.LastError, item.UpdatedAt})
		if err != nil {
			return err
		}
		candidate, err := a.replaceFields(ctx, field, ordinal, changes)
		if err != nil {
			return err
		}
		resolve := func(prior bool) (metadataAggregateNode, error) {
			if prior {
				return metadataAggregateStoredNode{node}, nil
			}
			return legacyDiscussionNativeDelta{base: node, changed: changes}, nil
		}
		return a.commitResolvedEvent(ctx, candidate, "integration.updated", id, nil, resolve, func() error {
			if err := a.tx.measureWriteLock(ctx, func() error { return a.lockArrayRecord(ctx, field, id) }); err != nil {
				return err
			}
			if err := a.current(ctx); err != nil {
				return err
			}
			return patch()
		}, nil)
	})
	if errors.Is(err, ErrMetadataFieldInline) {
		return scoped()
	}
	return err
}
