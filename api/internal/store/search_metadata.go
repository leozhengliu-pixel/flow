package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
)

type SearchMetadataQuery struct {
	Scope           IssueRecordQuery
	Types           map[string]bool
	Terms           []string
	Recent          []domain.RecentResource
	Limit           int
	CredentialID    string // id of a verified personal key, never its secret
	SkipSharedCache bool   // application-key projections are finished by the caller
	hits            map[string][]string
	catalogFields   map[string]bool
}

type searchMetadataTimingKey struct{}

// WithSearchMetadataTiming observes request-local search phases without
// recording search terms, keys or result data.
func WithSearchMetadataTiming(ctx context.Context, observe func(string, time.Duration)) context.Context {
	return context.WithValue(ctx, searchMetadataTimingKey{}, observe)
}

func startSearchMetadataPhase(ctx context.Context, phase string) func() {
	if observe, ok := ctx.Value(searchMetadataTimingKey{}).(func(string, time.Duration)); ok {
		start := time.Now()
		return func() { observe(phase, time.Since(start)) }
	}
	return func() {}
}

type searchMetadataKind struct {
	kind, field  string
	fields, text []string
}

var searchMetadataKinds = []searchMetadataKind{
	{"project", "projects", []string{"name", "summary", "description", "icon", "color", "status", "lead", "teamIds"}, []string{"name", "summary", "description"}},
	{"document", "documents", []string{"title", "content", "icon", "color", "creator", "teamIds", "projectIds", "permissions", "inheritedTeamIds", "restricted"}, []string{"title", "content"}},
	{"initiative", "initiatives", []string{"name", "summary", "description", "icon", "color", "status", "health", "creator", "owner", "leadTeamId", "contributingTeamIds", "projectIds"}, []string{"name", "summary", "description"}},
	{"member", "users", []string{"name", "displayName", "email", "active"}, []string{"name", "displayName", "email"}},
	{"customer", "customers", []string{"name", "domains", "ownerId", "status", "tier"}, []string{"name", "domains", "status", "tier"}},
	{"release", "releases", []string{"name", "version", "description", "status", "creator", "pipelineId", "projectIds", "issueIds"}, []string{"name", "version", "description", "status"}},
	{"view", "savedViews", []string{"name", "description", "icon", "color", "scope", "resource", "teamId", "projectId", "ownerId"}, []string{"name", "description", "scope", "resource"}},
}

