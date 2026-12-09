package store

import (
	"context"
	"reflect"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

type authorizationSnapshotKey struct{}

type authorizationSnapshotScope struct {
	projectUpdateParent *string
	projectHeaders      []domain.Project
}

func (tx *sqlTx) scanAuthorizationSnapshotRow(ctx context.Context, stage telemetry.Stage, query string, args []any, dest ...any) error {
	if _, scoped := ctx.Value(authorizationSnapshotKey{}).(authorizationSnapshotScope); scoped {
		return tx.database.scanAuthorizationRow(ctx, tx, stage, telemetry.SQL, query, args, dest...)
	}
	return tx.QueryRowContext(ctx, query, args...).Scan(dest...)
}

// An installed workspace has already passed resident backfill validation.
// Check the live journal markers in the request's snapshot before trusting
// canonical rows or a complete catalog collection.
func (s *SQLiteStore) checkAuthorizationJournal(ctx context.Context, reader metadataRowReader, workspace string) error {
	query, args := recordJournalCoverageSQL(reader, workspace)
	var gaps int
	if err := s.db.scanAuthorizationRow(ctx, reader, telemetry.AuthorizationJournal, telemetry.SQL, "SELECT "+query, args, &gaps); err != nil {
		return err
	}
	if gaps != 0 {
		return ErrRecordJournalCoverage
	}
	return nil
}

// Compatibility reads recover team policy when an old record's physical key
// differs from its team ID. The caller has checked the journal in tx.
func (r *ResourceRead) readAuthorizationTeamDirectory(ctx context.Context, tx *sqlTx, workspace string) (domain.Bootstrap, error) {
	s := r.store
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	defer release()
	parser = context.WithValue(parser, authorizationSnapshotKey{}, authorizationSnapshotScope{})
	source := &ResourceRead{store: s}
	defer source.Close()
	if err := source.readDirectorySource(parser, tx, workspace, []string{"workspace", "teams", "teamSettings"}, true, nil); err != nil {
		return domain.Bootstrap{}, err
	}
	var data domain.Bootstrap
	for _, field := range []string{"teams", "teamSettings"} {
		index, _, _ := metadataLogicalField(field)
		value, err := r.node(ctx, source.source.fields[index], true)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		reflect.ValueOf(&data).Elem().Field(index).Set(value)
	}
	return data, nil
}
