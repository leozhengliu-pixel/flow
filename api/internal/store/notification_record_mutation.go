package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func (s *SQLiteStore) NotificationRecord(ctx context.Context, workspace, userID, id string) (domain.Notification, error) {
	var raw []byte
	var result domain.Notification
	err := s.db.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=? AND owner_id=?`, workspace, id, userID).Scan(&raw)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, err
	}
	if result.RecipientID != userID {
		return domain.Notification{}, sql.ErrNoRows
	}
	refs, err := s.readIssueReferences(ctx, workspace, []string{result.Actor.ID})
	if err != nil {
		return result, err
	}
	if actor, ok := refs.users[result.Actor.ID]; ok {
		result.Actor = actor
	}
	return result, nil
}

// NotificationStateChanges includes both owners on reassignment and the old
// owner on removal. record journal uses it with the records captured by its write journal.
func NotificationStateChanges(workspace string, before, after *domain.Notification) []NotificationStateChange {
	if before == nil && after == nil {
		return nil
	}
	if before != nil && after != nil {
		oldJSON, oldErr := json.Marshal(before)
		newJSON, newErr := json.Marshal(after)
		if oldErr == nil && newErr == nil && bytes.Equal(oldJSON, newJSON) {
			return nil
		}
	}
	var changes []NotificationStateChange
	for _, item := range []*domain.Notification{before, after} {
		if item != nil && item.RecipientID != "" {
			changes = append(changes, NotificationStateChange{WorkspaceKey: workspace, RecipientID: item.RecipientID, ChangedIDs: []string{item.ID}})
		}
	}
	return changes
}

// A new group changes created_at. Aggregating in place changes the
// activity or count, independently of recipient timestamps.
type notificationOccurrence struct {
	created, activity, count string
}

func (s *SQLiteStore) notificationGeneration() string {
	return "n.created_at,COALESCE(" + s.jsonText("n.data", "activityId") + ",''),COALESCE(" + s.jsonText("n.data", "occurrenceCount") + ",'0')"
}

func (s *SQLiteStore) notificationPoint(columns string) string {
	table, lock := "workspace_content_records n", " FOR UPDATE"
	if s.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	if s.dialect == "sqlite" {
		lock = ""
	}
	return "SELECT " + columns + " FROM " + table + " WHERE n.workspace_key=? AND n.kind='notification' AND n.resource_id=? AND n.id=? AND n.owner_id=?" + lock
}

func (s *SQLiteStore) notificationResourceOrder() string {
	switch s.dialect {
	case "mysql":
		return "BINARY n.resource_id"
	case "postgres":
		return `n.resource_id COLLATE "C"`
	}
	return "n.resource_id"
}

func (s *SQLiteStore) UpdateNotificationRecord(ctx context.Context, workspace, userID, id, eventType string, input any, mutate func(*domain.Notification)) (domain.Notification, error) {
	var result domain.Notification
	var event domain.DomainEvent
	var realtime json.RawMessage
	var output *ResourceRead
	if s.BoundedMetadataEnabled() {
		output = &ResourceRead{store: s}
		defer output.Close()
		ctx = withIssueRecordWriteAdmission(ctx, s)
	}
	var first notificationOccurrence
	var resource string
	selected := false
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		result = domain.Notification{}
		tx, err := s.lockWorkspaceWritesWithOptions(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer s.unlockWorkspaceWrites()
		defer tx.Rollback()
		if err := tx.reserveInboxRetry(ctx); err != nil {
			return err
		}
		generation := s.notificationGeneration()
		if !selected {
			order := s.notificationResourceOrder()
			if err := tx.QueryRowContext(ctx, "SELECT n.resource_id,"+generation+" FROM workspace_content_records n WHERE n.workspace_key=? AND n.kind='notification' AND n.id=? AND n.owner_id=? ORDER BY "+order+" LIMIT 1", workspace, id, userID).Scan(&resource, &first.created, &first.activity, &first.count); err != nil {
				return err
			}
			selected = true
		}
		var raw []byte
		var current notificationOccurrence
		if err := tx.QueryRowContext(ctx, s.notificationPoint("n.data,"+generation), workspace, resource, id, userID).Scan(&raw, &current.created, &current.activity, &current.count); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return err
		}
		if result.RecipientID != userID {
			return sql.ErrNoRows
		}
		var comparison *ResourceRead
		if output != nil {
			comparison = &ResourceRead{store: s}
			defer comparison.Close()
		}
		previous, err := encodeOwnedMetadataValue(ctx, comparison, result)
		if err != nil {
			return err
		}
		stamped := result.UpdatedAt
		readAt := result.ReadAt
		mutate(&result)
		if first != current && readAt == nil {
			result.ReadAt = nil
		}
		unstamped := result
		unstamped.UpdatedAt = stamped
		next, err := encodeOwnedMetadataValue(ctx, comparison, unstamped)
		if errors.Is(err, ErrMetadataWorkBudget) {
			return err
		}
		if err == nil && bytes.Equal(previous, next) {
			// An update to the current values (its updatedAt aside) writes
			// nothing and keeps the stored record.
			result = unstamped
			return ErrNoMutation
		}
		if comparison != nil {
			comparison.Close()
		}
		if err := writeContentRecord(ctx, tx, workspace, "notification", resource, result); err != nil {
			return err
		}
		payload, err := encodeOwnedMetadataValue(ctx, output, input)
		if err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: id, Payload: payload, CreatedAt: time.Now().UTC()}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: id, Payload: payload, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceKey: workspace}); err != nil {
			return err
		}
		if output != nil {
			realtime, err = s.encodeMetadataRealtimePayload(ctx, output, payload, result, eventType)
			if err != nil {
				return err
			}
		} else {
			realtime = enrichMetadataRealtimePayload(payload, result, eventType)
		}
		return tx.Commit()
	}, nil)
	if errors.Is(err, ErrNoMutation) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if sink := s.webhook(); sink != nil {
		sink(workspace, webhookEvent(ctx, event, realtime))
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: id, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: realtime, CreatedAt: event.CreatedAt})
	}
	return result, nil
}