// Search reads only matching, authorized shells in keyset batches. Large editor
// state, revisions, discussions and project resource collections never leave SQL.
func (s *SQLiteStore) SearchMetadata(ctx context.Context, policy domain.Bootstrap, q SearchMetadataQuery) (domain.Bootstrap, error) {
	ctx = s.db.withSQLiteSearchReads(ctx)
	result := domain.Bootstrap{Workspace: policy.Workspace, Viewer: policy.Viewer, ViewerRole: policy.ViewerRole}
	allowed := map[string]bool{}
	for _, team := range policy.Teams {
		if (q.Scope.Access == nil || q.Scope.Access.Admin || slices.Contains(q.Scope.Access.VisibleTeamIDs, team.ID)) && (q.Scope.AllowedTeamIDs == nil || slices.Contains(q.Scope.AllowedTeamIDs, team.ID)) {
			allowed[team.ID] = true
			result.Teams = append(result.Teams, team)
		}
	}
	memberTeams := map[string]bool{}
	for _, member := range policy.TeamMembers {
		if member.UserID == policy.Viewer.ID {
			memberTeams[member.TeamID] = true
		}
	}
	limit := q.Limit
	if limit < 1 || limit > 500 {
		limit = 100
	}
	q.Limit = limit
	q.Terms = normalizeSearchTerms(q.Terms)
	cache := s.newSearchMetadataCache(ctx, policy, q)
	// Only MySQL's shared candidate batch spans multiple cache keys.
	// Other fills own their snapshot through the final stamp check.
	perKindSnapshot := cache.cache != nil && !(s.dialect == "mysql" && s.batchMetadataSearch(q))
	var releaseSearch func()
	var searchCtx context.Context
	defer func() {
		if releaseSearch != nil {
			releaseSearch()
		}
	}()
	for _, kind := range searchMetadataKinds {
		if !q.Types[kind.kind] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		prepare := func(runCtx context.Context) (context.Context, func(), error) {
			if perKindSnapshot {
				return s.beginMetadataSearch(runCtx, &q, kind.kind)
			}
			if searchCtx == nil {
				var err error
				searchCtx, releaseSearch, err = s.beginMetadataSearch(runCtx, &q, "")
				if err != nil {
					return nil, nil, err
				}
			}
			return searchCtx, nil, nil
		}
		cacheCtx := ctx
		if cache.cache != nil && (releaseSearch != nil || issueRecordSQLSnapshot(ctx)) {
			// The request or an earlier batch miss owns a connection
			// that a concurrent fill may need.
			cacheCtx = coordination.WithoutCacheFillWait(ctx)
		}
		collection, err := cache.read(cacheCtx, kind, prepare, func(searchCtx context.Context) (searchMetadataProjection, error) {
			return s.searchMetadataCollection(searchCtx, policy, q, allowed, memberTeams, kind, limit)
		})
		result.Projects = append(result.Projects, collection.Projects...)
		result.Documents = append(result.Documents, collection.Documents...)
		result.Initiatives = append(result.Initiatives, collection.Initiatives...)
		result.Users = append(result.Users, collection.Users...)
		result.Customers = append(result.Customers, collection.Customers...)
		result.Releases = append(result.Releases, collection.Releases...)
		result.SavedViews = append(result.SavedViews, collection.SavedViews...)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

type searchMetadataProjection struct {
	Projects    []domain.Project    `json:",omitempty"`
	Documents   []domain.Document   `json:",omitempty"`
	Initiatives []domain.Initiative `json:",omitempty"`
	Users       []domain.User       `json:",omitempty"`
	Customers   []domain.Customer   `json:",omitempty"`
	Releases    []domain.Release    `json:",omitempty"`
	SavedViews  []domain.SavedView  `json:",omitempty"`
}

func (s *SQLiteStore) searchMetadataCollection(ctx context.Context, policy domain.Bootstrap, q SearchMetadataQuery, allowed, memberTeams map[string]bool, kind searchMetadataKind, limit int) (searchMetadataProjection, error) {
	var result searchMetadataProjection
	var documentScope bootstrapTeamScope
	var linkScope *DocumentLinkScope
	if kind.kind == "document" && q.Scope.Access != nil {
		teams := visibleTeamSet(&policy, policy.Viewer.ID, policy.ViewerRole)
		documentScope = viewerTeamScope(policy, teams, policy.Viewer.ID, policy.ViewerRole)
		linkScope = documentScope.documentLinks(&policy)
	}
	records, column := "workspace_metadata_records", "data"
	textField := ""
	useCatalog := q.catalogFields[kind.field]
	if useCatalog {
		// The catalog supplies filters, sort keys and visibility fields. Only
		// the text of accepted shells needs the canonical record.
		records, column = "metadata_catalog", "summary"
		textField = "description"
		if kind.kind == "document" {
			textField = "content"
		}
	}
	source := records
	if useCatalog {
		source = "(SELECT workspace_key,field,record_key,summary AS data,created_at,updated_at,archived FROM metadata_catalog) matching_records"
	}
	where, args := "workspace_key=? AND field=?", []any{q.Scope.Workspace, kind.field}
	if len(q.Terms) == 0 {
		ids := []string{}
		for _, recent := range q.Recent {
			if recent.ResourceType == kind.kind {
				ids = append(ids, recent.ResourceID)
			}
		}
		if len(ids) == 0 {
			return result, nil
		}
		clause, values := bindList("record_key", ids)
		where += " AND " + clause
		args = append(args, values...)
	} else if q.hits != nil {
		ids := q.hits[kind.field]
		if len(ids) == 0 {
			return result, nil
		}
		clause, values := bindList("record_key", ids)
		where += " AND " + clause
		args = append(args, values...)
	} else {
		matches := []string{}
		var matchArgs []any
		for _, term := range q.Terms {
			selection, value := s.metadataTermSelection(term)
			matches = append(matches, selection)
			matchArgs = append(matchArgs, q.Scope.Workspace, kind.field, value)
		}
		selection := strings.Join(matches, " UNION ")
		switch s.dialect {
		case "mysql":
			// Materialize the unique matched keys before sorting. MySQL's
			// semijoin plan for an IN subquery can discard full-text matches.
			source += " JOIN (SELECT DISTINCT record_key AS match_key FROM (" + selection + ") search_hits) hits ON " + s.metadataRecordKeyEquals("record_key", "hits.match_key")
			args = append(matchArgs, args...)
		case "sqlite":
			// Drive lookups from index hits instead of scanning the canonical
			// collection (and reading large payload pages) to test membership.
			source = "(SELECT record_key AS match_key FROM (" + selection + ")) hits CROSS JOIN " + source + " ON record_key=hits.match_key"
			args = append(matchArgs, args...)
		default:
			where += " AND record_key IN (" + selection + ")"
			args = append(args, matchArgs...)
		}
	}
	fields := append([]string{"id", "slugId", "createdAt", "updatedAt", "archivedAt"}, kind.fields...)
	if useCatalog {
		fields = slices.DeleteFunc(fields, func(field string) bool { return field == textField })
	}
	sortField, direction := "updatedAt", "DESC"
	if q.Scope.Sort == "createdAt" {
		sortField = "createdAt"
	}
	if q.Scope.Sort == "title" {
		sortField = "name"
		if kind.kind == "document" {
			sortField = "title"
		}
		if kind.kind == "member" {
			sortField = "displayName"
		}
		direction = "ASC"
	}
	if q.Scope.Direction == "asc" {
		direction = "ASC"
	}
	archived, orderValue := s.jsonText("data", "archivedAt"), s.jsonText("data", sortField)
	pageSize := 64
	if s.dialect == "mysql" && s.BoundedMetadataEnabled() && kind.kind == "project" {
		teams := "JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.teamIds')"
		if !useCatalog {
			// Share one parse when the canonical project is needed here.
			source += " JOIN JSON_TABLE(CONVERT(data USING utf8mb4),'$' COLUMNS (archived JSON PATH '$.archivedAt' ERROR ON ERROR, ordered JSON PATH '$." + sortField + "' ERROR ON ERROR, teams JSON PATH '$.teamIds' ERROR ON ERROR)) candidate ON TRUE"
			archived, orderValue = mysqlSearchJSONText("candidate.archived"), mysqlSearchJSONText("candidate.ordered")
			teams = "candidate.teams"
		}
		teamClause, teamArgs := mysqlSearchProjectTeams(teams, allowed, q.Scope.AllowedTeamIDs == nil)
		where += " AND " + teamClause
		args = append(args, teamArgs...)
		// The SQL team predicate covers project visibility. Avoid sorting the
		// full hit set again for each 64-row page of visible projects.
		pageSize = min(limit, 200)
	}
	if q.Scope.Archived != "all" && q.Scope.Archived != "true" {
		if useCatalog {
			// The catalog flags archived records, so the filter reads no JSON.
			where += " AND archived=0"
		} else {
			where += " AND " + archived + " IS NULL"
		}
	}
	if len(q.Scope.TeamIDs) > 0 {
		clauses := []string{}
		for _, id := range q.Scope.TeamIDs {
			for _, field := range []string{"teamIds", "teamId", "leadTeamId", "contributingTeamIds"} {
				if field == "teamId" || field == "leadTeamId" {
					clauses = append(clauses, s.jsonText("data", field)+"=?")
					args = append(args, id)
				} else {
					clauses = append(clauses, s.searchJSONArrayMember("data", field))
					args = append(args, id)
				}
			}
		}
		where += " AND (" + strings.Join(clauses, " OR ") + ")"
	}
	clause, values, err := s.searchMetadataFilter(kind.kind, q.Scope.Filter, 0)
	if err != nil {
		return result, err
	}
	where += " AND " + clause
	args = append(args, values...)
	orderExpr := "COALESCE(" + orderValue + ",'')"
	if q.Scope.Sort == "title" {
		orderExpr = "LOWER(" + orderExpr + ")"
	} else if useCatalog {
		// The catalog stores both timestamps in the same UTC text key. The
		// JSON key would parse each matched summary several times per page.
		orderExpr = map[string]string{"createdAt": "created_at", "updatedAt": "updated_at"}[sortField]
	} else {
		orderExpr = "COALESCE(" + s.timestampTextKey(orderValue) + ",'')"
	}
	lastValue, lastID := "", ""
	accepted := 0
	var acceptedKeys []string
	// Only reuse membership inside a fixed catalog snapshot. Precomputed hits
	// already have their own bound and do not re-evaluate the terms.
	read, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	const keyLimit = 4096
	fetchSize, room := pageSize, 0
	var release func()
	// Keep the exact page cap when MySQL already filters project teams. Titles
	// keep the 64-row walk: MySQL compares long sort keys only in part.
	if pageSize == 64 && useCatalog && q.Scope.Sort != "title" && q.hits == nil && read.database == s.db && read.reader != nil &&
		(read.reader.repeatableRead || read.reader.dialect == "sqlite") {
		const allowance = 4 << 20
		if _, free, err := s.tryMetadataWork(ctx, allowance, true); err == nil {
			fetchSize, room = (limit+63)/64*64, allowance
			release = sync.OnceFunc(free)
			defer release()
		}
	}
	var pending []searchMetadataPageRow
	more := true
	for accepted < limit && (more || len(pending) > 0) {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		pageDone := startSearchMetadataPhase(ctx, "page_"+kind.kind)
		if len(pending) == 0 {
			pending = nil
			pageWhere, pageArgs := where, slices.Clone(args)
			if lastID != "" {
				if room > 0 {
					fetchSize = keyLimit
				}
				op := "<"
				if direction == "ASC" {
					op = ">"
				}
				pageWhere += " AND (" + orderExpr + op + "? OR (" + orderExpr + "=? AND record_key>?))"
				pageArgs = append(pageArgs, lastValue, lastValue, lastID)
			}
			// Select keys before projecting JSON so only this page needs parsing.
			page := "SELECT record_key," + orderExpr + " AS sort_value FROM " + source + " WHERE " + pageWhere + " ORDER BY " + orderExpr + " " + direction + ",record_key ASC LIMIT " + strconv.Itoa(fetchSize)
			if fetchSize == keyLimit {
				pending, err = s.readSearchMetadataPage(ctx, page, pageArgs, 0, room)
			} else {
				statement := s.searchMetadataPageSQL(page, direction, records, column, fields, fetchSize)
				pending, err = s.readSearchMetadataPage(ctx, statement, append(pageArgs, q.Scope.Workspace, kind.field), len(fields), room)
			}
			if err != nil || len(pending) == 0 {
				pageDone()
				if room > 0 && err == ErrMetadataWorkBudget {
					release()
					fetchSize, room = pageSize, 0
					continue
				}
				if err != nil {
					return result, err
				}
				break
			}
			more = len(pending) == fetchSize
		}
		n := min(pageSize, len(pending))
		rows := pending[:n]
		pending = pending[n:]
		if fetchSize == keyLimit {
			rows = slices.Clone(rows)
			err = s.loadSearchMetadataShells(ctx, q.Scope.Workspace, kind.field, fields, rows)
		}
		pageDone()
		if err != nil {
			return result, err
		}
		decodeDone := startSearchMetadataPhase(ctx, "shell_decode")
		batch, err := decodeSearchMetadataPage(rows, fields, kind.kind, policy.ViewerRole)
		decodeDone()
		if err != nil {
			return result, err
		}
		visibilityDone := startSearchMetadataPhase(ctx, "visibility")
		refs, err := s.loadSearchMetadataReferences(ctx, policy, q.Scope, allowed, batch)
		if err != nil {
			visibilityDone()
			return result, err
		}
		for i, item := range batch {
			if appendSearchMetadata(&result, policy, q.Scope, allowed, memberTeams, linkScope, documentScope, refs, item) {
				accepted++
				if useCatalog {
					acceptedKeys = append(acceptedKeys, rows[i].Key)
				}
			}
			if accepted >= limit {
				break
			}
		}
		visibilityDone()
		last := rows[len(rows)-1]
		lastID, lastValue = last.Key, last.Sort
	}
	if room > 0 {
		pending = nil
		release()
	}
	if len(acceptedKeys) > 0 {
		textDone := startSearchMetadataPhase(ctx, "text_"+kind.kind)
		text, err := s.searchMetadataText(ctx, q.Scope.Workspace, kind.field, textField, acceptedKeys)
		textDone()
		if err != nil {
			return result, err
		}
		for i, key := range acceptedKeys {
			if kind.kind == "document" {
				result.Documents[i].Content = text[key]
			} else {
				result.Projects[i].Description = text[key]
			}
		}
	}
	return result, nil
}

func (s *SQLiteStore) searchMetadataText(ctx context.Context, workspace, collection, field string, keys []string) (map[string]string, error) {
	clause, args := bindList("record_key", keys)
	rows, err := s.db.QueryContext(ctx, "SELECT record_key,SUBSTR("+s.jsonText("data", field)+",1,2048) FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND "+clause, append([]any{workspace, collection}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	text := make(map[string]string, len(keys))
	for rows.Next() {
		var key string
		var value sql.NullString
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		text[key] = value.String
	}
	return text, rows.Err()
}

func mysqlSearchJSONText(value string) string {
	return "NULLIF(JSON_UNQUOTE(" + value + "),'null')"
}

func mysqlSearchProjectTeams(teamIDs string, allowed map[string]bool, allowTeamless bool) (string, []any) {
	teams := make([]string, 0, len(allowed))
	for id := range allowed {
		teams = append(teams, id)
	}
	slices.Sort(teams)
	encoded, _ := json.Marshal(teams)
	// JSON string comparison is bytewise, like the Go authorization check.
	// Leave non-array legacy values to the original Go decoder.
	predicate := "JSON_TYPE(" + teamIDs + ")<>'ARRAY' OR "
	if !allowTeamless {
		predicate = "(JSON_TYPE(" + teamIDs + ") NOT IN ('ARRAY','NULL')) OR "
	}
	predicate += "JSON_OVERLAPS(" + teamIDs + ",CAST(? AS JSON))"
	if allowTeamless {
		predicate += " OR " + teamIDs + " IS NULL OR JSON_LENGTH(" + teamIDs + ")=0"
	}
	return "(" + predicate + ")", []any{string(encoded)}
}

func (s *SQLiteStore) searchMetadataPageSQL(page, direction, table, column string, fields []string, pageSize int) string {
	join := " JOIN "
	if s.dialect == "sqlite" && pageSize > 64 {
		// Keep the limited page first so each row drives one record key lookup.
		join = " CROSS JOIN "
	}
	from := "(" + page + ") p" + join + table + " r ON r.workspace_key=? AND r.field=? AND " + s.metadataRecordKeyEquals("r.record_key", "p.record_key")
	prefix := ""
	if s.dialect == "postgres" {
		// Select the page once. Under a low row estimate PostgreSQL ran the
		// page (sort and LIMIT over every match) again for each catalog row
		// of the field as the inner side of a nested loop.
		prefix = "WITH search_page AS MATERIALIZED (" + page + ") "
		from = "search_page p JOIN " + table + " r ON r.workspace_key=? AND r.field=? AND " + s.metadataRecordKeyEquals("r.record_key", "p.record_key")
	}
	column = "r." + column
	if s.dialect == "mysql" && s.BoundedMetadataEnabled() {
		values := make([]string, len(fields))
		paths := make([]string, len(fields))
		for i, field := range fields {
			columnName := "v" + strconv.Itoa(i)
			paths[i] = columnName + " JSON PATH '$." + field + "' ERROR ON ERROR"
			values[i] = "NULLIF(JSON_UNQUOTE(shell." + columnName + "),'null')"
			if field == "description" || field == "content" {
				values[i] = "SUBSTR(" + values[i] + ",1,2048)"
			}
		}
		from += " LEFT JOIN JSON_TABLE(CONVERT(" + column + " USING utf8mb4), '$' COLUMNS (" + strings.Join(paths, ",") + ")) shell ON TRUE"
		return "SELECT p.record_key,p.sort_value," + strings.Join(values, ",") + " FROM " + from + " ORDER BY p.sort_value " + direction + ",p.record_key ASC"
	}
	var nativeJSON string
	if s.BoundedMetadataEnabled() {
		switch s.dialect {
		case "mysql":
			nativeJSON = "CAST(CONVERT(" + column + " USING utf8mb4) AS JSON)"
		case "postgres":
			nativeJSON = "flow_utf8(" + column + ")::jsonb"
		}
	}
	if nativeJSON != "" {
		// The second LIMIT keeps the planner from merging the derived table
		// and parsing the original record once per output field.
		from = "(SELECT p.record_key,p.sort_value," + nativeJSON + " AS doc FROM " + from + " LIMIT " + strconv.Itoa(pageSize) + ") p"
	}
	values := make([]string, len(fields))
	for i, field := range fields {
		switch {
		case nativeJSON == "":
			values[i] = s.jsonText(column, field)
		case s.dialect == "mysql":
			values[i] = mysqlSearchJSONText("JSON_EXTRACT(p.doc,'$." + field + "')")
		case s.dialect == "postgres":
			values[i] = "(p.doc ->> '" + field + "')"
		}
		if field == "description" || field == "content" {
			values[i] = "SUBSTR(" + values[i] + ",1,2048)"
		}
	}
	return prefix + "SELECT p.record_key,p.sort_value," + strings.Join(values, ",") + " FROM " + from + " ORDER BY p.sort_value " + direction + ",p.record_key ASC"
}

const mysqlMetadataTermMatch = "MATCH(s.content) AGAINST (? IN BOOLEAN MODE)"

func (s *SQLiteStore) batchMetadataSearch(q SearchMetadataQuery) bool {
	if len(q.Terms) != 1 || !s.BoundedMetadataEnabled() {
		return false
	}
	runes := utf8.RuneCountInString(q.Terms[0])
	return s.dialect == "mysql" && runes >= 2 || (s.dialect == "postgres" || s.dialect == "sqlite") && runes >= 3
}

// Empty kind prepares a shared search. A per-kind cache fill must pin even
// canonical-only reads: a journal gap can appear and disappear between the
// admission stamp and the fill stamp, leaving the field revisions unchanged.
func (s *SQLiteStore) beginMetadataSearch(ctx context.Context, q *SearchMetadataQuery, kind string) (context.Context, func(), error) {
	if len(q.Terms) == 0 || kind == "release" {
		return ctx, nil, nil
	}
	batchHits := kind == "" && s.batchMetadataSearch(*q)
	// TeamIDs also looks at the unprojected singular teamId field. Keep
	// that predicate on canonical JSON even for types that store teamIds.
	catalogKind := kind == "project" || kind == "document" || kind == "" && (q.Types["project"] || q.Types["document"])
	useCatalog := catalogKind && s.BoundedMetadataEnabled() && len(q.Scope.TeamIDs) == 0 && s.RecordJournalReady()
	if kind == "" && !batchHits && !useCatalog {
		return ctx, nil, nil
	}
	release := func() {}
	if existing, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); !ok || existing.database != s.db {
		tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return ctx, nil, err
		}
		release = func() { _ = tx.Rollback() }
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: q.Scope.Workspace, reader: tx})
	}
	if useCatalog {
		var err error
		q.catalogFields, err = s.metadataSearchCatalogFields(ctx, q.Scope.Workspace)
		if err != nil {
			release()
			return ctx, nil, err
		}
	}
	if batchHits {
		const maxHits = 4096
		fields := make([]string, 0, len(searchMetadataKinds))
		for _, kind := range searchMetadataKinds {
			if q.Types[kind.kind] {
				fields = append(fields, kind.field)
			}
		}
		// A broad search falls back to per-kind queries with the full hit set.
		var err error
		q.hits, err = s.metadataSearchHits(ctx, q.Scope.Workspace, q.Terms[0], fields, maxHits)
		if err != nil {
			release()
			return ctx, nil, err
		}
	}
	return ctx, release, nil
}

