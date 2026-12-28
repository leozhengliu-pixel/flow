package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func (s *SQLiteStore) pulseRecordEligible(ctx context.Context, batch *pulseScheduleSnapshot, candidates []PulseSummaryCandidate) bool {
	if s.coordinator == nil || !s.SmallRecordWritesEnabled() || !s.RecordJournalReady() {
		return false
	}
	if _, ok := actorFromContext(ctx); ok {
		return false
	}
	for _, c := range candidates {
		// Only scheduler notifications carry a verified feed. A trusted
		// cursor-only call has no prepared content or delivery decision.
		if batch == nil && c.Notification != nil || !validMetadataKey(RecordKey{"userSettings", c.UserID}) {
			return false
		}
	}
	return true
}

func (b *pulseScheduleSnapshot) checkAuthority(ctx context.Context, tx *sqlTx, id string) error {
	if b != nil && b.stamp.workspaceID != id {
		return ErrResourceAccessChanged
	}
	current, err := lockAuthzEpochRow(ctx, tx, id, authzEpochSharedNoWait)
	if err != nil {
		return deleteLockError(err)
	}
	if b != nil && current != b.epoch {
		return errPulseScheduleChanged
	}
	return nil
}

type pulseDispatchBatch func(*pulseSummaryWork, map[string]time.Time, string, map[string]string, map[string]domain.NotificationPreferences, map[string]bool) (domain.Bootstrap, error)

func (s *SQLiteStore) writePulseRecord(ctx context.Context, workspace string, batch *pulseScheduleSnapshot, candidates []PulseSummaryCandidate, dispatch pulseDispatchBatch) (bool, error) {
	s.mu.RLock()
	viewer := s.viewer
	s.mu.RUnlock()
	viewerRaw, err := json.Marshal(viewer)
	if err != nil {
		return true, err
	}
	called := false
	var event domain.DomainEvent
	err = s.smallRecordWrite(ctx, workspace, false, func(ctx context.Context, a *smallRecordAttempt) error {
		called = false
		event = domain.DomainEvent{}
		if a.base.workspaceID != a.source.Stamp().workspaceID || batch != nil && a.base.workspaceID != batch.stamp.workspaceID {
			return ErrResourceAccessChanged
		}
		if err := lockDocumentJournalMode(ctx, a.tx); err != nil {
			return err
		}
		w := &pulseSummaryWork{store: s, ctx: ctx}
		defer w.close()
		if err := w.reserve(uint64(len(candidates)) * (8 << 10)); err != nil {
			return err
		}
		// Workspace writers can reach the root last. Yield on contention
		// and let the scheduler join the workspace queue after rollback.
		if a.lock != "" {
			a.lock += " NOWAIT"
			a.shareLock += " NOWAIT"
		}
		inputs, err := w.lockPulseInputs(a, batch, candidates)
		if err != nil {
			return deleteLockError(err)
		}
		if err := batch.checkCursor(w, a.tx, inputs.cursor, true); err != nil {
			return err
		}
		if enabled, present := inputs.policy.FeatureFlags["pulse"]; present && !enabled {
			return ErrNoMutation
		}
		current := map[string]time.Time{}
		if json.Unmarshal(inputs.cursor, &current) != nil || current == nil {
			return ErrMetadataFieldInline
		}
		called = true
		var next domain.Bootstrap
		next, err = dispatch(w, current, inputs.policy.FeatureSettings.PulseWorkspaceSchedule, inputs.schedules, inputs.preferences, inputs.push)
		if err != nil {
			return err
		}
		written, err := writePulseSummaryRows(ctx, a.tx, workspace, next.Notifications, next.NotificationDeliveries)
		if err != nil {
			return err
		}
		raw, err := encodeOwnedMetadataValue(ctx, a.owner, current)
		if err != nil {
			return err
		}
		key := metadataRecordKey{"settings", "pulseDeliveryCursors"}
		if err := writeOwnedMetadataRecordRow(ctx, s, a.tx, workspace, key, metadataRecord{data: raw}, inputs.cursor); err != nil {
			return err
		}
		if err := batch.checkAuthority(ctx, a.tx, a.base.workspaceID); err != nil {
			return err
		}
		if err := writeAccountMetadata(ctx, a.tx, workspace, viewerRaw); err != nil {
			return err
		}
		if written {
			event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "pulse.summary_scheduled", Payload: json.RawMessage("null"), CreatedAt: time.Now().UTC()}
			if err := a.insertEvent(ctx, event, nil); err != nil {
				return err
			}
		}
		candidate, err := pulseSummaryForkCursor(ctx, a.source, current, true)
		if err != nil {
			return err
		}
		a.recordFenced = true
		a.selectWorkspace = true
		return a.commit(ctx, candidate)
	})
	exhausted := batch != nil && errors.Is(err, ErrDatabaseWriteBusy) && errors.Is(err, ErrConcurrentWrite)
	if !MayHaveCommitted(err) && (exhausted || !called && errors.Is(err, ErrMetadataFieldInline)) {
		return false, nil
	}
	if err == nil && event.ID != "" {
		s.publishMutation(ctx, workspace, event, enrichRealtimePayload(event.Payload, nil, event.Type))
	}
	return true, err
}

