package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) ensureIssueSearchIndex(ctx context.Context) error {
	textType := "TEXT"
	if s.dialect == "mysql" {
		textType = "MEDIUMTEXT"
	}
	statements := []string{`CREATE TABLE IF NOT EXISTS issue_search_documents(workspace_key VARCHAR(191) NOT NULL,issue_id VARCHAR(191) NOT NULL,content ` + textType + ` NOT NULL,PRIMARY KEY(workspace_key,issue_id))`,
		`CREATE TABLE IF NOT EXISTS issue_search_migrations(workspace_key VARCHAR(191) PRIMARY KEY,last_id VARCHAR(191) NOT NULL,complete INTEGER NOT NULL)`}
	switch s.dialect {
	case "sqlite":
		statements = append(statements,
			`CREATE VIRTUAL TABLE IF NOT EXISTS issue_search_fts USING fts5(content,content='issue_search_documents',content_rowid='rowid',tokenize='trigram')`,
			`CREATE TRIGGER IF NOT EXISTS issue_search_insert AFTER INSERT ON issue_search_documents BEGIN INSERT INTO issue_search_fts(rowid,content) VALUES(new.rowid,new.content); END`,
			`CREATE TRIGGER IF NOT EXISTS issue_search_delete AFTER DELETE ON issue_search_documents BEGIN INSERT INTO issue_search_fts(issue_search_fts,rowid,content) VALUES('delete',old.rowid,old.content); END`,
			`CREATE TRIGGER IF NOT EXISTS issue_search_update AFTER UPDATE ON issue_search_documents BEGIN INSERT INTO issue_search_fts(issue_search_fts,rowid,content) VALUES('delete',old.rowid,old.content); INSERT INTO issue_search_fts(rowid,content) VALUES(new.rowid,new.content); END`)
	case "postgres":
		statements = append(statements, `CREATE EXTENSION IF NOT EXISTS pg_trgm`, `CREATE INDEX IF NOT EXISTS issue_search_trigram ON issue_search_documents USING gin(content gin_trgm_ops)`)
		statements = append(statements, searchContentFoldStatements("issue_search_documents")...)
	}
	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil && !(s.dialect == "mysql" && isDuplicateIndex(err)) {
			return err
		}
	}
	if s.dialect == "mysql" {
		return s.ensureMySQLNgramIndex(ctx, "issue_search_documents", "issue_search_fulltext", false, fullTextIndexRebuilds("issue_search_documents", issueSearchStopwordsMigrationVersion, issueSearchRestoreMigrationVersion)...)
	}
	return nil
}

func writeIssueSearchIndex(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue) error {
	ids := []string{}
	rows := [][]string{}
	for _, issue := range issues {
		ids = append(ids, issue.ID)
		rows = append(rows, []string{issue.ID, capSearchText(issue.Identifier+"\n"+issue.Title+"\n"+issue.Description, tx.database.searchMaxChars)})
	}
	if tx.dialect == "postgres" {
		return writeFoldedIssueSearchRows(ctx, tx, workspace, rows)
	}
	return syncIssueIndexRows(ctx, tx, workspace, "issue_search_documents", []string{"issue_id", "content"}, 1, ids, rows)
}

