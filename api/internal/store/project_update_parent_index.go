package store

import (
	"context"
	"crypto/sha256"
	"strings"
	"time"
)

const projectUpdateParentIndexVersion = 52
const projectUpdateParentIndex = "metadata_project_update_parent_idx"

func (s *SQLiteStore) ensureProjectUpdateParentIndex(ctx context.Context) error {
	applied, err := s.migrationApplied(ctx, projectUpdateParentIndexVersion)
	if err != nil || applied {
		return err
	}
	var statements []string
	switch s.dialect {
	case "mysql":
		const document = `CONVERT(data USING utf8mb4)`
		const parent = `JSON_EXTRACT(` + document + `,'$.parent')`
		_, err := s.db.ExecContext(ctx, `ALTER TABLE workspace_metadata_records ADD COLUMN project_update_parent_digest BINARY(32)
			GENERATED ALWAYS AS (CASE WHEN field='projectUpdates' AND JSON_VALID(`+document+`) THEN
			CASE WHEN JSON_TYPE(`+parent+`)='STRING' THEN UNHEX(SHA2(JSON_UNQUOTE(`+parent+`),256)) END END) VIRTUAL INVISIBLE`)
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return err
		}
		statements = []string{"CREATE INDEX " + projectUpdateParentIndex + " ON workspace_metadata_records(workspace_key,field,project_update_parent_digest)"}
	case "postgres":
		// Follow the comment-subscription index's decoder convention. The
		// fast and repair decoders agree for valid stored update records.
		statements = []string{
			`CREATE OR REPLACE FUNCTION flow_project_update_parent(body BYTEA) RETURNS TEXT IMMUTABLE LANGUAGE SQL
				SET search_path FROM CURRENT AS $$ SELECT flow_utf8(body)::json ->> 'parent' $$`,
			`CREATE INDEX IF NOT EXISTS ` + projectUpdateParentIndex + ` ON workspace_metadata_records(workspace_key,flow_project_update_parent(data)) WHERE field='projectUpdates'`,
		}
	case "sqlite":
		statements = []string{"CREATE INDEX IF NOT EXISTS " + projectUpdateParentIndex + " ON workspace_metadata_records(workspace_key," + sqliteProjectUpdateParent + ") WHERE field='projectUpdates'"}
	}
	if err := s.applyMigrationStatements(ctx, statements); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)`, projectUpdateParentIndexVersion, "project update parent lookup", formatStoredTime(time.Now()))
	return err
}

const sqliteProjectUpdateParent = `CASE WHEN json_valid(CAST(data AS TEXT)) THEN json_extract(CAST(data AS TEXT),'$.parent') END`

func (r *metadataLogicalRecovery) projectUpdateParentLookup(table, where string, args []any, parent string) (string, string, []any) {
	if r.manifest["projectUpdates"] == "map" {
		if r.store.dialect == "sqlite" {
			return table, where + " AND record_key IN (?,?)", append(args, parent, []byte(parent))
		}
		return table, where + " AND " + r.store.metadataRecordKeyEquals("record_key", "?"), append(args, parent)
	}
	switch r.store.dialect {
	case "mysql":
		digest := sha256.Sum256([]byte(parent))
		return table + " FORCE INDEX (" + projectUpdateParentIndex + ")", where + " AND project_update_parent_digest=?", append(args, digest[:])
	case "sqlite":
		return table, where + " AND field='projectUpdates' AND (" + sqliteProjectUpdateParent + ")=?", append(args, parent)
	default:
		return table, where + " AND field='projectUpdates' AND flow_project_update_parent(data)=?", append(args, parent)
	}
}
