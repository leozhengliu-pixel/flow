package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"

	"flow/api/internal/domain"
)

// eventReceivers returns the named collections as of a commit no older than
// the event being routed. A writer admitted from SQL can commit on a server
// whose installed copy still lacks a receiver another server added, or keeps
// one it removed or disabled. Such a copy is not reloaded or waited for: the
// collections are read from SQL, and every other field of the result is empty.
func (s *SQLiteStore) eventReceivers(ctx context.Context, installed *InstalledMetadataRead, names ...string) (*metadataLogicalSource, error) {
	source, err := installed.retainSource(ctx, installed.workspace)
	if err != nil {
		return nil, err
	}
	if installed.pinned {
		return source, nil
	}
	current, err := s.readEventReceivers(ctx, source, installed.workspace, names)
	if err != nil {
		if ctx.Err() != nil {
			source.Release()
			return nil, ctx.Err()
		}
		// Dropping the event would lose every receiver, not only a new one.
		slog.WarnContext(ctx, "event receivers read from the installed copy", "workspace", installed.workspace, "error", err)
		return source, nil
	}
	if current == nil {
		return source, nil
	}
	source.Release()
	return current, nil
}

// readEventReceivers returns nil when source is exact.
func (s *SQLiteStore) readEventReceivers(ctx context.Context, source *metadataLogicalSource, workspace string, names []string) (*metadataLogicalSource, error) {
	stamp, current, err := s.installedCopyCurrent(ctx, source, workspace)
	if err != nil || current {
		return nil, err
	}
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return nil, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// These collections need no workspace-wide catalog audit.
	ctx = context.WithValue(ctx, authorizationSnapshotKey{}, authorizationSnapshotScope{})
	attempt := &smallRecordAttempt{store: s, tx: tx, workspace: workspace, base: stamp}
	return attempt.readReceiverSource(ctx, names...)
}

// installedCopyCurrent also reports true for a workspace SQL does not hold.
func (s *SQLiteStore) installedCopyCurrent(ctx context.Context, source *metadataLogicalSource, workspace string) (copyStamp, bool, error) {
	if s.db == nil {
		return copyStamp{}, true, nil
	}
	stamp, err := readMetadataStamp(ctx, s.db, workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return stamp, true, nil // Not stored yet, or removed.
	}
	return stamp, err == nil && source.Stamp() == stamp && !source.behind.Load(), err
}

// loadCurrentUsers reads the wanted users by key when the installed copy is
// behind: the person who acted may have joined, or been renamed, on another
// server. A user SQL no longer holds is left to the installed copy, as is
// every user when SQL cannot be read: a missing name must not lose the event.
func (r *WebhookDeliveryRead) loadCurrentUsers(ctx context.Context, wanted, loaded map[string]bool) error {
	if r.workspace == "" {
		return nil
	}
	if err := r.readCurrentUsers(ctx, wanted, loaded); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.WarnContext(ctx, "webhook actor read from the installed copy", "workspace", r.workspace, "error", err)
	}
	return nil
}

func (r *WebhookDeliveryRead) readCurrentUsers(ctx context.Context, wanted, loaded map[string]bool) error {
	if _, current, err := r.store.installedCopyCurrent(ctx, r.source, r.workspace); err != nil || current {
		return err
	}
	for id, full := range wanted {
		var raw []byte
		err := r.store.db.QueryRowContext(ctx, `SELECT `+r.store.residentRecordBodyColumn()+` FROM workspace_metadata_records
			WHERE workspace_key=? AND field='users' AND `+r.store.metadataRecordKeyEquals("record_key", "?"), r.workspace, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := r.store.validateResidentRecordBody(raw); err != nil {
			return err
		}
		if err := r.reserve(ctx, uint64(len(raw))*8+4096); err != nil {
			return err
		}
		var user domain.User
		if err := json.Unmarshal(raw, &user); err != nil {
			return err
		}
		if user.ID != id {
			return ErrMetadataRecordQuery
		}
		if !full {
			user = domain.User{ID: user.ID, App: user.App, Name: user.Name, DisplayName: user.DisplayName, Email: user.Email, Username: user.Username}
		}
		loaded[id] = true
		r.Data.Users = append(r.Data.Users, user)
	}
	return nil
}
