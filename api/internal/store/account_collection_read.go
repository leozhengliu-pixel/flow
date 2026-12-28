package store

import (
	"context"
	"errors"
	"reflect"
	"sync"

	"flow/api/internal/domain"
)

// DefaultUserSettings returns the configured defaults before a person joins a workspace.
func DefaultUserSettings(userID string) domain.UserSettings {
	return defaultUserSettings(userID)
}

// AccountCollectionRead owns the exact installed settings map value and,
// optionally, the user's passkeys. It is a trusted lookup, not authorization.
type AccountCollectionRead struct {
	Passkeys []domain.Passkey
	Settings domain.UserSettings
	source   *InstalledMetadataRead
	owner    *ResourceRead
	once     sync.Once
}

func (r *AccountCollectionRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Passkeys, r.Settings = nil, domain.UserSettings{}
			if r.source != nil {
				r.source.Close()
				r.source = nil
			}
			if r.owner != nil {
				r.owner.Close()
				r.owner = nil
			}
		})
	}
}

// BeginAccountCollectionRead preserves AccountCollections' physical/default
// workspace selection, exact user map key and passkey source order. The bool
// reports workspace existence, including when no user settings are present.
// Settings-only callers omit passkeys without inspecting credential bodies.
func (s *SQLiteStore) BeginAccountCollectionRead(ctx context.Context, workspace, userID string, includePasskeys bool) (_ *AccountCollectionRead, found bool, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, false, ErrBoundedMetadataCoverage
	}
	// The literal lookup has no context and observes the current registry,
	// independently of a request's earlier installed-source selection.
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	source, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		return nil, found, err
	}
	read := &AccountCollectionRead{source: source, owner: &ResourceRead{store: s}}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err = read.owner.reserve(ctx, 64<<10); err != nil {
		return nil, true, err
	}
	return read.selectAccount(ctx, source.source, userID, includePasskeys)
}

// BeginSavedSettingsRead uses the same defaults and upgrades as an installed
// generation. A missing point needs the directory to distinguish a default
// from an absent user. Stream large roots through the same snapshot reader.
func (s *SQLiteStore) BeginSavedSettingsRead(ctx context.Context, workspace, userID string) (*AccountCollectionRead, bool, error) {
	// An inferred workspace shares its policy snapshot with the settings
	// read. Only the caller ends that transaction and validates delivery.
	if issueRecordSQLSnapshot(ctx) {
		return s.BeginPinnedAccountRead(ctx, workspace, userID, false)
	}
	point, err := s.HydrateWorkspaceMetadata(ctx, workspace, MetadataRecordScope{Read: []RecordKey{{Kind: "userSettings", ID: userID}}})
	if _, ok := point.Data.UserSettings[userID]; err == nil && ok {
		normalizeStoredMetadata(&point.Data)
		return &AccountCollectionRead{Settings: point.Data.UserSettings[userID]}, true, nil
	}
	if err != nil && !errors.Is(err, ErrMetadataPageBudget) {
		return nil, false, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return nil, false, err
	}
	return s.savedSettingsFromSnapshot(ctx, tx, workspace, userID, stamp, false)
}

// BeginPinnedAccountRead selects only the signed-in viewer's account records.
func (s *SQLiteStore) BeginPinnedAccountRead(ctx context.Context, workspace, userID string, passkeys bool) (*AccountCollectionRead, bool, error) {
	binding, _, err := s.directorySnapshot(ctx, workspace, userID)
	if err != nil {
		return nil, false, err
	}
	return s.savedSettingsFromSnapshot(ctx, binding.reader, workspace, userID, binding.stamp, passkeys)
}

func (s *SQLiteStore) savedSettingsFromSnapshot(ctx context.Context, tx *sqlTx, workspace, userID string, stamp copyStamp, passkeys bool) (*AccountCollectionRead, bool, error) {
	read := &AccountCollectionRead{owner: &ResourceRead{store: s}}
	fields := []string{"workspace", "users", "userSettings"}
	if passkeys {
		fields = append(fields, "passkeys")
	}
	if err := read.owner.recoverSnapshotSource(ctx, tx, workspace, stamp, fields); err != nil {
		read.Close()
		return nil, false, err
	}
	return read.selectAccount(ctx, read.owner.source, userID, passkeys)
}

func (read *AccountCollectionRead) selectAccount(ctx context.Context, source *metadataLogicalSource, userID string, includePasskeys bool) (*AccountCollectionRead, bool, error) {
	err := source.VisitFields(ctx, func(name string, field metadataLogicalNode) error {
		switch name {
		case "passkeys":
			if !includePasskeys {
				return nil
			}
			return field.Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
				matched := false
				if err := item.Children(ctx, func(key reflect.Value, value metadataLogicalNode) error {
					if key.String() != "UserID" {
						return nil
					}
					var err error
					matched, err = value.StringEqual(ctx, userID)
					return err
				}); err != nil || !matched {
					return err
				}
				value, err := read.owner.node(ctx, item, false)
				if err == nil {
					read.Passkeys = append(read.Passkeys, value.Interface().(domain.Passkey))
				}
				return err
			})
		case "userSettings":
			err := field.MapEntries(ctx, func(key, item metadataLogicalNode) error {
				equal, err := key.StringEqual(ctx, userID)
				if err != nil || !equal {
					return err
				}
				value, err := read.owner.node(ctx, item, false)
				if err != nil {
					return err
				}
				read.Settings = value.Interface().(domain.UserSettings)
				return ErrMetadataIterationDone
			})
			if !errors.Is(err, ErrMetadataIterationDone) {
				return err
			}
		}
		return nil
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		read.Close()
		return nil, true, err
	}
	return read, true, nil
}
