package store

import (
	"context"
	"strings"
	"time"
)

const mysqlOAuthClientIndexVersion = 50
const mysqlOAuthClientIndexName = "metadata_oauth_client_idx"

func (s *SQLiteStore) ensureMySQLOAuthClientIndex(ctx context.Context) error {
	if s.dialect != "mysql" {
		return nil
	}
	applied, err := s.migrationApplied(ctx, mysqlOAuthClientIndexVersion)
	if err != nil || applied {
		return err
	}
	// Index a single literal clientId string on valid UTF-8. Keep ambiguous
	// encodings and malformed client IDs in the NULL range for Go to examine.
	const text = `CONVERT(data USING utf8mb4)`
	const folded = `CAST(LOWER(` + text + `) AS BINARY)`
	const client = `JSON_EXTRACT(` + text + `,'$.clientId')`
	_, err = s.db.ExecContext(ctx, `ALTER TABLE workspace_metadata_records ADD COLUMN oauth_client_digest BINARY(32)
		GENERATED ALWAYS AS (CASE WHEN field='oauthApplications' THEN
			CASE WHEN CAST(`+text+` AS BINARY)=data AND JSON_VALID(`+text+`) AND LOCATE(X'5C75',data)=0
				AND LENGTH(`+folded+`)-LENGTH(REPLACE(`+folded+`,'"clientid"',''))=10
			THEN CASE WHEN JSON_TYPE(`+client+`)='STRING' THEN UNHEX(SHA2(JSON_UNQUOTE(`+client+`),256)) END END
		END) VIRTUAL INVISIBLE`)
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
		return err
	}
	if err := s.applyMigrationStatements(ctx, []string{`CREATE INDEX ` + mysqlOAuthClientIndexName + ` ON workspace_metadata_records(field,oauth_client_digest,workspace_key)`}); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)`, mysqlOAuthClientIndexVersion, "live OAuth client lookup index", formatStoredTime(time.Now()))
	return err
}
