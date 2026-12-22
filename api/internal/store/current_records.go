package store

import "context"

// withCurrentRecords gives read a source that holds fields as SQL has them
// now, wherever they are stored: in rows or, for a collection whose entries
// cannot each have a row, in the workspace's root document. The installed
// copy serves only if it has the exact version of SQL. A missing workspace
// returns sql.ErrNoRows.
func (s *SQLiteStore) withCurrentRecords(ctx context.Context, workspace string, fields []string, read func(*ResourceRead) error) error {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stamp, _, err := s.accessStampAndEpochFrom(ctx, tx, workspace)
	if err != nil {
		return err
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return err
	}
	if err := owner.recoverDirectorySource(ctx, tx, workspace, stamp, append([]string{"workspace"}, fields...), false); err != nil {
		return err
	}
	return read(owner)
}
