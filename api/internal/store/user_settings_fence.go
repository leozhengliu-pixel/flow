package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// ErrSettingsSelection asks the handler to restore installed authorization
// before running the callback again after a rolled-back attempt.
var ErrSettingsSelection = errors.New("personal settings require the installed selection")

func (a *smallRecordAttempt) lockAdmittedSession(ctx context.Context, auth *WriteAuthority, token string) error {
	expiry, err := lockEditorSessionExpiry(ctx, a.tx, token, auth.actor)
	if errors.Is(err, ErrAuthExpired) {
		return errors.Join(ErrAuthForbidden, err)
	}
	if err != nil {
		return err
	}
	a.tx.familyDeadline = auth.deadline
	if expiry.Before(auth.deadline) || auth.deadline.IsZero() {
		a.tx.familyDeadline = expiry
	}
	return nil
}

func (s *SQLiteStore) writeAdmittedSettings(ctx context.Context, workspace, id string, payload any, mutate func(*domain.Bootstrap) error) error {
	auth := writeAuthorityFrom(ctx)
	actor, ok := actorFromContext(ctx)
	session, _ := ctx.Value(projectResourceSessionKey{}).(projectResourceSession)
	if !ok || actor.ID != id || auth == nil || auth.actor != id || auth.workspace != workspace || session.token == "" {
		return ErrAuthForbidden
	}
	if !s.SmallRecordWritesEnabled() || s.coordinator == nil || !strings.HasPrefix(id, "usr_") || !validMetadataKey(RecordKey{"userSettings", id}) {
		return ErrSettingsSelection
	}
	called := false
	err := s.smallRecordWrite(ctx, workspace, false, func(ctx context.Context, a *smallRecordAttempt) error {
		called = false
		if a.base.workspaceID != auth.workspaceID || a.source.Stamp().workspaceID != auth.workspaceID {
			return ErrResourceAccessChanged
		}
		generation, _, _ := strings.Cut(auth.epoch, ":")
		if err := a.lockJournalMode(ctx, generation); err != nil {
			return err
		}
		var active int
		err := a.tx.QueryRowContext(ctx, "SELECT active FROM auth_users WHERE id=? AND deleted_at IS NULL"+a.shareLock, id).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) || err == nil && active != 1 {
			return ErrAuthForbidden
		}
		if err != nil {
			return err
		}
		if err := a.lockAdmittedSession(ctx, auth, session.token); err != nil {
			return err
		}
		var data domain.Bootstrap
		if err := a.loadActorRole(ctx, &data, actor); err != nil {
			return err
		}
		user, err := a.lockPersonalSettings(ctx, id, &data)
		if err != nil {
			return err
		}
		prior := data.UserSettings[id]
		called = true
		callbackErr := mutate(&data)
		if callbackErr != nil && !errors.Is(callbackErr, ErrNoMutation) {
			return callbackErr
		}
		value, exists := data.UserSettings[id]
		if !exists || len(data.UserSettings) != 1 || value.UserID != id || prior.Username != value.Username {
			return ErrMetadataRecordQuery
		}
		key := metadataRecordKey{"userSettings", id}
		raw, err := encodeOwnedMetadataValue(ctx, a.owner, value)
		if err != nil {
			return err
		}
		if callbackErr == nil && !reflect.DeepEqual(prior, value) {
			if err := writeOwnedMetadataRecordRow(ctx, s, a.tx, workspace, key, metadataRecord{data: raw}, nil); err != nil {
				return err
			}
		}
		if err := s.lockWriteAuthority(ctx, a.tx, auth, authzEpochShared); err != nil {
			if errors.Is(err, ErrAuthForbidden) && auth.CheckDeadline() != nil {
				return errors.Join(err, ErrAuthExpired)
			}
			return err
		}
		if callbackErr != nil {
			return callbackErr
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		event := domain.DomainEvent{ID: idgen.New("evt_"), Type: "user_settings.updated", AggregateID: id, Payload: body, CreatedAt: time.Now().UTC()}
		if err := a.insertEvent(ctx, event, nil); err != nil {
			return err
		}
		realtime := enrichRealtimePayload(body, realtimeJSONValue(user), event.Type)
		candidate, err := metadataLogicalPatchRecords(ctx, a.source, []metadataLogicalRecordPatch{{key: key, raw: raw}})
		if err != nil {
			return err
		}
		a.recordFenced = true
		a.selectWorkspace = true
		if err := a.commit(ctx, candidate); err != nil {
			if errors.Is(err, ErrAuthForbidden) && !time.Now().Before(a.tx.familyDeadline) {
				return errors.Join(err, ErrAuthExpired)
			}
			return err
		}
		s.publishMutation(ctx, workspace, event, realtime)
		return nil
	})
	// Journal coverage is checked before the session row. After rollback,
	// distinguish a session that ended during the save from a temporary refusal.
	if !MayHaveCommitted(err) && errors.Is(err, ErrRecordJournalCoverage) {
		valid, checkErr := s.SessionValid(ctx, session.token, id)
		if auth.CheckDeadline() != nil || checkErr == nil && !valid {
			return errors.Join(ErrAuthForbidden, ErrAuthExpired)
		}
		return errors.Join(ErrDatabaseWriteBusy, err, checkErr)
	}
	if called && !MayHaveCommitted(err) && errors.Is(err, ErrSettingsSelection) {
		return ErrResourceAccessChanged
	}
	return err
}

