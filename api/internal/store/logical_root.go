package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
)

func duplicateTeamIDError(workspace string, teams []json.RawMessage) error {
	seen := make(map[string]json.RawMessage)
	id, count, detail := "", 1, "byte-for-byte identical copies"
	for _, raw := range teams {
		var team struct{ ID string }
		if json.Unmarshal(raw, &team) != nil || team.ID == "" {
			continue
		}
		if first, ok := seen[team.ID]; !ok {
			seen[team.ID] = raw
		} else if id == "" || id == team.ID {
			id = team.ID
			count++
			if !bytes.Equal(first, raw) {
				detail = "stored entries differ"
			}
		}
	}
	if id == "" {
		return nil
	}
	return fmt.Errorf(`%w: workspace %q: unsplit field "teams": duplicate team ID %q occurs %d times (%s). See docs/bounded-metadata-activation.md#duplicate-team-ids`, ErrBoundedMetadataCoverage, workspace, id, count, detail)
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
		size  int64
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
		if name == "teams" && first == '[' && value.size > 2 {
			var teams []json.RawMessage
			if err := json.NewDecoder(io.NewSectionReader(read.rootSource(), value.offset, value.size)).Decode(&teams); err != nil {
				return err
			}
			if err := duplicateTeamIDError(workspace, teams); err != nil {
				slog.Error("Workspace reload refused", "error", err)
				return err
			}
		}
		fields[name] = fieldHeader{first, value.size}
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
