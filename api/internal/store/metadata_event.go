package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// recordMetadataEvent publishes one cleanup event per person without issues.
func (s *SQLiteStore) recordMetadataEvent(ctx context.Context, workspace, eventType, aggregateID string, users []string) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	var entity any
	workspaceID := ""
	s.mu.RLock()
	if data, ok := s.workspaces[workspace]; ok {
		entity = teamMutationEntity(&data, aggregateID, len(data.Teams))
		workspaceID = data.Workspace.ID
	}
	s.mu.RUnlock()
	tx, err := s.db.BeginTx(ctx, nil)
	// Only retry a page individually after a known rollback.
	defer func() {
		if err != nil && len(users) > 1 && (tx == nil || !tx.commitStarted) && ctx.Err() == nil {
			var failures []error
			for _, user := range users {
				if canceled := ctx.Err(); canceled != nil {
					err = interruptedTeamCleanup(failures, canceled)
					return
				}
				failures = append(failures, s.recordMetadataEvent(ctx, workspace, eventType, aggregateID, []string{user}))
			}
			err = errors.Join(failures...)
		}
	}()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var head int64
	if tx.dialect == "sqlite" && workspaceID != "" {
		head, err = nextWorkspaceSeq(ctx, tx, workspaceID, len(users))
		if err != nil {
			return err
		}
	}
	events := make([]domain.DomainEvent, len(users))
	args := make([]any, 0, len(users)*9)
	for i, user := range users {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := json.Marshal(map[string]string{"userId": user})
		if err != nil {
			return err
		}
		event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregateID, Payload: raw, CreatedAt: time.Now().UTC()}
		events[i] = event
		seq := head - int64(len(users)-1-i)
		values, err := domainEventArgs(ctx, tx, domainEventRow{ID: event.ID, Type: eventType, AggregateID: aggregateID, Payload: raw, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: workspaceID}, seq)
		if err != nil {
			return err
		}
		args = append(args, values...)
	}
	if _, err := tx.ExecContext(ctx, insertEventSQL+strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?),", len(users)), ","), args...); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, event := range events {
		s.publishMutation(ctx, workspace, event, enrichRealtimePayload(event.Payload, entity, eventType))
	}
	return nil
}
