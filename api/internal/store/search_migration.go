package store

import (
	"context"
	"database/sql"
)

func (s *SQLiteStore) searchMigrationByteLength(column string) string {
	if s.dialect == "sqlite" {
		return "LENGTH(CAST(" + column + " AS BLOB))"
	}
	return "OCTET_LENGTH(" + column + ")"
}

func (s *SQLiteStore) searchMigrationCheckpoint(ctx context.Context, workspace, field string) (string, int, func(), error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return "", 0, nil, err
	}
	defer tx.Rollback()
	var size int64
	var complete int
	if err := tx.QueryRowContext(ctx, `SELECT `+s.searchMigrationByteLength("last_record_key")+`,completed FROM metadata_search_migration_checkpoints WHERE workspace_key=? AND field=?`, workspace, field).Scan(&size, &complete); err != nil {
		return "", 0, nil, err
	}
	if size < 0 || size > (int64(metadataWorkBytes())-(64<<10))/3 {
		return "", 0, nil, ErrMetadataWorkBudget
	}
	readCtx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(size)*3+64<<10)
	if err != nil {
		return "", 0, nil, err
	}
	var last string
	if err := tx.QueryRowContext(readCtx, `SELECT last_record_key FROM metadata_search_migration_checkpoints WHERE workspace_key=? AND field=?`, workspace, field).Scan(&last); err != nil {
		release()
		return "", 0, nil, err
	}
	return last, complete, release, nil
}

func (s *SQLiteStore) searchMigrationKeyPage(ctx context.Context, workspace, field, last string) ([]string, func(), error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	page := ` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key>? ORDER BY record_key LIMIT 128`
	args := []any{workspace, field, last}
	var count, bytes int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(key_bytes),0) FROM (SELECT `+s.searchMigrationByteLength("record_key")+` key_bytes`+page+`) sw17_search_keys`, args...).Scan(&count, &bytes); err != nil {
		return nil, nil, err
	}
	if count < 0 || count > 128 || bytes < 0 || bytes > int64(metadataWorkBytes())/4 {
		return nil, nil, ErrMetadataWorkBudget
	}
	cost := bytes*4 + count*128 + 64<<10
	if cost > int64(metadataWorkBytes()) {
		return nil, nil, ErrMetadataWorkBudget
	}
	readCtx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(cost))
	if err != nil {
		return nil, nil, err
	}
	rows, err := tx.QueryContext(readCtx, `SELECT record_key`+page, args...)
	if err != nil {
		release()
		return nil, nil, err
	}
	keys := make([]string, 0, int(count))
	var actualBytes int64
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			release()
			return nil, nil, err
		}
		actualBytes += int64(len(key))
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(keys) != int(count) || actualBytes != bytes {
		release()
		if err == nil {
			err = ErrConcurrentWrite
		}
		return nil, nil, err
	}
	return keys, release, nil
}

func (s *SQLiteStore) migrateMetadataSearchIndexBounded(ctx context.Context) error {
	ctx, release, err := s.admitMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	for workspace := range s.workspaces {
		if skip, err := s.skipSearchRepair(ctx, workspace); err != nil {
			return err
		} else if skip {
			continue
		}
		for _, kind := range searchMetadataKinds {
			if err := s.migrateSearchFieldBounded(ctx, workspace, kind.field); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SQLiteStore) migrateSearchFieldBounded(ctx context.Context, workspace, field string) error {
	last, complete, releaseCheckpoint, err := s.searchMigrationCheckpoint(ctx, workspace, field)
	if err != nil {
		if err != sql.ErrNoRows {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO metadata_search_migration_checkpoints(workspace_key,field,last_record_key,completed) VALUES(?,?,?,0)`, workspace, field, ""); err != nil {
			return err
		}
		last, releaseCheckpoint = "", func() {}
	}
	defer func() { releaseCheckpoint() }()
	if current, err := s.metadataSearchFieldCurrent(ctx, workspace, field, complete); err != nil {
		return err
	} else if current {
		return nil
	}
	if complete != 0 {
		if _, err := s.db.ExecContext(ctx, `UPDATE metadata_search_migration_checkpoints SET last_record_key='',completed=0 WHERE workspace_key=? AND field=?`, workspace, field); err != nil {
			return err
		}
		releaseCheckpoint()
		last, releaseCheckpoint = "", func() {}
	}
	for {
		keys, releasePage, err := s.searchMigrationKeyPage(ctx, workspace, field, last)
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			releasePage()
			break
		}
		err = func() error {
			defer releasePage()
			next := keys[len(keys)-1]
			// The new cursor survives the page through the next header query;
			// charge it separately before publishing any index changes.
			_, releaseNext, err := s.tryAdmitAdditionalMetadataWork(ctx, len(next)*3+64<<10)
			if err != nil {
				return err
			}
			installed := false
			defer func() {
				if !installed {
					releaseNext()
				}
			}()
			if err := s.writeMetadataSearchPage(ctx, workspace, field, keys); err != nil {
				return err
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE metadata_search_migration_checkpoints SET last_record_key=?,completed=0 WHERE workspace_key=? AND field=?`, next, workspace, field); err != nil {
				return err
			}
			releaseCheckpoint()
			last, releaseCheckpoint = next, releaseNext
			installed = true
			return nil
		}()
		if err != nil {
			return err
		}
	}
	if err := s.pruneMetadataSearchDocuments(ctx, workspace, field); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE metadata_search_migration_checkpoints SET completed=1 WHERE workspace_key=? AND field=?`, workspace, field); err != nil {
		return err
	}
	if err := s.recordMetadataSearchRules(ctx, workspace, field); err != nil {
		return err
	}
	insert := `INSERT INTO metadata_search_migrations(workspace_key,field) VALUES(?,?) ON CONFLICT DO NOTHING`
	if s.dialect == "mysql" {
		insert = `INSERT IGNORE INTO metadata_search_migrations(workspace_key,field) VALUES(?,?)`
	}
	_, err = s.db.ExecContext(ctx, insert, workspace, field)
	return err
}
