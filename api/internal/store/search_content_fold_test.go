package store

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// searchFoldTexts mix case, letters whose lowercase is special (Turkish
// dotted/dotless i, German sharp s, Greek final sigma, title-case digraphs,
// Kelvin and Angstrom signs, ligatures) and the LIKE wildcard and escape
// characters.
var searchFoldTexts = []string{
	"İstanbul Office", "ISTANBUL HARBOUR", "ılık dotless ı and I", "Straße Plan", "STRASSE MAP", "ẞ capital sharp",
	"ΣΊΣΥΦΟΣ ROCK", "σίσυφος stone", "ΟΔΟΣ end", "Ünïcödé MiXeD", "100% Done", "under_score Item", `back\slash Path`,
	"bang!Mark", "quote'Single", "日本語テキスト", "ǅungla titlecase", "Kelvin sign", "Ångstrom sign", "ﬁle ligature",
}

var searchFoldTerms = []string{
	"İstanbul", "istanbul", "ISTANBUL", "i̇stanbul", "ı", "I", "i", "straße", "STRASSE", "ss", "ß", "ẞ", "σίσυφος", "ΣΊΣΥΦΟΣ",
	"ς", "σ", "Σ", "ος", "ΟΣ", "ünïcödé", "MIXED", "100%", "%", "_", "under_", "e_s", `\`, `back\s`, "!", "bang!", "'", "日本",
	"ǆ", "ǅ", "Ǆ", "k", "K", "K", "å", "Å", "fi", "ﬁ", "zz-no-match",
}

// searchFoldFixture is a scratch PostgreSQL database with one workspace whose
// issues, projects and documents hold searchFoldTexts.
type searchFoldFixture struct {
	config    DatabaseConfig
	repo      *SQLiteStore
	workspace string
	issues    []string
}

func newSearchFoldFixture(t *testing.T) *searchFoldFixture {
	t.Helper()
	config := preparationDatabase(t)
	if config.Driver != "postgres" {
		t.Skip("PostgreSQL stores folded search copies; set FLOW_TEST_DATABASE_DRIVER=postgres")
	}
	repo := openPreparationDatabase(t, config)
	f := &searchFoldFixture{config: config, repo: repo, workspace: "search-fold"}
	t.Cleanup(func() { _ = f.repo.Close() })
	ctx := t.Context()
	data, err := repo.CreateWorkspace(ctx, "Search fold", f.workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 16, 1, 2, 3, 0, time.UTC)
	var issues []domain.Issue
	for i, text := range searchFoldTexts {
		id := fmt.Sprintf("fold-issue-%02d", i)
		f.issues = append(f.issues, id)
		issues = append(issues, domain.Issue{
			ID: id, Identifier: fmt.Sprintf("FLD-%d", 100+i), Number: 100 + i, Version: 1, Title: text, Description: "Body of " + text,
			Team: data.Teams[0], State: domain.WorkflowState{ID: "state_backlog", Name: "Backlog", Type: "backlog"}, Creator: data.Viewer,
			CreatedAt: at, UpdatedAt: at.Add(time.Duration(i) * time.Second),
		})
		insertSearchMetadata(t, repo, f.workspace, "projects", fmt.Sprintf("fold-project-%02d", i), domain.Project{
			ID: fmt.Sprintf("fold-project-%02d", i), Name: text, Summary: strings.ToUpper(text), Status: domain.ProjectStatus{Type: "started"}, CreatedAt: at, UpdatedAt: at,
		})
		insertSearchMetadata(t, repo, f.workspace, "documents", fmt.Sprintf("fold-document-%02d", i), domain.Document{
			ID: fmt.Sprintf("fold-document-%02d", i), Title: text, Content: "Notes: " + text, CreatedAt: at, UpdatedAt: at,
		})
	}
	if err := repo.ImportIssues(ctx, f.workspace, issues); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *searchFoldFixture) reopen(t *testing.T) {
	t.Helper()
	if err := f.repo.Close(); err != nil {
		t.Fatal(err)
	}
	f.repo = openPreparationDatabase(t, f.config)
}

// searchStoredForm is text as the search copies store it: lowercase on
// PostgreSQL (lowered by the database, as its fold trigger does).
func searchStoredForm(t testing.TB, repo *SQLiteStore, text string) string {
	t.Helper()
	if repo.dialect != "postgres" {
		return text
	}
	var folded string
	if err := repo.db.QueryRowContext(t.Context(), `SELECT lower(?)`, text).Scan(&folded); err != nil {
		t.Fatal(err)
	}
	return folded
}

func searchFoldValue(term string) string {
	return "%" + escapeIssueLike(strings.ToLower(term)) + "%"
}

func searchFoldKeys(t *testing.T, repo *SQLiteStore, query string, args ...any) []string {
	t.Helper()
	rows, err := repo.db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	keys := []string{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(keys)
	return keys
}

// sourceMatches is the old search: ILIKE over the text the copies were built
// from, before folding.
func (f *searchFoldFixture) sourceMatches(t *testing.T, field, term string) []string {
	t.Helper()
	if field == "issues" {
		return searchFoldKeys(t, f.repo, `SELECT id FROM issue_records WHERE workspace_key=? AND (`+f.repo.issueSearchSource()+`) ILIKE ? ESCAPE '!'`, f.workspace, searchFoldValue(term))
	}
	return searchFoldKeys(t, f.repo, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND (`+f.repo.metadataSearchSource("data")+`) ILIKE ? ESCAPE '!'`, f.workspace, field, searchFoldValue(term))
}