func (s *SQLiteStore) migrateIssueSearchIndex(ctx context.Context) error {
	if s.BoundedMetadataEnabled() {
		return s.migrateIssueSearchIndexBounded(ctx)
	}
	for workspace := range s.workspaces {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO issue_search_migrations(workspace_key,last_id,complete) VALUES(?,'',0) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		for {
			var last string
			var done int
			if err := s.db.QueryRowContext(ctx, `SELECT last_id,complete FROM issue_search_migrations WHERE workspace_key=?`, workspace).Scan(&last, &done); err != nil {
				return err
			}
			if done != 0 {
				break
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			err = func() error {
				rows, err := tx.QueryContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id>? ORDER BY id LIMIT 64`, workspace, last)
				if err != nil {
					return err
				}
				batch := []domain.Issue{}
				for rows.Next() {
					var raw []byte
					var issue domain.Issue
					if err := rows.Scan(&raw); err != nil {
						rows.Close()
						return err
					}
					if err := json.Unmarshal(raw, &issue); err != nil {
						rows.Close()
						return err
					}
					batch = append(batch, issue)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return err
				}
				if err := writeIssueSearchIndex(ctx, tx, workspace, batch); err != nil {
					return err
				}
				if len(batch) > 0 {
					last = batch[len(batch)-1].ID
				}
				if len(batch) < 64 {
					done = 1
				}
				_, err = tx.ExecContext(ctx, `UPDATE issue_search_migrations SET last_id=?,complete=? WHERE workspace_key=?`, last, done, workspace)
				return err
			}()
			if err != nil {
				tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
	}
	return nil
}

// issueSearchSource is the SQL expression, over an issue_records row, of the
// text writeIssueSearchIndex indexes (identifier, title and description,
// capped), before folding to the stored form.
func (s *SQLiteStore) issueSearchSource() string {
	parts := []string{}
	for _, field := range []string{"identifier", "title", "description"} {
		parts = append(parts, "COALESCE("+s.jsonText("data", field)+",'')")
	}
	content := strings.Join(parts, " || '\n' || ")
	if s.dialect == "mysql" {
		// CHAR(10) alone is a binary string, which would make the result and
		// its LEFT() cap count bytes and split a UTF-8 character.
		content = "CONCAT_WS(CHAR(10 USING utf8mb4)," + strings.Join(parts, ",") + ")"
	}
	return s.searchCapExpression(content)
}

// Only ID headers cross the driver boundary. Canonical issue text, including
// uncapped legal bodies, is copied into its index inside the same SQL transaction.
func (s *SQLiteStore) migrateIssueSearchIndexBounded(ctx context.Context) error {
	ctx, release, err := s.admitMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	content := s.foldSearchContent(s.issueSearchSource())
	contentBytes := "OCTET_LENGTH(" + content + ")"
	if s.dialect == "sqlite" {
		contentBytes = "LENGTH(CAST(" + content + " AS BLOB))"
	}
	conflict := " ON CONFLICT(workspace_key,issue_id) DO UPDATE SET content=excluded.content WHERE issue_search_documents.content<>excluded.content"
	if s.dialect == "mysql" {
		conflict = " ON DUPLICATE KEY UPDATE content=IF(NOT (" + s.metadataRecordKeyEquals("content", "VALUES(content)") + "),VALUES(content),content)"
	}
	for _, workspace := range s.WorkspaceKeys() {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO issue_search_migrations(workspace_key,last_id,complete) VALUES(?,'',0) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		for {
			var last string
			var complete int
			if err := s.db.QueryRowContext(ctx, `SELECT last_id,complete FROM issue_search_migrations WHERE workspace_key=?`, workspace).Scan(&last, &complete); err != nil {
				return err
			}
			if complete != 0 {
				break
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			err = func() error {
				rows, err := tx.QueryContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND id>? ORDER BY id LIMIT 64`, workspace, last)
				if err != nil {
					return err
				}
				ids := []string{}
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err != nil {
						rows.Close()
						return err
					}
					ids = append(ids, id)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return err
				}
				if len(ids) > 0 {
					clause, values := bindList("id", ids)
					args := append([]any{workspace}, values...)
					var copied int64
					if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(`+contentBytes+`),0) FROM issue_records WHERE workspace_key=? AND `+clause+` AND NOT EXISTS (SELECT 1 FROM issue_search_documents idx WHERE idx.workspace_key=issue_records.workspace_key AND idx.issue_id=issue_records.id AND `+s.metadataRecordKeyEquals("idx.content", content)+`)`, args...).Scan(&copied); err != nil {
						return err
					}
					if tx.maxTransactionBytes > 0 && copied > int64(tx.maxTransactionBytes-tx.writtenBytes) {
						return fmt.Errorf("%w: maximum %d bytes; split the import into smaller batches", ErrTransactionWriteBudget, tx.maxTransactionBytes)
					}
					// INSERT SELECT has no text argument for ExecContext to charge.
					tx.writtenBytes += int(copied)
					if s.dialect == "mysql" {
						// A multi-row upsert that changes rows drops them from
						// the FULLTEXT index (mysqlFullTextIndexTables): update
						// the existing documents in place, then insert the rest.
						if _, err := tx.ExecContext(ctx, `UPDATE issue_search_documents idx JOIN issue_records ON issue_records.workspace_key=idx.workspace_key AND issue_records.id=idx.issue_id SET idx.content=`+content+` WHERE issue_records.workspace_key=? AND `+clause+` AND NOT (`+s.metadataRecordKeyEquals("idx.content", content)+`)`, args...); err != nil {
							return err
						}
						if _, err := tx.ExecContext(ctx, `INSERT INTO issue_search_documents(workspace_key,issue_id,content) SELECT workspace_key,id,`+content+` FROM issue_records WHERE workspace_key=? AND `+clause+` AND NOT EXISTS (SELECT 1 FROM issue_search_documents idx WHERE idx.workspace_key=issue_records.workspace_key AND idx.issue_id=issue_records.id)`, args...); err != nil {
							return err
						}
					} else if _, err := tx.ExecContext(ctx, `INSERT INTO issue_search_documents(workspace_key,issue_id,content) SELECT workspace_key,id,`+content+` FROM issue_records WHERE workspace_key=? AND `+clause+conflict, args...); err != nil {
						return err
					}
				}
				if len(ids) > 0 {
					last = ids[len(ids)-1]
				}
				if len(ids) < 64 {
					complete = 1
				}
				_, err = tx.ExecContext(ctx, `UPDATE issue_search_migrations SET last_id=?,complete=? WHERE workspace_key=?`, last, complete, workspace)
				return err
			}()
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SQLiteStore) SearchIssueCandidates(ctx context.Context, q IssueRecordQuery, text string, labelIDs []string, limit int, visit func(domain.Issue) error) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return s.SearchIssueCandidateTerms(ctx, q, nil, labelIDs, limit, visit)
	}
	return s.SearchIssueCandidateTerms(ctx, q, []string{text}, labelIDs, limit, visit)
}

func normalizeSearchTerms(terms []string) []string {
	result := []string{}
	for _, term := range terms {
		term = strings.TrimSpace(term)
		if term != "" && !slices.Contains(result, term) {
			result = append(result, term)
		}
	}
	return result
}

// MySQL rejects LIMIT in an IN/ANY subquery. Nest the cap so the IN operand
// itself has no LIMIT.
func cappedSearchHitIN(column, resultColumn, hitsSQL string) string {
	return column + " IN (SELECT " + resultColumn + " FROM (" + hitsSQL + ") capped_hits)"
}

const issueTextDocuments = "SELECT s.issue_id FROM issue_search_documents s WHERE s.workspace_key=? AND "

func issueTextPattern(term string) string {
	return "%" + escapeIssueLike(strings.ToLower(term)) + "%"
}

func (s *SQLiteStore) issueTextSelection(workspace, term string) (string, []any) {
	match := "LOWER(s.content) LIKE ? ESCAPE '!'"
	value := issueTextPattern(term)
	if s.dialect == "sqlite" && utf8.RuneCountInString(term) >= 3 {
		return sqliteIssueTextSelection(workspace, sqliteIssuePhrase(term))
	}
	if s.dialect == "mysql" && utf8.RuneCountInString(term) >= 2 {
		match = mysqlMetadataTermMatch
		value = mysqlBooleanPhrase(term)
	}
	if s.dialect == "postgres" {
		match = s.postgresSearchMatch()
	}
	return issueTextDocuments + match, []any{workspace, value}
}

func sqliteIssueTextSelection(workspace, match string) (string, []any) {
	// Drive the join from FTS hits and look up each document by rowid.
	return "SELECT s.issue_id FROM issue_search_fts CROSS JOIN issue_search_documents s ON issue_search_fts.rowid=s.rowid WHERE s.workspace_key=? AND issue_search_fts MATCH ?", []any{workspace, match}
}

func sqliteIssuePhrase(term string) string {
	return `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
}

func sqliteIssueCandidatePhrases(terms []string) []string {
	var phrases []string
	for _, term := range terms {
		redundant := false
		if utf8.ValidString(term) && strings.IndexByte(term, 0) < 0 {
			for _, other := range terms {
				// Every trigram hit for a longer phrase is also a hit for
				// an included phrase. Keep the query's first term for ranking.
				if len(other) < len(term) && utf8.ValidString(other) && strings.IndexByte(other, 0) < 0 && strings.Contains(term, other) {
					redundant = true
					break
				}
			}
		}
		if !redundant {
			phrases = append(phrases, sqliteIssuePhrase(term))
		}
	}
	return phrases
}

// issueTextVisibleSelection narrows a full-text selection to the viewer's
// visible teams and explicitly shared issues before the outer query reads
// rows. shared_issues is the CTE issueAccessCTE defines for q.
func (s *SQLiteStore) issueTextVisibleSelection(q IssueRecordQuery, selection string, values []any) (string, []any) {
	teams, teamArgs := bindList("vis.team_id", q.Access.VisibleTeamIDs)
	join := " JOIN "
	if s.dialect == "mysql" {
		// The visibility index covers workspace_key,id,team_id, so the
		// team filter does not read the issue row for every full-text hit.
		join = " JOIN issue_records vis FORCE INDEX (issue_records_search_visibility_idx) ON vis.workspace_key=? AND vis.id=hit.issue_id "
	}
	from := "SELECT hit.issue_id FROM (" + selection + ") hit"
	if join != " JOIN " {
		from += join
	} else {
		from += " JOIN issue_records vis ON vis.workspace_key=? AND vis.id=hit.issue_id"
	}
	args := append(values, q.Workspace)
	args = append(args, teamArgs...)
	return from + " WHERE (" + teams + " OR vis.id IN (SELECT id FROM shared_issues))", args
}

// IssueCandidateDescriptionRunes bounds the description excerpt used for scoring.
const IssueCandidateDescriptionRunes = 4000

func (s *SQLiteStore) issueCandidateDescriptionColumn(include bool) string {
	if !include {
		return "''"
	}
	return fmt.Sprintf("COALESCE(SUBSTR(%s,1,%d),'')", s.jsonText("output.data", "description"), IssueCandidateDescriptionRunes)
}

type IssueCandidateCaller uint8

const (
	SemanticCandidates IssueCandidateCaller = iota + 1
	TriageCandidates
	SimilarCandidates
)

// Retrieve a bounded union once: semantic synonyms must not independently
// decode the same issue, nor discard the caller's indexed facet predicates.
func (s *SQLiteStore) SearchIssueCandidateTerms(ctx context.Context, q IssueRecordQuery, terms []string, labelIDs []string, limit int, visit func(domain.Issue) error) error {
	var boundedScratch *ResourceRead
	if issueSuggestionCandidateOwner(ctx, s) != nil {
		var err error
		boundedScratch, err = s.beginIssueCandidateQueryWork(ctx, q, terms, labelIDs)
		if err != nil {
			return err
		}
		defer boundedScratch.Close()
	}
	q.Text = ""
	terms = normalizeSearchTerms(terms)
	if len(terms) > 32 {
		return ErrIssueQuery
	}
	if len(terms) == 0 && len(labelIDs) == 0 {
		return nil
	}
	ctx = s.db.withSQLiteSearchReads(ctx)
	// A non-admin viewer's full-text candidates are restricted to their
	// visible teams (and shared issues) inside the candidate selection, so the
	// outer query does not run the shared_issues check per hit. With label-only
	// candidates the label predicate is the outer match, so visibility stays
	// there.
	pushVisibility := q.Access != nil && !q.Access.Admin && len(terms) > 0 && len(labelIDs) == 0
	outerQuery := q
	if pushVisibility {
		access := *q.Access
		access.Admin = true
		outerQuery.Access = &access
	}
	where, args, err := issueRecordWhere(s.dialect, outerQuery)
	if err != nil {
		return err
	}
	prefix, prefixArgs := issueAccessCTE(q)
	if limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	textMatch := "1=0"
	var textArgs []any
	if len(terms) > 0 {
		var selections []string
		addSelection := func(selection string, values []any) {
			if pushVisibility {
				selection, values = s.issueTextVisibleSelection(q, selection, values)
			}
			selections = append(selections, selection)
			textArgs = append(textArgs, values...)
		}
		var ftsTerms, predicates []string
		var patterns []any
		var filterUnion bool
		// Similar issues use fewer MySQL row reads with visibility inside each term.
		groupMySQL := s.dialect == "mysql" && q.CandidateCaller != SimilarCandidates
		for _, term := range terms {
			size := utf8.RuneCountInString(term)
			switch {
			case s.dialect == "sqlite" && size >= 3:
				ftsTerms = append(ftsTerms, term)
			case groupMySQL && size >= 2:
				// Give each phrase its own MATCH result cache. Filter required
				// parts and LIKE hits before they enter the union.
				phrase := mysqlBooleanPhrase(term)
				hit := issueTextDocuments + mysqlMetadataTermMatch
				values := []any{q.Workspace, phrase}
				if strings.HasPrefix(phrase, "+") {
					addSelection(hit, values)
				} else {
					filterUnion = true
					selections = append(selections, hit)
					textArgs = append(textArgs, values...)
				}
			case s.dialect == "postgres" && size >= 3:
				predicates = append(predicates, s.postgresSearchMatch())
				patterns = append(patterns, issueTextPattern(term))
			default:
				addSelection(s.issueTextSelection(q.Workspace, term))
			}
		}
		if len(predicates) > 0 {
			addSelection(issueTextDocuments+"("+strings.Join(predicates, " OR ")+")", append([]any{q.Workspace}, patterns...))
		}
		if len(ftsTerms) > 0 {
			// FTS can union the phrase hits before looking up documents and
			// applying visibility. Short terms still use the LIKE path.
			addSelection(sqliteIssueTextSelection(q.Workspace, strings.Join(sqliteIssueCandidatePhrases(ftsTerms), " OR ")))
		}
		// Apply the issue access predicate before limiting the result rows. Raw
		// index hits may include private teams and must not consume the page cap.
		selection := strings.Join(selections, " UNION ")
		if pushVisibility && filterUnion {
			selection, textArgs = s.issueTextVisibleSelection(q, selection, textArgs)
		}
		textMatch = "i.id IN (" + selection + ")"
		if s.dialect == "postgres" {
			cte := `search_text AS MATERIALIZED (` + selection + `) `
			if prefix == "" {
				prefix = "WITH " + cte
			} else {
				prefix = strings.TrimSpace(prefix) + ", " + cte
			}
			prefixArgs = append(prefixArgs, textArgs...)
			textArgs = nil
			textMatch = "i.id IN (SELECT issue_id FROM search_text)"
		}
	}
	if len(labelIDs) > 0 {
		clause, values := bindList("l.label_id", labelIDs)
		labelMatch := "EXISTS (SELECT 1 FROM " + liveIssueLabelRelation + " AND " + clause + ")"
		if len(terms) == 0 {
			textMatch = labelMatch
		} else {
			textMatch = "(" + textMatch + " OR " + labelMatch + ")"
		}
		textArgs = append(textArgs, values...)
	}
	text := ""
	if len(terms) > 0 {
		text = terms[0]
	}
	order := "i.updated_at DESC,i.id"
	var orderArgs []any
	if text != "" {
		// An exact identifier ranks first. An exact title is left to the
		// caller's score (buildSearchResults ranks by score and freshness);
		// keeping it here forced a clustered row read per full-text hit,
		// which dominated common-term searches.
		order = "CASE WHEN i.identifier=? THEN 0 ELSE 2 END,i.updated_at DESC,i.id"
		orderArgs = []any{text}
	}
	if q.Sort != "" && q.Sort != "sortOrder" {
		column := map[string]string{"createdAt": "created_at", "updatedAt": "updated_at", "title": "title", "priority": "priority"}[q.Sort]
		if column == "" {
			return ErrIssueQuery
		}
		direction := "DESC"
		if q.Direction == "asc" {
			direction = "ASC"
		}
		expression := "i." + column
		if q.Sort == "title" {
			expression = "LOWER(i.title)"
		}
		order, orderArgs = expression+" "+direction+",i.id", nil
	}
	rowSource := "issue_records i"
	if s.dialect == "mysql" && len(terms) > 0 {
		// The matched ids are read through the covering index so ordering
		// by updatedAt does not fetch every matched issue row.
		rowSource = "issue_records i FORCE INDEX (issue_records_search_candidates_idx)"
	}
	inner := `SELECT i.id FROM ` + rowSource + ` WHERE ` + where + ` AND ` + textMatch + ` ORDER BY ` + order + ` LIMIT ?`
	params := append(prefixArgs, args...)
	params = append(params, textArgs...)
	params = append(params, orderArgs...)
	params = append(params, limit, q.Workspace)
	// A join need not keep its subquery's order (PostgreSQL's hash join does
	// not), so the joined rows are ordered again by the same keys: tied
	// candidates keep the order the caller's scan breaks ties with.
	outer := ` ORDER BY ` + strings.ReplaceAll(order, "i.", "output.")
	if boundedScratch != nil {
		return s.searchIssueCandidateRows(ctx, q.Workspace, prefix, inner, len(prefixArgs), params, outer, orderArgs, q.IncludeDescription, visit)
	}
	from := ` FROM (` + inner + `) candidates JOIN issue_records output ON output.id=candidates.id AND output.workspace_key=?` + outer
	readDone := startSearchMetadataPhase(ctx, "issue_rows")
	items, err := s.readIssueSearchProjections(ctx, prefix, from, append(params, orderArgs...), true, q.IncludeDescription)
	readDone()
	if err != nil {
		return err
	}
	resolveDone := startSearchMetadataPhase(ctx, "issue_refs")
	err = s.resolveIssueReferences(ctx, q.Workspace, items)
	resolveDone()
	if err != nil {
		return err
	}
	for _, issue := range items {
		if err := visit(issue); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) readIssueSearchProjections(ctx context.Context, prefix, from string, args []any, listOnly, includeDescription bool) ([]domain.Issue, error) {
	body := "output.data"
	if listOnly {
		body = "NULL"
	}
	rows, err := s.db.QueryContext(ctx, prefix+`SELECT output.list_data,`+body+","+s.issueCandidateDescriptionColumn(includeDescription)+from, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []domain.Issue{}
	seen := map[string]bool{}
	decode := func(raw []byte, description string) {
		var issue domain.Issue
		if err := json.Unmarshal(raw, &issue); err != nil {
			return
		}
		normalizeIssueRecord(&issue)
		if issue.ID != "" && !seen[issue.ID] {
			seen[issue.ID] = true
			issue = issueListProjection(issue)
			issue.Description = description
			items = append(items, issue)
		}
	}
	type projection struct {
		list        []byte
		description string
	}
	var pending []projection
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var row projection
		var dataRaw []byte
		if err := rows.Scan(&row.list, &dataRaw, &row.description); err != nil {
			return nil, err
		}
		if listOnly {
			pending = append(pending, row)
			continue
		}
		// Keep only one legacy detail body live at a time.
		if !json.Valid(row.list) {
			row.list = dataRaw
		}
		decode(row.list, row.description)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The exhausted cursor has returned its connection. Decode only list
	// projections on the common path, with no connection held.
	for _, row := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !json.Valid(row.list) {
			// Recheck visibility and order for the whole page so fallback
			// rows and list projections come from one SQL snapshot.
			return s.readIssueSearchProjections(ctx, prefix, from, args, false, includeDescription)
		}
		decode(row.list, row.description)
	}
	return items, nil
}

// SearchIssueIDs returns the ids of visible issues whose identifier, title or
// description contain text, narrowed by the query's other predicates. More than
// limit hits report truncated.
func (s *SQLiteStore) SearchIssueIDs(ctx context.Context, q IssueRecordQuery, text string, limit int) ([]string, bool, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return []string{}, false, nil
	}
	if limit < 1 || limit > 20000 {
		limit = 5000
	}
	q.Text, q.SearchText = "", ""
	if err := s.applyIssueRecordScope(ctx, &q); err != nil {
		return nil, false, err
	}
	where, args, err := issueRecordWhere(s.dialect, q)
	if err != nil {
		return nil, false, err
	}
	selection, values := s.issueTextSelection(q.Workspace, text)
	where += " AND i.id IN (" + selection + ")"
	args = append(args, values...)
	prefix, prefixArgs := issueAccessCTE(q)
	rowSource := "issue_records i"
	if s.dialect == "mysql" {
		// Both the id filter and the collection order come from this
		// covering index; without the hint MySQL fetches every matched row.
		rowSource = "issue_records i FORCE INDEX (issue_records_search_ids_idx)"
	}
	rows, err := s.db.QueryContext(ctx, prefix+"SELECT i.id FROM "+rowSource+" WHERE "+where+" ORDER BY i.collection_order,i.id LIMIT ?", append(append(prefixArgs, args...), limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(ids) > limit
	if truncated {
		ids = ids[:limit]
	}
	return ids, truncated, nil
}
