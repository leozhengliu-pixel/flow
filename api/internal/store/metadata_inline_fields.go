package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// ErrMetadataFieldInline reports a record-row write to a field the stored
// root keeps inline (splitWorkspaceMetadata could not give every entry its
// own row: a shared, empty or over-long ID or key). Writing a row there
// would be invisible to the next load, and a missing row is no deletion, so
// the write is refused before it changes anything. Writers with the
// complete field persist it inline instead (writeInlineMetadataFields).
var ErrMetadataFieldInline = fmt.Errorf("%w: metadata field is stored inline", ErrBoundedMetadataCoverage)

type metadataRowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func inlineMetadataShape(field metadataField) string {
	if updateMetadataField(field.name) {
		return "updates"
	}
	if reflect.TypeFor[domain.Bootstrap]().Field(field.index).Type.Kind() == reflect.Slice {
		return "array"
	}
	return "map"
}

// metadataFieldStoredInline reports whether the stored root holds a non-null
// value for field without listing it as kept in rows of its kind (see
// metadataFieldRecordBacked). A missing or null field is not inline: record
// writers may give it its first row.
func metadataFieldStoredInline(ctx context.Context, q metadataRowQuerier, dialect, workspace, field string) (bool, error) {
	return metadataFieldStoredInlineLocked(ctx, q, dialect, workspace, field, "")
}

func metadataFieldStoredInlineLocked(ctx context.Context, q metadataRowQuerier, dialect, workspace, field, lock string) (bool, error) {
	meta, ok := metadataFieldByName(field)
	if !ok {
		return false, nil
	}
	want := inlineMetadataShape(meta)
	text := (&SQLiteStore{dialect: dialect}).jsonText
	var shape sql.NullString
	var present int
	var owner string
	err := q.QueryRowContext(ctx, `SELECT workspace_id,`+text("data", metadataCollectionsKey+"."+field)+`,CASE WHEN `+text("data", field)+` IS NULL THEN 0 ELSE 1 END FROM workspace_states WHERE workspace_key=?`+lock, workspace).Scan(&owner, &shape, &present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if deliveryWorkspaceChanged(ctx, owner) {
		return false, ErrResourceAccessChanged
	}
	return present == 1 && shape.String != want, nil
}

// Each field needs two columns. Keep the common team write (six fields)
// in one statement and bound the projection for wider scopes.
const inlineMetadataBatchSize = 8

// inlineMetadataFields returns the fields among names the stored root keeps
// inline, in names order. Each call checks the caller's current SQL view.
func (s *SQLiteStore) inlineMetadataFields(ctx context.Context, q metadataRowQuerier, workspace string, names ...string) ([]string, error) {
	if len(names) == 1 {
		stored, err := metadataFieldStoredInline(ctx, q, s.dialect, workspace, names[0])
		if err != nil || !stored {
			return nil, err
		}
		return []string{names[0]}, nil
	}

	var fields []metadataField
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		if field, ok := metadataFieldByName(name); ok {
			seen[name] = true
			fields = append(fields, field)
		}
	}
	var inline []string
	for batch := range slices.Chunk(fields, inlineMetadataBatchSize) {
		columns := make([]string, len(batch))
		shapes := make([]sql.NullString, len(batch))
		present := make([]int, len(batch))
		dest := make([]any, 0, 2*len(batch))
		for i, field := range batch {
			columns[i] = s.jsonText("data", metadataCollectionsKey+"."+field.name) +
				",CASE WHEN " + s.jsonText("data", field.name) + " IS NULL THEN 0 ELSE 1 END"
			dest = append(dest, &shapes[i], &present[i])
		}
		query := "SELECT " + strings.Join(columns, ",") + " FROM workspace_states WHERE workspace_key=?"
		if err := q.QueryRowContext(ctx, query, workspace).Scan(dest...); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		// Compare in Go even on databases with case-insensitive collations.
		for i, field := range batch {
			if present[i] == 1 && shapes[i].String != inlineMetadataShape(field) {
				inline = append(inline, field.name)
			}
		}
	}
	return inline, nil
}

// writeInlineMetadataFields persists the named fields of after exactly as the
// legacy delta writer persists a changed field: the whole field, kept
// inline unless its entries can now be split into rows. after must hold the
// complete fields and its workspace.
func (s *SQLiteStore) writeInlineMetadataFields(ctx context.Context, tx *sqlTx, workspace string, after domain.Bootstrap, fields []string) error {
	if len(fields) == 0 {
		return nil
	}
	var before, target domain.Bootstrap
	before.Workspace, target.Workspace = after.Workspace, after.Workspace
	source, destination := reflect.ValueOf(after), reflect.ValueOf(&target).Elem()
	for _, name := range fields {
		field, ok := metadataFieldByName(name)
		if !ok {
			return ErrMetadataRecordQuery
		}
		value := source.Field(field.index)
		destination.Field(field.index).Set(value)
		if (value.Kind() == reflect.Slice || value.Kind() == reflect.Map) && value.IsNil() {
			// A nil field still replaces the stored inline value.
			if value.Kind() == reflect.Map {
				reflect.ValueOf(&before).Elem().Field(field.index).Set(reflect.MakeMap(value.Type()))
			} else {
				reflect.ValueOf(&before).Elem().Field(field.index).Set(reflect.MakeSlice(value.Type(), 0, 0))
			}
		}
	}
	if _, err := s.writeWorkspaceMetadataDelta(ctx, tx, workspace, before, &target); err != nil {
		return err
	}
	tx.metadataWritten = true
	return nil
}
