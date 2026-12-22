package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Simulate a stopped migration without dropping live indexes or affecting
// another workspace on a shared integration database.
func TestSearchCandidateMigrationResume(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	repo := &SQLiteStore{db: &sqlDatabase{DB: db, dialect: "sqlite"}, dialect: "sqlite"}
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,name TEXT,applied_at TEXT)")
	exec("CREATE TABLE issue_search_documents(content TEXT,source_version BIGINT)")
	exec("INSERT INTO issue_search_documents(content) VALUES('existing')")
	// An incompatible old table stops the operation after the first table.
	exec("CREATE TABLE metadata_search_documents(content TEXT,source_generation INTEGER)")
	if err := repo.ensureSearchCandidateVersions(ctx); err == nil {
		t.Fatal("incompatible table certified")
	}
	if applied, err := repo.migrationApplied(ctx, searchCandidateSchemaVersion); err != nil || applied {
		t.Fatalf("partial migration recorded=%v err=%v", applied, err)
	}
	exec("ALTER TABLE metadata_search_documents DROP COLUMN source_generation")
	exec("INSERT INTO metadata_search_documents(content) VALUES('existing')")
	exec(`CREATE TRIGGER interrupt_search_migration BEFORE INSERT ON schema_migrations BEGIN SELECT RAISE(ABORT,'interrupted migration'); END`)
	if err := repo.ensureSearchCandidateVersions(ctx); err == nil || !strings.Contains(err.Error(), "interrupted migration") {
		t.Fatalf("checkpoint interruption err=%v", err)
	}
	exec("DROP TRIGGER interrupt_search_migration")
	for i := range 2 {
		if err := repo.ensureSearchCandidateVersions(ctx); err != nil {
			t.Fatal(err)
		}
		if ok, err := repo.migrationApplied(ctx, searchCandidateSchemaVersion); err != nil || !ok {
			t.Fatal("migration missing after resume", err)
		}
		for _, table := range []string{"issue_search_documents", "metadata_search_documents"} {
			var n int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE content='existing' AND source_version IS NULL AND source_generation IS NULL").Scan(&n); err != nil || n != 1 {
				t.Fatalf("attempt %d table %s sync rows=%d err=%v", i, table, n, err)
			}
		}
	}
}

// MySQL copies a table with a FULLTEXT index to add a column, and issue
// writes wait for the copy. Startup must leave existing tables alone; search
// keeps reading them, and only the offline backfill adds the columns.
func TestSearchCandidateUpgradeKeepsMySQLTables(t *testing.T) {
	config := preparationDatabase(t)
	f := openJournalScaleDatabase(t, config)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	for _, table := range searchCandidateTables {
		for _, column := range []string{"source_version", "source_generation"} {
			if _, err := f.db.ExecContext(ctx, "ALTER TABLE "+table+" DROP COLUMN "+column); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version=?", searchCandidateSchemaVersion); err != nil {
		t.Fatal(err)
	}
	f.db.searchStamps.Store(false)

	upgraded := openPreparationDatabase(t, config)
	defer upgraded.Close()
	mysql := f.dialect == "mysql"
	check := func(stamped bool) {
		t.Helper()
		applied, err := upgraded.migrationApplied(ctx, searchCandidateSchemaVersion)
		if err != nil || applied != stamped || upgraded.db.searchStamps.Load() != stamped {
			t.Fatalf("applied=%v stamps=%v want=%v err=%v", applied, upgraded.db.searchStamps.Load(), stamped, err)
		}
		for _, table := range searchCandidateTables {
			missing, err := upgraded.missingSearchColumns(ctx, table)
			if err != nil || (len(missing) == 0) != stamped {
				t.Fatalf("%s missing=%v want stamped=%v err=%v", table, missing, stamped, err)
			}
		}
	}
	search := func(title string) {
		t.Helper()
		found := 0
		if err := upgraded.SearchIssueCandidateTerms(ctx, IssueRecordQuery{Workspace: workspace, Archived: "all"}, []string{title}, nil, 10, func(domain.Issue) error {
			found++
			return nil
		}); err != nil || found != 1 {
			t.Fatalf("%s issue hits=%d err=%v", title, found, err)
		}
		projects, err := upgraded.metadataSearchHits(ctx, workspace, title, []string{"projects"}, 10)
		if err != nil || len(projects["projects"]) != 1 {
			t.Fatalf("%s project hits=%v err=%v", title, projects, err)
		}
	}
	check(!mysql)
	issues := issueSearchProjectionIssues(f.data, 1)
	issues[0].Title = "Kestrel07"
	if err := upgraded.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	putSearchFixture(t, f, "projects", "upgrade-project", domain.Project{ID: "upgrade-project", Name: "Kestrel07"})
	search("Kestrel07")
	if err := upgraded.addSearchCandidateVersions(ctx); err != nil {
		t.Fatal(err)
	}
	check(true)
	search("Kestrel07")
}

func TestSearchCandidateStampRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	issues := issueSearchProjectionIssues(f.data, 1)
	issues[0].Title = "Kestrel01"
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	current := readSearchCopyFixture(t, f, "issues", issues[0].ID)
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := writeSearchIndexRepair(ctx, tx, workspace, "UPDATE issue_search_documents SET content=?,source_version=?,source_generation=? WHERE workspace_key=? AND issue_id=?", "alternate", current.version, current.generation, workspace, issues[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_search_documents WHERE workspace_key=? AND issue_id=? AND content=? AND source_version IS NULL AND source_generation IS NULL", workspace, issues[0].ID, current.text).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rollback sync count=%d err=%v", n, err)
	}
}

