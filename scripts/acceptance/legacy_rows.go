//go:build loadtest

package store

import (
	"context"
	"fmt"
	"reflect"
)

// Compiled into the pinned release's scratch checkout only. Reuse that
// release's record writer without reopening a growing legacy workspace on
// every batch. Journal and catalog coverage are installed by the upgrade.
func (s *SQLiteStore) AppendAcceptanceRows(ctx context.Context, workspace, name string, items any) error {
	field, ok := metadataFieldByName(name)
	if !ok || s.BoundedMetadataEnabled() {
		return fmt.Errorf("invalid legacy acceptance collection %q", name)
	}
	values := reflect.ValueOf(items)
	for start := 0; start < values.Len(); start += 64 {
		if err := func() error {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := s.seedSyntheticRecords(ctx, tx, workspace, field, values.Slice(start, min(start+64, values.Len())), " FOR UPDATE", false); err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return fmt.Errorf("legacy %s batch %d: %w", name, start, err)
		}
	}
	return nil
}