// Only a stored point and its matching directory entry have this shape.
// The directory entry is the realtime entity, even when the local copy lags.
func (a *smallRecordAttempt) lockPersonalSettings(ctx context.Context, id string, data *domain.Bootstrap) (domain.User, error) {
	var user domain.User
	if err := a.owner.reserve(ctx, 8<<20); err != nil {
		return user, err
	}
	fields := []string{""}
	if a.tx.dialect == "mysql" {
		// The field index uses the database collation. Lock each field in
		// the same byte order as lockRecordRows.
		fields = []string{"userSettings", "users"}
	}
	for _, field := range fields {
		if err := a.readPersonalSettingsRows(ctx, id, field, data, &user); err != nil {
			return user, err
		}
	}
	if user.Deleted {
		return user, ErrAuthForbidden
	}
	if data.UserSettings == nil || user.ID != id {
		return user, ErrSettingsSelection
	}
	return user, nil
}

func (a *smallRecordAttempt) readPersonalSettingsRows(ctx context.Context, id, field string, data *domain.Bootstrap, user *domain.User) error {
	table, order := metadataFieldsLockOrder(a.tx.dialect)
	length := a.owner.byteLength("data")
	shape := a.store.jsonText("data", metadataCollectionsKey+".userSettings")
	predicate := "field IN ('userSettings','users')"
	args := []any{MetadataRecordPageMaxBytes, a.workspace}
	if field != "" {
		predicate = "field=?"
		args = append(args, field)
	}
	rows, err := a.tx.QueryContext(ctx, `SELECT field,record_key,CASE WHEN `+length+`<=? THEN data END FROM `+table+` WHERE workspace_key=? AND `+predicate+` AND record_key=? AND (SELECT `+shape+` FROM workspace_states WHERE workspace_key=?)='map' ORDER BY `+order+a.lock, append(args, id, a.workspace)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var field, key string
		var raw []byte
		if err := rows.Scan(&field, &key, &raw); err != nil {
			return err
		}
		if raw == nil || key != id {
			return ErrSettingsSelection
		}
		switch field {
		case "userSettings":
			var v domain.UserSettings
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			if v.UserID != id {
				return ErrSettingsSelection
			}
			data.UserSettings = map[string]domain.UserSettings{id: v}
		case "users":
			if err := json.Unmarshal(raw, user); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}