// Run the actual index predicates on both network databases, reporting
// aggregate work only. The unstamped case must skip the record lookup.
// Production-scale, end-to-end timing remains a separate load-rig check.
func TestSearchCandidateVersionPlans(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		t.Skip("requires EXPLAIN ANALYZE")
	}
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const term = "Kestrel01"
	const count = 48
	issues := issueSearchProjectionIssues(f.data, count)
	for i := range issues {
		issues[i].Title, issues[i].Description = term, ""
	}
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	for i := range count {
		id := fmt.Sprintf("d4-plan-%03d", i)
		putSearchFixture(t, f, "projects", id, domain.Project{ID: id, Name: term})
	}
	for _, field := range []string{"issues", "projects"} {
		statement, values := f.issueTextSelection(workspace, term)
		clause := searchCandidateCurrent(f.dialect, "s", "'issues'", "issue_id")
		if field == "projects" {
			var value string
			statement, value = f.metadataTermSelection(term)
			values = []any{workspace, field, value}
			clause = searchCandidateCurrent(f.dialect, "s", "s.field", "record_key")
		}
		base, ok := strings.CutSuffix(statement, " AND "+clause)
		if !ok {
			t.Fatal("missing source stamp predicate")
		}
		for _, stage := range []string{"original", "synchronous", "versioned"} {
			query := statement
			if stage == "original" {
				query = base
			}
			if stage == "versioned" {
				for i := range count {
					id := issues[i].ID
					if field == "projects" {
						id = fmt.Sprintf("d4-plan-%03d", i)
					}
					readSearchCopyFixture(t, f, field, id).install(t, f, field, id)
				}
			}
			query += " LIMIT 8"
			rows, err := f.db.QueryContext(ctx, query, values...)
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for rows.Next() {
				var key string
				if err := rows.Scan(&key); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				keys = append(keys, key)
			}
			rows.Close()
			if err := rows.Err(); err != nil || len(keys) != 8 {
				t.Fatalf("%s %s hits=%d err=%v", field, stage, len(keys), err)
			}
			loops := searchCandidatePlanLoops(t, f, query, values)
			t.Logf("%s %s candidates=%d cap=%d version_lookups=%d", field, stage, count, len(keys), loops)
			if stage == "versioned" {
				if loops < 8 || loops > count {
					t.Errorf("unexpected version work: %d", loops)
				}
			} else if loops != 0 {
				t.Errorf("synchronous search consulted record versions %d times", loops)
			}
		}
	}
}

func searchCandidatePlanLoops(t *testing.T, f scaleFixture, query string, args []any) int {
	t.Helper()
	var raw string
	if f.dialect == "mysql" {
		if err := f.db.QueryRowContext(t.Context(), "EXPLAIN ANALYZE "+query, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		loops := 0
		for _, line := range strings.Split(raw, "\n") {
			if !strings.Contains(line, " on sv ") || strings.Contains(line, "never executed") {
				continue
			}
			n := regexp.MustCompile(`loops=([0-9]+)`).FindStringSubmatch(line)
			if len(n) != 2 {
				t.Fatal("missing loop count in MySQL source lookup")
			}
			visits, err := strconv.Atoi(n[1])
			if err != nil {
				t.Fatal(err)
			}
			if visits > 0 && strings.Contains(line, "scan on sv ") {
				t.Error("source lookup scanned record versions")
			}
			loops += visits
		}
		return loops
	}
	if err := f.db.QueryRowContext(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	type node struct {
		Alias string
		Type  string `json:"Node Type"`
		Loops int    `json:"Actual Loops"`
		Plans []node
	}
	var plans []struct{ Plan node }
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
		t.Fatal("invalid PostgreSQL plan", err)
	}
	var walk func(node) int
	walk = func(n node) int {
		loops := 0
		if n.Alias == "sv" {
			loops = n.Loops
			if loops > 0 && !slices.Contains([]string{"Index Scan", "Index Only Scan", "Bitmap Heap Scan"}, n.Type) {
				t.Errorf("unexpected version plan: %s", n.Type)
			}
		}
		for _, child := range n.Plans {
			loops += walk(child)
		}
		return loops
	}
	return walk(plans[0].Plan)
}
