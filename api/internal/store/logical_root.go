package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

var errDuplicateTeamID = fmt.Errorf("%w: unsplit field %q: duplicate team ID", ErrBoundedMetadataCoverage, "teams")

// Inspect only the IDs in the refused array. A team can have a large body,
// and neither a record key nor a name can disambiguate its references.
func (s *SQLiteStore) checkInlineTeamIDs(ctx context.Context, read *MetadataCollectionRead, teams metadataCollectionRange) error {
	work := metadataLogicalRecovery{store: s, ctx: ctx}
	defer work.releaseWork()
	seen := map[string]bool{}
	cost := 0
	return read.scanner(teams).array(func(item metadataCollectionRange) error {
		input := read.scanner(item)
		if first, err := input.peek(); err != nil || first != '{' {
			return err
		}
		var id string
		err := input.object(func(key, value metadataCollectionRange) error {
			name, err := read.shortString(key)
			if err != nil || !strings.EqualFold(name, "id") {
				return err
			}
			id, err = read.shortString(value)
			return err
		}, 0)
		if err != nil || id == "" {
			return err
		}
		if seen[id] {
			return errDuplicateTeamID
		}
		cost += len(id) + 128
		if _, _, err := work.holdWork(cost); err != nil {
			return err
		}
		seen[id] = true
		return nil
	}, 0)
}

func validateMetadataLogicalRootIdentity(ctx context.Context, source *metadataLogicalSource) error {
	matched := false
	err := source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		if name != "workspace" {
			return nil
		}
		id, err := metadataAggregateChild(ctx, metadataAggregateStoredNode{node}, "ID")
		if err != nil {
			return err
		}
		matched, err = metadataAggregateStringsEqual(ctx, id,
			metadataAggregateNativeNode{reflect.ValueOf(source.Stamp().workspaceID)})
		return err
	})
	if err != nil {
		return err
	}
	if !matched {
		return ErrMetadataRecordQuery
	}
	return nil
}

// validateMetadataLogicalRootRead preserves resident root certification without
// materializing unrelated inline records. Policy extraction belongs to the
// normalized logical source and its separate policy/work admission.
func (s *SQLiteStore) validateMetadataLogicalRootRead(ctx context.Context, tx *sqlTx, workspace string, read *MetadataCollectionRead) error {
	if read == nil || read.closed {
		return ErrMetadataRecordQuery
	}
	if read.rootSize > int64(s.maxStateBytes) {
		return fmt.Errorf("workspace state exceeds %d bytes", s.maxStateBytes)
	}
	type fieldHeader struct {
		first byte
		metadataCollectionRange
	}
	fields := map[string]fieldHeader{}
	var manifest metadataCollectionRange
	scanner := read.scanner(metadataCollectionRange{size: read.rootSize})
	if err := scanner.spaces(); err != nil {
		return err
	}
	err := scanner.object(func(key, value metadataCollectionRange) error {
		name, err := read.shortString(key)
		if err != nil {
			return err
		}
		if name == metadataCollectionsKey {
			manifest = value
			return nil
		}
		if _, known := metadataResidencyFields()[name]; !known {
			return fmt.Errorf("%w: unknown field %q", ErrBoundedMetadataCoverage, name)
		}
		input := read.scanner(value)
		if err := input.spaces(); err != nil {
			return err
		}
		first, err := input.peek()
		fields[name] = fieldHeader{first, value}
		return err
	}, 0)
	if err != nil {
		return err
	}
	if err := scanner.end(); err != nil {
		return err
	}
	if manifest.size == 0 {
		return fmt.Errorf("%w: split metadata backfill is required", ErrBoundedMetadataCoverage)
	}
	shapes := map[string]string{}
	input := read.scanner(manifest)
	if err := input.spaces(); err != nil {
		return err
	}
	if first, err := input.peek(); err != nil {
		return err
	} else if first != 'n' {
		if err := input.object(func(key, value metadataCollectionRange) error {
			name, err := read.shortString(key)
			if err != nil {
				return err
			}
			mode, known := metadataResidencyFields()[name]
			if !known {
				return fmt.Errorf("%w: unknown collection %q", ErrBoundedMetadataCoverage, name)
			}
			if mode == "core" {
				return fmt.Errorf("%w: core field %q must remain inline", ErrBoundedMetadataCoverage, name)
			}
			if value.size > 4096 {
				return ErrMetadataRecordQuery
			}
			raw := make([]byte, int(value.size))
			if _, err := read.rootSource().ReadAt(raw, value.offset); err != nil {
				return err
			}
			var shape string
			if err := json.Unmarshal(raw, &shape); err != nil {
				return err
			}
			shapes[name] = shape
			return nil
		}, 0); err != nil {
			return err
		}
	}
	for _, shape := range shapes {
		if shape != "array" && shape != "map" && shape != "updates" {
			return ErrMetadataRecordQuery
		}
	}
	if teams := fields["teams"]; shapes["teams"] == "" && teams.first == '[' && teams.size > 2 {
		if err := s.checkInlineTeamIDs(ctx, read, teams.metadataCollectionRange); err != nil {
			return err
		}
	}
	for name, value := range fields {
		mode := metadataResidencyFields()[name]
		if shapes[name] == "" && value.size > 2 && (value.first == '[' || value.first == '{') && mode != "core" && mode != "records" {
			return fmt.Errorf("%w: unsplit field %q", ErrBoundedMetadataCoverage, name)
		}
	}
	if _, scoped := ctx.Value(authorizationSnapshotKey{}).(authorizationSnapshotScope); scoped {
		// A request recovers only named collections in a journal-checked
		// snapshot. The canonical/catalog audit belongs to resident backfill.
		return nil
	}
	clause, values := recoveryRecordFields(shapes)
	table := "workspace_metadata_records"
	if tx.dialect == "mysql" {
		table += " FORCE INDEX (workspace_metadata_order_idx)"
	}
	var unknown string
	err = tx.QueryRowContext(ctx, `SELECT field FROM `+table+` WHERE workspace_key=? AND NOT (`+clause+`) LIMIT 1`,
		append([]any{workspace}, values...)...).Scan(&unknown)
	if err == nil {
		return fmt.Errorf("%w: canonical field %q is outside the collection manifest", ErrBoundedMetadataCoverage, unknown)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if s.metadataResidency.requireCoverage {
		return s.validateResidentCoverage(ctx, tx, workspace)
	}
	return nil
}
