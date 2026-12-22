package store

import (
	"cmp"
	"context"
	"slices"
	"strings"
)

func compareRecordKeys(a, b RecordKey) int {
	return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
}

// lockReferencedRecords holds the metadata rows a write is about to reference
// (states, projects, cycles, labels, teams and so on) FOR SHARE until the
// transaction ends, and returns the keys that have no live row, sorted. An
// entity's deletion takes the same row FOR UPDATE before it looks for
// references, so it either waits for this write and then sees its row, or
// has committed and the key is reported missing here.
//
// Call it before locking issue rows, record versions or the authorization
// epoch, once, with every reference of the transaction. A row the transaction
// also changes belongs in lockRecordRows with update set instead: raising a
// shared lock deadlocks two writers.
func lockReferencedRecords(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey) (missing []RecordKey, err error) {
	present, err := lockRecordRows(ctx, tx, workspace, keys, false)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if !present[key] {
			missing = append(missing, key)
		}
	}
	slices.SortFunc(missing, compareRecordKeys)
	return slices.Compact(missing), nil
}

// lockRecordRows locks the canonical metadata rows of keys in one global
// order, by field and then by the bytes of the record key, whatever the
// caller's order, the plan and the collation are. It reports the rows found.
func lockRecordRows(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey, update bool) (map[RecordKey]bool, error) {
	keys = slices.Clone(keys)
	slices.SortFunc(keys, compareRecordKeys)
	keys = slices.Compact(keys)
	present := make(map[RecordKey]bool, len(keys))
	for len(keys) != 0 {
		field, n := keys[0].Kind, 0
		for n < min(len(keys), recordFenceBatch) && keys[n].Kind == field {
			if !validMetadataKey(keys[n]) {
				return nil, ErrMetadataRecordQuery
			}
			n++
		}
		if err := lockFieldRows(ctx, tx, workspace, field, keys[:n], update, present); err != nil {
			return nil, err
		}
		keys = keys[n:]
	}
	return present, nil
}

func lockFieldRows(ctx context.Context, tx *sqlTx, workspace, field string, keys []RecordKey, update bool, present map[RecordKey]bool) error {
	table, order := "workspace_metadata_records", "record_key"
	switch tx.dialect {
	case "mysql":
		// Row locks follow the index scan. The primary key compares bytes.
		table += " FORCE INDEX (PRIMARY)"
	case "postgres":
		order += ` COLLATE "C"`
	}
	args := []any{workspace, field}
	for _, key := range keys {
		args = append(args, key.ID)
		if tx.dialect == "sqlite" {
			args = append(args, []byte(key.ID))
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT record_key FROM "+table+" WHERE workspace_key=? AND field=? AND record_key IN ("+
		strings.TrimSuffix(strings.Repeat("?,", len(args)-2), ",")+") ORDER BY "+order+fenceLock(tx, update), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		present[RecordKey{field, id}] = true
	}
	return rows.Err()
}
