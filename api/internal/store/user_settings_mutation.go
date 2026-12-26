package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// userSettingsRecordMutation reports a personal settings write that only
// changes the actor's own userSettings entry. Username changes stay on the
// workspace path, which validates uniqueness against a fresh snapshot.
func userSettingsRecordMutation(eventType string, payload any) bool {
	if eventType != "user_settings.updated" {
		return false
	}
	raw, err := json.Marshal(payload)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for key := range fields {
		if strings.EqualFold(key, "username") {
			return false
		}
	}
	return true
}

// mutateUserSettingsRecord applies a personal settings write by rewriting only
// the changed userSettings metadata records, instead of cloning and
// re-encoding the whole workspace snapshot.
func (s *SQLiteStore) mutateUserSettingsRecord(ctx context.Context, workspace, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	if s.coldWrite != nil {
		s.coldWrite.requested = workspace
	}
	var event domain.DomainEvent
	var realtimePayload json.RawMessage
	apply := func() error {
		if s.coldWrite != nil {
			if err := s.writeMu.LockContext(ctx); err != nil {
				return err
			}
			var err error
			workspace, err = s.refreshColdFullWriteLocked(ctx)
			if err != nil {
				s.writeMu.Unlock()
				return err
			}
			s.mu.Lock()
		} else if err := s.lockWorkspaceWritesContext(ctx); err != nil {
			return err
		}
		defer s.unlockWorkspaceWrites()
		current, ok := s.workspaces[workspace]
		if !ok {
			return fmt.Errorf("workspace %q: %w", workspace, errors.New("not found"))
		}
		// mu holds the copy (and its revision) until the install.
		base, baseKnown := s.copyRevisionLocked(workspace)
		ctx, copyWrite := s.watchMetadataWriteFrom(ctx, workspace, base, baseKnown)
		actor, hasActor := actorFromContext(ctx)
		role := ""
		if hasActor {
			var err error
			role, err = s.mutationWorkspaceRole(ctx, current.Workspace.ID, actor.ID)
			if err != nil && !errors.Is(err, ErrAuthForbidden) {
				return err
			}
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		lock := ""
		if s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		next := current
		next.UserSettings = maps.Clone(current.UserSettings)
		if next.UserSettings == nil {
			next.UserSettings = map[string]domain.UserSettings{}
		}
		// Installed defaults are not a stored merge base. Read the locked row
		// if it exists, and otherwise allow the user's first settings write.
		id := mutationAggregateID(ctx)
		storedAggregate := false
		if id != "" {
			var raw []byte
			err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?`+lock, workspace, id).Scan(&raw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				var stored domain.UserSettings
				if err := json.Unmarshal(raw, &stored); err != nil {
					return err
				}
				next.UserSettings[id] = stored
				storedAggregate = true
			}
		}
		before := maps.Clone(next.UserSettings)
		if hasActor {
			next.Viewer = actor
			if role != "" {
				next.ViewerRole = role
			}
		}
		aggregateID, err := mutate(&next)
		if err != nil {
			return err
		}
		refs := newIssueReferences(domain.Bootstrap{Users: current.Users})
		// A map stored inline (an over-long key) has no rows: write the whole
		// map as the legacy delta writer does instead of row by row.
		inline, err := s.inlineMetadataFields(ctx, tx, workspace, "userSettings")
		if err != nil {
			return err
		}
		rowKeys, removed := sortedKeys(next.UserSettings), before
		if len(inline) > 0 {
			written := current
			written.UserSettings = next.UserSettings
			if err := s.writeInlineMetadataFields(ctx, tx, workspace, written, inline); err != nil {
				return err
			}
			rowKeys, removed = nil, nil
		}
		for _, key := range rowKeys {
			value := next.UserSettings[key]
			previous, existed := before[key]
			if existed && reflect.DeepEqual(previous, value) {
				continue
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return err
			}
			// Settings other than the actor's come from this server's copy:
			// apply only this change onto the stored record.
			var base []byte
			stored := existed && (key != id || storedAggregate)
			if stored {
				if base, err = json.Marshal(previous); err != nil {
					return err
				}
			}
			rebased, write, err := rebaseMetadataRecordWrite(ctx, tx, workspace, refs, "userSettings", key, base, raw)
			if err != nil {
				return err
			}
			if !write {
				delete(next.UserSettings, key)
				continue
			}
			if !bytes.Equal(rebased, raw) {
				var merged domain.UserSettings
				if err := json.Unmarshal(rebased, &merged); err != nil {
					return err
				}
				next.UserSettings[key], raw = merged, rebased
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'userSettings',?,0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET collection_order=excluded.collection_order,data=excluded.data`, workspace, key, raw); err != nil {
				return err
			}
			if !stored {
				if err := ensureOAuthMetadataShape(ctx, tx, workspace, "userSettings", "map", lock); err != nil {
					return err
				}
			}
			if err := writeCustomerFilterRecord(ctx, tx, workspace, "userSettings", key, raw); err != nil {
				return err
			}
			if err := syncMetadataSearchDocument(ctx, tx, workspace, "userSettings", key, raw); err != nil {
				return err
			}
		}
		for key := range removed {
			if _, ok := next.UserSettings[key]; !ok {
				if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?`, workspace, key); err != nil {
					return err
				}
			}
		}
		payloadRaw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregateID, Payload: payloadRaw, CreatedAt: now}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: []byte(event.Payload), PreviousValues: []byte(nil), CreatedAt: now.Format(time.RFC3339Nano), WorkspaceID: current.Workspace.ID}); err != nil {
			return err
		}
		realtimePayload = enrichRealtimePayload(payloadRaw, aggregateJSONValue(next, aggregateID), eventType)
		if s.coldWrite != nil {
			installed := current
			installed.UserSettings = next.UserSettings
			if err := s.prepareColdFullWrite(ctx, tx, workspace, installed); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.dropMetadataCache(ctx, workspace)
		current.UserSettings = next.UserSettings
		s.installWrittenWorkspaceLocked(workspace, current, copyWrite)
		s.lastWorkspaceKey = workspace
		return nil
	}
	// Another server changed a record this write replaces in the same field:
	// rerun on the stored record.
	err := mutationAttempts(ctx, fullMutationAttempts, func(context.Context) error {
		if s.coordinator != nil {
			return s.coordinator.WithWorkspaceLock(ctx, workspace, apply)
		}
		return apply()
	}, s.refreshConflictedMetadata(ctx, workspace))
	if err != nil {
		if errors.Is(err, ErrNoMutation) {
			return nil
		}
		return err
	}
	s.publishMutation(ctx, workspace, event, realtimePayload)
	return nil
}