// searchMatches runs the search's own selections.
func (f *searchFoldFixture) searchMatches(t *testing.T, field, term string) []string {
	t.Helper()
	if field == "issues" {
		selection, values := f.repo.issueTextSelection(f.workspace, term)
		return searchFoldKeys(t, f.repo, selection, values...)
	}
	hits, err := f.repo.metadataSearchHits(t.Context(), f.workspace, term, []string{field}, 4096)
	if err != nil {
		t.Fatal(err)
	}
	keys := append([]string{}, hits[field]...)
	sort.Strings(keys)
	return keys
}

// storedILIKE is the query of a release that matched with ILIKE, run over the
// current copies (a replica of that release during a rolling upgrade).
func (f *searchFoldFixture) storedILIKE(t *testing.T, field, term string) []string {
	t.Helper()
	if field == "issues" {
		return searchFoldKeys(t, f.repo, `SELECT issue_id FROM issue_search_documents WHERE workspace_key=? AND content ILIKE ? ESCAPE '!'`, f.workspace, searchFoldValue(term))
	}
	return searchFoldKeys(t, f.repo, `SELECT record_key FROM metadata_search_documents WHERE workspace_key=? AND field=? AND content ILIKE ? ESCAPE '!'`, f.workspace, field, searchFoldValue(term))
}

// checkSearches compares every term's matches with ILIKE over the source text
// and returns how many terms matched something.
func (f *searchFoldFixture) checkSearches(t *testing.T, stage string) int {
	t.Helper()
	matched := 0
	for _, field := range []string{"issues", "projects", "documents"} {
		for _, term := range searchFoldTerms {
			want := f.sourceMatches(t, field, term)
			if got := f.searchMatches(t, field, term); !slices.Equal(got, want) {
				t.Errorf("%s: %s %q: search found %v, ILIKE over the source text %v", stage, field, term, got, want)
			}
			if got := f.storedILIKE(t, field, term); !slices.Equal(got, want) {
				t.Errorf("%s: %s %q: ILIKE over the copies found %v, over the source text %v", stage, field, term, got, want)
			}
			if len(want) > 0 {
				matched++
			}
		}
	}
	return matched
}