func (s *SQLiteStore) metadataSearchCatalogFields(ctx context.Context, workspace string) (map[string]bool, error) {
	defer startSearchMetadataPhase(ctx, "catalog")()
	if err := checkRecordJournalCoverage(ctx, s.db, workspace); err != nil {
		if errors.Is(err, ErrRecordJournalCoverage) {
			return nil, nil
		}
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT field FROM metadata_catalog_collections WHERE workspace_key=? AND field IN ('projects','documents') AND phase=2 AND omissions=0`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields := make(map[string]bool, 2)
	for rows.Next() {
		var field string
		if err := rows.Scan(&field); err != nil {
			return nil, err
		}
		fields[field] = true
	}
	return fields, rows.Err()
}

func (s *SQLiteStore) metadataSearchHits(ctx context.Context, workspace, term string, fields []string, maxHits int) (map[string][]string, error) {
	defer startSearchMetadataPhase(ctx, "match")()
	// Let SQL classify each field using its collation, just as in the
	// per-kind lookup. Keys remain byte strings in the canonical table.
	clause, fieldsArgs := bindList("s.field", fields)
	fieldIndex := "CASE s.field"
	args := []any{}
	for i, field := range fields {
		fieldIndex += " WHEN ? THEN " + strconv.Itoa(i)
		args = append(args, field)
	}
	fieldIndex += " END"
	args = append(args, workspace)
	args = append(args, fieldsArgs...)
	source, match, value := s.metadataTermMatch(term)
	args = append(args, value, maxHits+1)
	rows, err := s.db.QueryContext(ctx, "SELECT "+fieldIndex+",s.record_key FROM "+source+" WHERE s.workspace_key=? AND "+clause+" AND "+match+" LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := make(map[string][]string, len(fields))
	for count := 0; rows.Next(); count++ {
		if count == maxHits {
			return nil, nil
		}
		var field int
		var key string
		if err := rows.Scan(&field, &key); err != nil {
			return nil, err
		}
		hits[fields[field]] = append(hits[fields[field]], key)
	}
	return hits, rows.Err()
}

// metadataTermSelection selects the record keys whose indexed text contains
// term; its placeholders are workspace, field and the returned value.
func (s *SQLiteStore) metadataTermSelection(term string) (string, string) {
	source, match, value := s.metadataTermMatch(term)
	return "SELECT s.record_key FROM " + source + " WHERE s.workspace_key=? AND s.field=? AND " + match, value
}

func (s *SQLiteStore) metadataTermMatch(term string) (source, match, value string) {
	source = "metadata_search_documents s"
	value = "%" + escapeIssueLike(strings.ToLower(term)) + "%"
	match = "LOWER(s.content) LIKE ? ESCAPE '!'"
	if s.dialect == "sqlite" && utf8.RuneCountInString(term) >= 3 {
		value = "\"" + strings.ReplaceAll(term, "\"", "\"\"") + "\""
		source = "metadata_search_fts CROSS JOIN metadata_search_documents s ON metadata_search_fts.rowid=s.rowid"
		match = "metadata_search_fts MATCH ?"
	}
	if s.dialect == "mysql" && utf8.RuneCountInString(term) >= 2 {
		match = mysqlMetadataTermMatch
		value = mysqlBooleanPhrase(term)
	}
	if s.dialect == "postgres" {
		match = s.postgresSearchMatch()
	}
	return source, match, value
}

// SearchDocumentIDs returns the ids of documents whose indexed title and body
// contain every term (matchAll) or any of them, at most limit. It reads only
// keys from the search and canonical indexes. Callers check access and rank.
func (s *SQLiteStore) SearchDocumentIDs(ctx context.Context, workspace string, terms []string, matchAll bool, limit int) ([]string, error) {
	terms = normalizeSearchTerms(terms)
	if len(terms) == 0 {
		return []string{}, nil
	}
	matches, args := []string{}, []any{workspace, "documents"}
	for _, term := range terms {
		if s.dialect == "mysql" && strings.ContainsFunc(term, notCJK) {
			// InnoDB's default stopwords ("at", "in", "on", "as"…) drop ngrams of most
			// English words, so the ngram index misses them; match those terms on this
			// workspace's document rows instead.
			matches = append(matches, "LOWER(d.content) LIKE ? ESCAPE '!'")
			args = append(args, "%"+escapeIssueLike(strings.ToLower(term))+"%")
			continue
		}
		// The outer predicate checks the stamp once for all terms,
		// including the MySQL LIKE fallback.
		source, match, value := s.metadataTermMatch(term)
		selection := "SELECT s.record_key FROM " + source + " WHERE s.workspace_key=? AND s.field=? AND " + match
		matches = append(matches, "d.record_key IN ("+selection+")")
		args = append(args, workspace, "documents", value)
	}
	join := " OR "
	if matchAll {
		join = " AND "
	}
	args = append(args, limit)
	// A dangling hit must not displace a live key at the candidate cap.
	exists := "EXISTS (SELECT 1 FROM workspace_metadata_records m WHERE m.workspace_key=d.workspace_key AND m.field=d.field AND " + s.metadataRecordKeyEquals("m.record_key", "d.record_key") + ")"
	rows, err := s.db.QueryContext(ctx, "SELECT d.record_key FROM metadata_search_documents d WHERE d.workspace_key=? AND d.field=? AND ("+strings.Join(matches, join)+") AND "+exists+" LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func notCJK(r rune) bool {
	return !unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func searchMetadataJSONField(field, kind string) bool {
	return slices.Contains([]string{"teamIds", "projectIds", "issueIds", "contributingTeamIds", "inheritedTeamIds", "permissions", "domains", "creator", "lead", "owner", "active", "restricted"}, field) || field == "status" && kind == "project"
}

func (s *SQLiteStore) searchJSONArrayMember(column, field string) string {
	switch s.dialect {
	case "mysql":
		return "JSON_CONTAINS(COALESCE(" + s.jsonText(column, field) + ",'[]'),JSON_QUOTE(?))"
	case "postgres":
		return "EXISTS(SELECT 1 FROM jsonb_array_elements_text(COALESCE((" + s.jsonText(column, field) + ")::jsonb,'[]'::jsonb)) team(value) WHERE team.value=?)"
	default:
		return "EXISTS(SELECT 1 FROM json_each(" + column + ",'$." + field + "') team WHERE team.value=?)"
	}
}

func (s *SQLiteStore) searchMetadataFilter(kind string, node IssueFilter, depth int) (string, []any, error) {
	if field, ok := map[string]string{"teamid": "team", "state": "status", "stateid": "stateId", "statustype": "statusType", "assigneeid": "assigneeId", "creatorid": "creatorId", "createdat": "createdAt", "updatedat": "updatedAt"}[strings.ToLower(node.Field)]; ok {
		node.Field = field
	}
	if depth > 8 {
		return "", nil, ErrIssueQuery
	}
	clauses, args := []string{}, []any{}
	for _, group := range []struct {
		nodes []IssueFilter
		join  string
	}{{node.And, " AND "}, {node.Or, " OR "}} {
		parts := []string{}
		for _, child := range group.nodes {
			clause, values, err := s.searchMetadataFilter(kind, child, depth+1)
			if err != nil {
				return "", nil, err
			}
			parts = append(parts, clause)
			args = append(args, values...)
		}
		if len(parts) > 0 {
			clauses = append(clauses, "("+strings.Join(parts, group.join)+")")
		}
	}
	if node.Not != nil {
		clause, values, err := s.searchMetadataFilter(kind, *node.Not, depth+1)
		if err != nil {
			return "", nil, err
		}
		clauses = append(clauses, "NOT ("+clause+")")
		args = append(args, values...)
	}
	if node.Field != "" {
		if node.Field == "team" {
			if err := ValidateIssueFilter(IssueFilter{Field: "team", Operator: node.Operator, Values: node.Values}); err != nil {
				return "", nil, err
			}
			if kind != "project" && kind != "document" && kind != "view" {
				return "0=1", nil, nil
			}
			parts := []string{}
			for _, id := range node.Values {
				if kind == "view" {
					parts = append(parts, "COALESCE("+s.jsonText("data", "teamId")+",'')=?")
				} else {
					parts = append(parts, s.searchJSONArrayMember("data", "teamIds"))
				}
				args = append(args, id)
			}
			clause := "(" + strings.Join(parts, " OR ") + ")"
			if strings.EqualFold(node.Operator, "isNot") || strings.EqualFold(node.Operator, "notIn") {
				clause = "NOT (" + clause + ")"
			}
			clauses = append(clauses, clause)
			return "(" + strings.Join(clauses, " AND ") + ")", args, nil
		}
		switch node.Field {
		case "status", "stateId", "statusType":
			if kind != "project" {
				return "0=1", nil, nil
			}
		case "assignee", "assigneeId":
			if kind != "project" && kind != "initiative" && kind != "customer" {
				return "0=1", nil, nil
			}
		case "creator", "creatorId":
			if kind != "document" && kind != "initiative" && kind != "release" {
				return "0=1", nil, nil
			}
		}
		for i, value := range node.Values {
			if value == "none" && slices.Contains([]string{"assignee", "assigneeId", "creator", "creatorId"}, node.Field) {
				node.Values = slices.Clone(node.Values)
				node.Values[i] = ""
			}
		}
		field := map[string]string{"id": "id", "title": "name", "createdAt": "createdAt", "updatedAt": "updatedAt", "creator": "creator.id", "creatorId": "creator.id", "assignee": "lead.id", "assigneeId": "lead.id", "status": "status.id", "stateId": "status.id", "statusType": "status.type"}[node.Field]
		if field == "" {
			return "0=1", nil, nil
		}
		if field == "lead.id" && kind == "initiative" {
			field = "owner.id"
		}
		if field == "lead.id" && kind == "customer" {
			field = "ownerId"
		}
		if field == "name" && kind == "document" {
			field = "title"
		}
		if field == "name" && kind == "member" {
			field = "displayName"
		}
		column := s.jsonText("data", field)
		dateField := field == "createdAt" || field == "updatedAt"
		if dateField {
			column = "NULLIF(NULLIF(" + s.timestampTextKey(column) + ",''),'" + formatStoredTime(time.Time{}) + "')"
			node.Values = slices.Clone(node.Values)
			for i, value := range node.Values {
				at, err := time.Parse(time.RFC3339Nano, value)
				if err != nil {
					at, err = time.Parse("2006-01-02", value)
				}
				if err != nil {
					return "", nil, ErrIssueQuery
				}
				node.Values[i] = formatStoredTime(at)
			}
		}
		op := strings.ToLower(node.Operator)
		if op == "" {
			op = "is"
		}
		switch op {
		case "is", "in", "isnot", "notin":
			clause, values := bindList("COALESCE("+column+",'')", node.Values)
			if op == "isnot" || op == "notin" {
				clause = "NOT (" + clause + ")"
			}
			clauses = append(clauses, clause)
			if dateField {
				clauses = append(clauses, column+" IS NOT NULL")
			}
			args = append(args, values...)
		case "before", "after", "gte", "lte", "gt", "lt":
			if len(node.Values) != 1 {
				return "", nil, ErrIssueQuery
			}
			operator := map[string]string{"before": "<", "after": ">", "gte": ">=", "lte": "<=", "gt": ">", "lt": "<"}[op]
			clauses = append(clauses, column+operator+"?")
			args = append(args, node.Values[0])
		case "isempty":
			clauses = append(clauses, "COALESCE("+column+",'')=''")
		case "isnotempty":
			clauses = append(clauses, "COALESCE("+column+",'')<>''")
		default:
			return "", nil, ErrIssueQuery
		}
	}
	if len(clauses) == 0 {
		return "1=1", nil, nil
	}
	return "(" + strings.Join(clauses, " AND ") + ")", args, nil
}

func decodeSearchMetadataPage(rows []searchMetadataPageRow, fields []string, kind, viewerRole string) ([]any, error) {
	batch := make([]any, len(rows))
	for index, row := range rows {
		object := make(map[string]json.RawMessage, len(fields))
		for i, value := range row.Values {
			if !value.Valid {
				continue
			}
			field := fields[i]
			if field == "active" || field == "restricted" {
				switch value.String {
				case "1":
					value.String = "true"
				case "0":
					value.String = "false"
				}
			}
			if searchMetadataJSONField(field, kind) {
				object[field] = json.RawMessage(value.String)
			} else {
				raw, _ := json.Marshal(value.String)
				object[field] = raw
			}
		}
		raw, err := json.Marshal(object)
		if err != nil {
			return nil, err
		}
		var item any
		switch kind {
		case "project":
			item = new(domain.Project)
		case "document":
			item = new(domain.Document)
		case "initiative":
			if viewerRole == "guest" {
				continue
			}
			item = new(domain.Initiative)
		case "member":
			item = new(domain.User)
		case "customer":
			if viewerRole == "guest" {
				continue
			}
			item = new(domain.Customer)
		case "release":
			item = new(domain.Release)
		case "view":
			item = new(domain.SavedView)
		}
		if err := json.Unmarshal(raw, item); err != nil {
			return nil, err
		}
		batch[index] = item
	}
	return batch, nil
}

// searchMetadataPageRow is one row of a metadata search page: its record key,
// sort value and output columns.
type searchMetadataPageRow struct {
	Key, Sort string
	Values    []sql.NullString
}

// The list owns the sort values. Fetch only the selected shells, then
// restore list order without retaining decoded fields in the key buffer.
func (s *SQLiteStore) loadSearchMetadataShells(ctx context.Context, workspace, field string, fields []string, rows []searchMetadataPageRow) error {
	keys := make([]string, len(rows))
	for i := range rows {
		keys[i] = rows[i].Key
	}
	clause, args := bindList("record_key", keys)
	page := "SELECT record_key,'' AS sort_value FROM metadata_catalog WHERE workspace_key=? AND field=? AND " + clause
	statement := s.searchMetadataPageSQL(page, "ASC", "metadata_catalog", "summary", fields, len(rows))
	args = append(append([]any{workspace, field}, args...), workspace, field)
	shells, err := s.readSearchMetadataPage(ctx, statement, args, len(fields), 0)
	if err != nil {
		return err
	}
	byKey := make(map[string][]sql.NullString, len(rows))
	for _, shell := range shells {
		byKey[shell.Key] = shell.Values
	}
	for i := range rows {
		rows[i].Values = byKey[rows[i].Key]
		if rows[i].Values == nil {
			return sql.ErrNoRows
		}
	}
	return nil
}

func (s *SQLiteStore) readSearchMetadataPage(ctx context.Context, statement string, args []any, width, room int) ([]searchMetadataPageRow, error) {
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []searchMetadataPageRow
	used := 0
	for rows.Next() {
		row := searchMetadataPageRow{Values: make([]sql.NullString, width)}
		dest := append(make([]any, 0, width+2), &row.Key, &row.Sort)
		for i := range row.Values {
			dest = append(dest, &row.Values[i])
		}
		err := rows.Scan(dest...)
		// SQLite keys and title sort values can vary in size. Count retained
		// strings and row storage before extending a page beyond 64 shells.
		if room > 0 && err == nil {
			used += len(row.Key) + len(row.Sort) + 128 + width*24
			for _, v := range row.Values {
				used += len(v.String)
			}
			if used > room && (width == 0 || len(result) >= 64) {
				err = ErrMetadataWorkBudget
			}
		}
		if err != nil {
			// Keep cancellation active through the end of the result.
			for rows.Next() {
			}
			if drain := rows.Err(); drain != nil {
				if err == ErrMetadataWorkBudget {
					return nil, drain
				}
				return nil, errors.Join(err, drain)
			}
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