type pulseRecordInputs struct {
	cursor      []byte
	policy      domain.WorkspaceSettings
	schedules   map[string]string
	preferences map[string]domain.NotificationPreferences
	push        map[string]bool
}

// Read policy and cursor in primary key order. The root protects collection
// shape and new subscriptions. Existing point edits share the row locks.
func (w *pulseSummaryWork) lockPulseInputs(a *smallRecordAttempt, batch *pulseScheduleSnapshot, candidates []PulseSummaryCandidate) (pulseRecordInputs, error) {
	var in pulseRecordInputs
	ctx := w.ctx
	var raw []byte
	length := w.store.visibilityLength("data")
	err := a.tx.QueryRowContext(ctx, "SELECT CASE WHEN "+length+"<=? THEN data END FROM workspace_states WHERE workspace_key=? AND workspace_id=?"+a.shareLock, MetadataRecordPageMaxBytes, a.workspace, a.base.workspaceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrResourceAccessChanged
	}
	if err != nil {
		return in, err
	}
	if raw == nil {
		return in, ErrMetadataFieldInline
	}
	if err := w.reserve(uint64(len(raw)) * 16); err != nil {
		return in, err
	}
	_, shapes, err := residentMetadataRoot(raw)
	if err != nil {
		return in, err
	}
	if shapes["settings"] != "map" || shapes["workspaceSettings"] != "map" || shapes["userSettings"] != "map" {
		return in, ErrMetadataFieldInline
	}
	ids := make([]string, 0, len(candidates))
	var recipients []string
	wanted := map[string]bool{}
	for _, c := range candidates {
		ids = append(ids, c.UserID)
		if c.Notification != nil {
			recipients = append(recipients, c.UserID)
			wanted[c.UserID] = true
		}
	}
	if len(recipients) > 0 || batch != nil {
		var root map[string]json.RawMessage
		if err := json.Unmarshal(raw, &root); err != nil {
			return in, err
		}
		for _, field := range []string{"notificationPreferences", "pushSubscriptions", "teamSettings"} {
			if shapes[field] == "" && len(root[field]) > 2 && string(root[field]) != "null" {
				return in, ErrMetadataFieldInline
			}
		}
	}
	users, args := bindBootstrapRecordKeys("record_key", ids, a.tx.dialect == "sqlite")
	where := "(field='workspaceSettings' AND record_key IN ('featureFlags','featureSettings')) OR (field='userSettings' AND " + users + ")"
	checkTeams := false
	if batch != nil {
		if batch.read == nil || batch.read.Snapshot == nil {
			return in, ErrMetadataRecordQuery
		}
		for _, id := range ids {
			if batch.read.Snapshot.UserSettings[id].Timezone == "" {
				checkTeams = true
				where += " OR field='teamSettings'"
				break
			}
		}
	}
	table, order := metadataFieldsLockOrder(a.tx.dialect)
	// Keep endpoint material, profile details and other team policies in SQL.
	text := w.store.jsonText
	query := `SELECT field,record_key,
		CASE WHEN field IN ('settings','workspaceSettings','notificationPreferences') AND ` + length + `<=? THEN data END,
		CASE WHEN field='userSettings' THEN ` + text("data", "pulseSchedule") + `
			WHEN field='pushSubscriptions' THEN ` + text("data", "userId") + ` END,
		CASE WHEN field IN ('userSettings','teamSettings') THEN ` + text("data", "timezone") + `
			WHEN field='pushSubscriptions' THEN ` + text("data", "enabled") + ` END
		FROM ` + table + " WHERE workspace_key=? AND ("
	in.schedules = map[string]string{}
	in.preferences = map[string]domain.NotificationPreferences{}
	in.push = map[string]bool{}
	var flags, schedule bool
	userZones, teamZones := map[string]string{}, map[string]string{}
	read := func(predicate string, args []any, lock string) error {
		rows, err := a.tx.QueryContext(ctx, query+predicate+") ORDER BY "+order+lock, append([]any{MetadataRecordPageMaxBytes, a.workspace}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var field, id string
			var body []byte
			var first, second sql.NullString
			if err := rows.Scan(&field, &id, &body, &first, &second); err != nil {
				return err
			}
			switch field {
			case "pushSubscriptions":
				if wanted[first.String] && (second.String == "true" || second.String == "1") {
					in.push[first.String] = true
				}
				continue
			case "teamSettings":
				if err := w.reserve(uint64(len(id)+len(second.String))*2 + 256); err != nil {
					return err
				}
				teamZones[id] = second.String
				continue
			case "userSettings":
				in.schedules[id], userZones[id] = first.String, second.String
				continue
			}
			if body == nil {
				return ErrMetadataFieldInline
			}
			cost, err := metadataAggregatePayloadJSONWork(ctx, body)
			if err != nil {
				return err
			}
			if err := w.reserve(cost + uint64(len(body))*4 + 256); err != nil {
				return err
			}
			switch field {
			case "settings":
				if id != "pulseDeliveryCursors" || in.cursor != nil {
					return ErrMetadataFieldInline
				}
				in.cursor = body
			case "workspaceSettings":
				switch id {
				case "featureFlags":
					flags = true
					err = json.Unmarshal(body, &in.policy.FeatureFlags)
				case "featureSettings":
					schedule = true
					err = json.Unmarshal(body, &in.policy.FeatureSettings)
				}
			case "notificationPreferences":
				var pref domain.NotificationPreferences
				err = json.Unmarshal(body, &pref)
				for _, channel := range []*domain.NotificationChannelPreferences{&pref.Inbox, &pref.Desktop, &pref.Email, pref.Chat} {
					if channel != nil {
						for key := range channel.Categories {
							if key != "pulse" {
								delete(channel.Categories, key)
							}
						}
					}
				}
				pref.SoundEnabled, pref.DesktopPermission, pref.UpdatedAt = false, "", time.Time{}
				in.preferences[id] = pref
			}
			if err != nil {
				return err
			}
		}
		return rows.Err()
	}
	// Split at the only writable key. Each range is locked once, in
	// primary key order, with no shared-to-exclusive conversion.
	if len(recipients) > 0 {
		prefs, values := bindBootstrapRecordKeys("record_key", recipients, a.tx.dialect == "sqlite")
		push, pushArgs, err := w.store.pushRecipientPredicate(recipients)
		if err != nil {
			return in, err
		}
		if err := read("(field='notificationPreferences' AND "+prefs+") OR ("+push+")", append(values, pushArgs...), a.shareLock); err != nil {
			return in, err
		}
	}
	if err := read("field='settings' AND record_key='pulseDeliveryCursors'", nil, a.lock); err != nil {
		return in, err
	}
	if err := read(where, args, a.shareLock); err != nil {
		return in, err
	}
	if in.cursor == nil || !flags || !schedule {
		return in, ErrMetadataFieldInline
	}
	if batch != nil {
		snapshot := batch.read.Snapshot
		for _, id := range ids {
			if userZones[id] != snapshot.UserSettings[id].Timezone {
				return in, errPulseScheduleChanged
			}
		}
		if checkTeams {
			for id, old := range snapshot.TeamSettings {
				zone, stored := teamZones[id]
				if !stored {
					// Match the schedule default only for a missing team row.
					zone = "Etc/UTC"
				}
				if zone != old.Timezone {
					return in, errPulseScheduleChanged
				}
				delete(teamZones, id)
			}
			for _, zone := range teamZones {
				if zone != "" {
					return in, errPulseScheduleChanged
				}
			}
		}
	}
	return in, nil
}
