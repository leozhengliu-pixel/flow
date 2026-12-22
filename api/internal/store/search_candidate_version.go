package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const searchCandidateSchemaVersion = 56

// The search tables are created after the base schema migrations. The columns
// are nullable: only an offline journal backfill stamps a document, and until
// then synchronous writers maintain every copy. MySQL cannot add a column to a
// table with a FULLTEXT index without copying it and blocking its writers, so
// an existing MySQL deployment keeps its tables until that backfill runs.
func (s *SQLiteStore) ensureSearchCandidateVersions(ctx context.Context) error {
	applied, err := s.migrationApplied(ctx, searchCandidateSchemaVersion)
	if err != nil {
		return err
	}
	if applied {
		s.db.searchStamps.Store(true)
		return nil
	}
	if s.dialect == "mysql" {
		for _, table := range searchCandidateTables {
			missing, err := s.missingSearchColumns(ctx, table)
			if err != nil || len(missing) != 0 {
				return err
			}
		}
	}
	return s.addSearchCandidateVersions(ctx)
}

var searchCandidateTables = []string{"issue_search_documents", "metadata_search_documents"}

// addSearchCandidateVersions can rebuild the search tables on MySQL. Startup
// calls it there only when no column is missing; the offline backfill calls it
// for any table.
func (s *SQLiteStore) addSearchCandidateVersions(ctx context.Context) error {
	if s.db.searchStamps.Load() {
		return nil
	}
	for _, table := range searchCandidateTables {
		missing, err := s.missingSearchColumns(ctx, table)
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			continue
		}
		// MySQL DDL commits independently. Combine both additions so an
		// existing FULLTEXT table needs at most one rebuild.
		if s.dialect != "sqlite" {
			missing = []string{strings.Join(missing, ", ADD COLUMN ")}
		}
		for _, column := range missing {
			if _, err := s.db.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+column); err != nil {
				// Another replica can finish the migration during this statement.
				if left, checkErr := s.missingSearchColumns(ctx, table); checkErr != nil || len(left) > 0 {
					return err
				}
				break
			}
		}
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, searchCandidateSchemaVersion, "search candidate source versions", formatStoredTime(time.Now())); err != nil {
		return err
	}
	s.db.searchStamps.Store(true)
	return nil
}

func (s *SQLiteStore) missingSearchColumns(ctx context.Context, table string) ([]string, error) {
	columns, err := s.renameTableColumns(ctx, table)
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	for _, column := range columns {
		switch column.name {
		case "source_version":
			if column.kind != "bigint" {
				return nil, fmt.Errorf("%s has incompatible source_version type %s", table, column.kind)
			}
		case "source_generation":
			if !strings.HasPrefix(column.kind, "varchar") && column.kind != "character varying" {
				return nil, fmt.Errorf("%s has incompatible source_generation type %s", table, column.kind)
			}
		}
		present[column.name] = true
	}
	var missing []string
	if !present["source_version"] {
		missing = append(missing, "source_version BIGINT")
	}
	if !present["source_generation"] {
		missing = append(missing, "source_generation VARCHAR(64)")
	}
	return missing, nil
}

// Search content and its source stamp must come from the same canonical
// snapshot. NULL/NULL is reserved for synchronously maintained copies. The
// journal consumer must backfill them before synchronous maintenance stops.
// CASE keeps the common synchronous path out of the correlated key lookups.
// Versioned hits compare the physical key, including binary MySQL identity,
// before any result cap. A gap or a different generation invalidates a stamp.
// Without the stamp columns every copy is maintained synchronously.
func (s *SQLiteStore) searchCandidateCurrent(alias, field, key string) string {
	if !s.db.searchStamps.Load() {
		return "1=1"
	}
	return searchCandidateCurrent(s.dialect, alias, field, key)
}

func searchCandidateCurrent(dialect, alias, field, key string) string {
	identity := func(column string) string { return recordJournalIdentitySQL(dialect, column) }
	workspace := identity(alias + ".workspace_key")
	inline := ""
	if dialect == "sqlite" {
		inline = ` AND NOT EXISTS(SELECT 1 FROM record_journal_context c,json_each(c.keys) k WHERE c.id=1 AND json_extract(k.value,'$.workspace')=` + workspace + `)`
	}
	return `(CASE WHEN ` + alias + `.source_version IS NULL THEN ` + alias + `.source_generation IS NULL ELSE
 ` + alias + `.source_version>0 AND ` + identity(alias+".source_generation") + `=(SELECT ` + identity("sj.generation") + ` FROM record_journal_mode sj WHERE sj.id=1 AND sj.enabled=1 AND sj.capturing=1 AND sj.generation<>'')
 AND ` + alias + `.source_version=(SELECT sv.version FROM record_versions sv WHERE sv.workspace_key=` + workspace + ` AND sv.field=` + identity(field) + ` AND sv.record_key=` + identity(alias+"."+key) + ` AND sv.deleted=0)
 AND NOT EXISTS(SELECT 1 FROM record_journal_coverage sc WHERE sc.workspace_key=` + workspace + `)
 AND NOT EXISTS(SELECT 1 FROM record_journal_dirty sd WHERE sd.workspace_key=` + workspace + `)` + inline + `
 END)`
}