func (f *searchFoldFixture) mixedCopies(t *testing.T) (issues, metadata int) {
	t.Helper()
	if err := f.repo.db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM issue_search_documents WHERE content<>lower(content)),
		(SELECT COUNT(*) FROM metadata_search_documents WHERE content<>lower(content))`).Scan(&issues, &metadata); err != nil {
		t.Fatal(err)
	}
	return issues, metadata
}

func (f *searchFoldFixture) copyVersions(t *testing.T) map[string]string {
	t.Helper()
	versions := map[string]string{}
	for _, query := range []string{
		`SELECT 'issue:'||issue_id||':'||xmin::text FROM issue_search_documents WHERE workspace_key=?`,
		`SELECT field||':'||record_key||':'||xmin::text FROM metadata_search_documents WHERE workspace_key=?`,
	} {
		for _, row := range searchFoldKeys(t, f.repo, query, f.workspace) {
			index := strings.LastIndexByte(row, ':')
			versions[row[:index]] = row[index+1:]
		}
	}
	return versions
}

// restoreUnfoldedCopies puts the workspace's copies back in the form a
// release before the fold wrote them: the source text in its own case, no
// fold setting, and metadata rules of another release.
func (f *searchFoldFixture) restoreUnfoldedCopies(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	for _, statement := range []string{
		`ALTER TABLE issue_search_documents DISABLE TRIGGER issue_search_content_fold`,
		`ALTER TABLE metadata_search_documents DISABLE TRIGGER metadata_search_content_fold`,
		`UPDATE issue_search_documents SET content=(SELECT ` + f.repo.issueSearchSource() + ` FROM issue_records WHERE issue_records.workspace_key=issue_search_documents.workspace_key AND issue_records.id=issue_search_documents.issue_id) WHERE workspace_key='` + f.workspace + `'`,
		`UPDATE metadata_search_documents SET content=(SELECT ` + f.repo.metadataSearchSource("m.data") + ` FROM workspace_metadata_records m WHERE m.workspace_key=metadata_search_documents.workspace_key AND m.field=metadata_search_documents.field AND m.record_key=metadata_search_documents.record_key) WHERE workspace_key='` + f.workspace + `'`,
		`ALTER TABLE issue_search_documents ENABLE TRIGGER issue_search_content_fold`,
		`ALTER TABLE metadata_search_documents ENABLE TRIGGER metadata_search_content_fold`,
		`DELETE FROM search_index_settings WHERE name='` + searchContentFoldSetting + `'`,
		`UPDATE metadata_search_index_rules SET rules='previous-release'`,
	} {
		if _, err := f.repo.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if issues, metadata := f.mixedCopies(t); issues == 0 || metadata == 0 {
		t.Fatalf("unfolded fixture has %d issue and %d metadata copies in mixed case", issues, metadata)
	}
}

// PostgreSQL defines ILIKE as LIKE over lower() of both sides, so matching
// the lowercase copies with LIKE lower(?) finds exactly what ILIKE over the
// original text found, for special-case letters and LIKE metacharacters too.
func TestPostgresSearchFoldMatchesILIKE(t *testing.T) {
	f := newSearchFoldFixture(t)
	if issues, metadata := f.mixedCopies(t); issues != 0 || metadata != 0 {
		t.Fatalf("%d issue and %d metadata copies are not lowercase", issues, metadata)
	}
	if match := f.repo.postgresSearchMatch(); !strings.Contains(match, "LIKE lower(?)") || strings.Contains(match, "ILIKE") {
		t.Fatalf("PostgreSQL search match = %q", match)
	}
	if matched := f.checkSearches(t, "folded"); matched < 60 {
		t.Fatalf("only %d term/field pairs matched anything; the differential is too weak", matched)
	}
}

// Every writer stores the lowercase form: the record trigger, the Go writers
// (issues, metadata point writes, bulk metadata inserts) and plain SQL. An
// unchanged issue copy is not rewritten.
func TestPostgresSearchFoldWritersStoreLowercase(t *testing.T) {
	f := newSearchFoldFixture(t)
	ctx := t.Context()
	tx, err := f.repo.db.BeginTx(ctx, f.repo.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := syncMetadataSearchContent(ctx, tx, f.workspace, "projects", "fold-project-00", "Go Writer ÄÖÜ ΣΑΣ"); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,?,?,?)`, f.workspace, "documents", "plain-sql", "Plain SQL WRITER"); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE issue_search_documents SET content=? WHERE workspace_key=? AND issue_id=?`, "Direct UPDATE Text", f.workspace, f.issues[0]); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := f.repo.db.QueryRowContext(ctx, `SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key='fold-project-00'`, f.workspace).Scan(&stored); err != nil || stored != "go writer äöü σας" {
		t.Fatalf("Go writer stored %q (%v)", stored, err)
	}
	if issues, metadata := f.mixedCopies(t); issues != 0 || metadata != 0 {
		t.Fatalf("%d issue and %d metadata copies are not lowercase", issues, metadata)
	}
	// The issue writer compares in SQL: rewriting the same issues changes no
	// copy, a changed title rewrites only its own.
	loaded := make([]domain.Issue, 0, len(f.issues))
	for _, id := range f.issues[1:] {
		var raw []byte
		var issue domain.Issue
		if err := f.repo.db.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, f.workspace, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &issue); err != nil {
			t.Fatal(err)
		}
		loaded = append(loaded, issue)
	}
	before := f.copyVersions(t)
	loaded[3].Title = "RENAMED Ωmega"
	tx, err = f.repo.db.BeginTx(ctx, f.repo.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := writeIssueSearchIndex(ctx, tx, f.workspace, loaded); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after := f.copyVersions(t)
	for key, version := range before {
		if changed := after[key] != version; changed != (key == "issue:"+loaded[3].ID) {
			t.Errorf("copy %s rewritten=%v", key, changed)
		}
	}
	if got := f.searchMatches(t, "issues", "ωMEGA"); !slices.Equal(got, []string{loaded[3].ID}) {
		t.Fatalf("renamed issue search = %v", got)
	}
}

// An existing PostgreSQL workspace with copies in their original case is
// rebuilt once: searches match before (an older release's ILIKE), during
// (this release falls back to ILIKE while it rebuilds) and after, and a later
// start rewrites nothing.
func TestPostgresSearchFoldReindexesExistingCopies(t *testing.T) {
	f := newSearchFoldFixture(t)
	ctx := t.Context()
	f.restoreUnfoldedCopies(t)
	for _, field := range []string{"issues", "projects", "documents"} {
		for _, term := range searchFoldTerms {
			if got, want := f.storedILIKE(t, field, term), f.sourceMatches(t, field, term); !slices.Equal(got, want) {
				t.Errorf("before: %s %q: ILIKE over the copies %v, over the source %v", field, term, got, want)
			}
		}
	}

	// During: the stages of one start, observed between them.
	if err := f.repo.applySearchIndexCap(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.repo.searchFoldPending.Load() || !strings.Contains(f.repo.postgresSearchMatch(), "ILIKE") {
		t.Fatal("the rebuild did not switch matching to ILIKE")
	}
	f.checkSearches(t, "queued")
	if err := f.repo.migrateIssueSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if issues, metadata := f.mixedCopies(t); issues != 0 || metadata == 0 {
		t.Fatalf("after the issue rebuild: %d issue and %d metadata copies in mixed case", issues, metadata)
	}
	f.checkSearches(t, "issues rebuilt")
	if err := f.repo.migrateMetadataSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if f.repo.searchFoldPending.Load() {
		t.Fatal("matching stayed on ILIKE after the rebuild")
	}
	if issues, metadata := f.mixedCopies(t); issues != 0 || metadata != 0 {
		t.Fatalf("after the rebuild: %d issue and %d metadata copies in mixed case", issues, metadata)
	}
	f.checkSearches(t, "rebuilt")

	// A start that stopped right after queueing the rebuild resumes it.
	f.restoreUnfoldedCopies(t)
	if err := f.repo.prepareSearchContentFold(ctx); err != nil {
		t.Fatal(err)
	}
	f.reopen(t)
	if f.repo.searchFoldPending.Load() {
		t.Fatal("matching stayed on ILIKE after startup")
	}
	if issues, metadata := f.mixedCopies(t); issues != 0 || metadata != 0 {
		t.Fatalf("after the resumed rebuild: %d issue and %d metadata copies in mixed case", issues, metadata)
	}
	f.checkSearches(t, "resumed")

	// A full start from the previous release's copies, then one more start
	// that must not rewrite any copy.
	f.restoreUnfoldedCopies(t)
	f.reopen(t)
	if issues, metadata := f.mixedCopies(t); issues != 0 || metadata != 0 {
		t.Fatalf("after startup: %d issue and %d metadata copies in mixed case", issues, metadata)
	}
	f.checkSearches(t, "restarted")
	before := f.copyVersions(t)
	f.reopen(t)
	if after := f.copyVersions(t); !maps.Equal(before, after) {
		t.Fatal("a start after the rebuild rewrote search copies")
	}
}

// searchFoldWriterInventory lists every statement outside tests that writes
// search copy text, by file and function, with why PostgreSQL stores it in
// lowercase. A new writer fails the inventory until it is reviewed against
// search_content_fold.go.
var searchFoldWriterInventory = map[string]string{
	"internal/store/document_budget_fixture.go:seedDocumentBudgetSQLiteProjects":      "SQLite test fixture; on PostgreSQL the fold trigger would lower it",
	"internal/store/initiative_project_links.go:writeInitiativeProjectLinkSearch":     "binds Go text; the PostgreSQL fold trigger lowers it (UPDATE/INSERT SELECT branch is MySQL)",
	"internal/store/issue_search_index.go:migrateIssueSearchIndexBounded":             "SQL expression folded by foldSearchContent (and the trigger)",
	"internal/store/issue_search_index.go:writeIssueSearchIndex":                      "PostgreSQL goes to writeFoldedIssueSearchRows; syncIssueIndexRows serves SQLite and MySQL",
	"internal/store/metadata_sql_stage_accounting.go:metadataSQLStageLegacySearchSQL": "binds Go text; the PostgreSQL fold trigger lowers it",
	"internal/store/metadata_sql_stage_accounting.go:statementQuery":                  "staged Go text; the PostgreSQL fold trigger lowers it",
	"internal/store/search_content_fold.go:writeFoldedIssueSearchRows":                "binds lower(?) and compares with lower() in SQL",
	"internal/store/search_index_cap.go:applySearchIndexCap":                          "cuts copies in place on SQLite and MySQL only; PostgreSQL rebuilds from the issues",
	"internal/store/search_journal_apply.go:writeSearchDelta":                         "bound canonical issue and metadata text use foldSearchContent and the PostgreSQL trigger",
	"internal/store/search_metadata_index.go:installSearchTriggers":                   "record triggers use metadataSearchContent, folded on PostgreSQL",
	"internal/store/search_metadata_index.go:repairShortMySQLSearchDocuments":         "MySQL only",
	"internal/store/search_metadata_index.go:writeMetadataSearchPage":                 "metadataSearchContent, folded on PostgreSQL; the UPDATE branch is MySQL",
}

var searchCopyWrite = regexp.MustCompile(`(?i)\b(INSERT\s+(IGNORE\s+)?INTO|UPDATE)\s+(issue|metadata)_search_documents\b`)

// TestPostgresSearchFoldWriterInventory is the static guard: every search
// copy writer is reviewed, the fold triggers are installed with both tables,
// and the SQL content expressions and the PostgreSQL issue writer apply the
// lowercase rule.
func TestPostgresSearchFoldWriterInventory(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]bool{}
	calls := map[string]map[string][]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "node_modules" || name == "testdata" || strings.HasPrefix(name, ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		relative := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			key := relative + ":" + function.Name.Name
			ast.Inspect(function.Body, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.BasicLit:
					if node.Kind == token.STRING && searchCopyWrite.MatchString(node.Value) {
						found[key] = true
					}
				case *ast.CallExpr:
					name := ""
					switch callee := node.Fun.(type) {
					case *ast.Ident:
						name = callee.Name
					case *ast.SelectorExpr:
						name = callee.Sel.Name
					}
					var literals []string
					for _, argument := range node.Args {
						if literal, ok := argument.(*ast.BasicLit); ok && literal.Kind == token.STRING {
							literals = append(literals, strings.Trim(literal.Value, "`\""))
						}
					}
					if calls[key] == nil {
						calls[key] = map[string][]string{}
					}
					calls[key][name] = append(calls[key][name], literals...)
					lower := strings.ToLower(name)
					for _, literal := range literals {
						if (literal == "issue_search_documents" || literal == "metadata_search_documents") &&
							(strings.Contains(lower, "sync") || strings.Contains(lower, "write") || strings.Contains(lower, "upsert") || strings.Contains(lower, "insert")) {
							found[key] = true
						}
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key := range found {
		if _, ok := searchFoldWriterInventory[key]; !ok {
			t.Errorf("%s writes search copy text: review the PostgreSQL lowercase rule (search_content_fold.go) and add it to searchFoldWriterInventory", key)
		}
	}
	for key := range searchFoldWriterInventory {
		if !found[key] {
			t.Errorf("%s no longer writes search copy text: remove it from searchFoldWriterInventory", key)
		}
	}
	called := func(key, callee string, literal ...string) {
		t.Helper()
		arguments, ok := calls[key][callee]
		if !ok {
			t.Errorf("%s does not call %s", key, callee)
			return
		}
		for _, want := range literal {
			if !slices.Contains(arguments, want) {
				t.Errorf("%s calls %s without %q", key, callee, want)
			}
		}
	}
	called("internal/store/issue_search_index.go:ensureIssueSearchIndex", "searchContentFoldStatements", "issue_search_documents")
	called("internal/store/search_metadata_index.go:ensureMetadataSearchIndex", "installSearchTriggers")
	called("internal/store/search_metadata_index.go:installSearchTriggers", "searchContentFoldStatements", "metadata_search_documents")
	called("internal/store/search_metadata_index.go:metadataSearchContent", "foldSearchContent")
	called("internal/store/issue_search_index.go:migrateIssueSearchIndexBounded", "foldSearchContent")
	called("internal/store/issue_search_index.go:writeIssueSearchIndex", "writeFoldedIssueSearchRows")
	called("internal/store/issue_search_index.go:issueTextSelection", "postgresSearchMatch")
	called("internal/store/search_metadata.go:metadataTermMatch", "postgresSearchMatch")
	if !slices.Equal(searchContentFoldTables, []string{"issue_search_documents", "metadata_search_documents"}) {
		t.Fatalf("fold tables = %v", searchContentFoldTables)
	}
}
