package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"flow/api/internal/domain"
)

// The payload is decoded only after its access predicate has matched. Both
// identifiers and internal IDs use the same authorized point-read contract.
func (s *SQLiteStore) AuthorizedIssueRecord(ctx context.Context, query IssueRecordQuery, id string) (domain.Issue, error) {
	binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if pinned && binding.workspace == query.Workspace && binding.matches(s, held) && id != "" {
		return s.snapshotIssueDetail(ctx, query, id)
	}
	resolvedID, err := s.authorizedIssueLookupID(ctx, query.Workspace, id)
	if err != nil {
		return domain.Issue{}, err
	}
	if raw, ok := s.cacheGetIssue(ctx, query.Workspace, resolvedID); ok {
		// The access check reads the row's version too: a cached copy is only
		// served while it is the stored version (a read racing an update can
		// put the old record back after the update dropped it).
		if authorizedID, version, err := s.authorizedIssueRecordVersionByID(ctx, query, resolvedID); err == nil && authorizedID != "" {
			issue, err := unmarshalIssueRecord(raw)
			if err == nil && issue.ID == authorizedID && issue.Version == version {
				issues := []domain.Issue{issue}
				if err := s.resolveIssueReferences(ctx, query.Workspace, issues); err != nil {
					return domain.Issue{}, err
				}
				return issues[0], nil
			}
		}
	}
	return s.readAuthorizedIssueRow(ctx, query, resolvedID, true)
}

// A bound issue snapshot never uses the detail cache. Check existence and
// visibility in the same primary-key lookup. A hidden row shadows even a
// visible identifier or alias, so return its ID but never transfer its body.
func (s *SQLiteStore) snapshotIssueDetail(ctx context.Context, query IssueRecordQuery, id string) (domain.Issue, error) {
	where, args, err := issueDetailPredicate(s.dialect, query)
	if err != nil {
		// Keep lookup precedence for an invalid scope and an unknown key.
		if _, lookupErr := s.authorizedIssueLookupID(ctx, query.Workspace, id); lookupErr != nil {
			return domain.Issue{}, lookupErr
		}
		return domain.Issue{}, err
	}
	prefix, prefixArgs := issuePointAccessCTE(query, []string{id})
	statement := prefix + "SELECT i.id,CASE WHEN " + where + " THEN i.data END FROM issue_records i WHERE i.workspace_key=? AND i.id=?"
	args = append(append(prefixArgs, args...), query.Workspace, id)
	var resolved string
	var raw sql.Null[[]byte]
	err = s.db.QueryRowContext(ctx, statement, args...).Scan(&resolved, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		resolved, err = s.issueIdentifierOrAlias(ctx, query.Workspace, id)
		if err != nil {
			return domain.Issue{}, err
		}
	} else if err != nil {
		return domain.Issue{}, err
	} else if resolved == id {
		if !raw.Valid {
			return domain.Issue{}, sql.ErrNoRows
		}
		return s.decodeAuthorizedIssueRow(ctx, query.Workspace, id, raw.V, true)
	}
	// Aliases, identifiers and non-byte-exact collation matches must use
	// the canonical ID for the ancestor walk, as in the unpinned path.
	return s.readAuthorizedIssueRow(ctx, query, resolved, true)
}

// AuthorizedIssueRecordByID reads a canonical mutation target, including
// current permissions, without consulting or populating the detail cache.
// As for AuthorizedIssueRecord, only the workspace and visibility scope
// apply. Callers with collection filters must use QueryIssueRecords.
func (s *SQLiteStore) AuthorizedIssueRecordByID(ctx context.Context, query IssueRecordQuery, id string) (domain.Issue, error) {
	return s.readAuthorizedIssueRow(ctx, query, id, false)
}

func (s *SQLiteStore) readAuthorizedIssueRow(ctx context.Context, query IssueRecordQuery, id string, populateCache bool) (domain.Issue, error) {
	statement, args, err := authorizedIssueByIDStatement(s.dialect, query, id, "i.data")
	if err != nil {
		return domain.Issue{}, err
	}
	var raw []byte
	if err := s.db.QueryRowContext(ctx, statement, args...).Scan(&raw); err != nil {
		return domain.Issue{}, err
	}
	return s.decodeAuthorizedIssueRow(ctx, query.Workspace, id, raw, populateCache)
}

func (s *SQLiteStore) decodeAuthorizedIssueRow(ctx context.Context, workspace, id string, raw []byte, populateCache bool) (domain.Issue, error) {
	issue, err := unmarshalIssueRecord(raw)
	if err != nil {
		return issue, err
	}
	if populateCache {
		s.cacheSetIssue(ctx, workspace, issue.ID, raw)
	} else if issue.ID != id {
		return domain.Issue{}, ErrIssueQuery
	}
	issues := []domain.Issue{issue}
	if err := s.resolveIssueReferences(ctx, workspace, issues); err != nil {
		return domain.Issue{}, err
	}
	return issues[0], nil
}

func (s *SQLiteStore) AuthorizedIssueRecordID(ctx context.Context, query IssueRecordQuery, id string) (string, error) {
	resolvedID, err := s.authorizedIssueLookupID(ctx, query.Workspace, id)
	if err != nil {
		return "", err
	}
	statement, args, err := authorizedIssueByIDStatement(s.dialect, query, resolvedID, "i.id")
	if err != nil {
		return "", err
	}
	var result string
	err = s.db.QueryRowContext(ctx, statement, args...).Scan(&result)
	return result, err
}

func (s *SQLiteStore) authorizedIssueRecordVersionByID(ctx context.Context, query IssueRecordQuery, id string) (string, int64, error) {
	statement, args, err := authorizedIssueByIDStatement(s.dialect, query, id, "i.id,i.version")
	if err != nil {
		return "", 0, err
	}
	var result string
	var version int64
	err = s.db.QueryRowContext(ctx, statement, args...).Scan(&result, &version)
	return result, version, err
}

// authorizedIssueLookupID resolves the three accepted issue references with
// their dedicated indexes before applying the visibility predicate. Keeping
// the permission query on a canonical id avoids a MySQL plan that scans the
// full workspace for the identifier/alias UNION at every detail read.
func (s *SQLiteStore) authorizedIssueLookupID(ctx context.Context, workspace, id string) (string, error) {
	var resolved string
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND id=?`, workspace, id).Scan(&resolved); err == nil {
		return resolved, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return s.issueIdentifierOrAlias(ctx, workspace, id)
}

func (s *SQLiteStore) issueIdentifierOrAlias(ctx context.Context, workspace, id string) (string, error) {
	var resolved string
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND identifier=?`, workspace, strings.ToUpper(id)).Scan(&resolved); err == nil {
		return resolved, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err := s.db.QueryRowContext(ctx, `SELECT issue_id FROM issue_identifier_aliases WHERE workspace_key=? AND identifier=? LIMIT 1`, workspace, strings.ToUpper(id)).Scan(&resolved)
	return resolved, err
}

func issueDetailPredicate(dialect string, query IssueRecordQuery) (string, []any, error) {
	return issueRecordWhere(dialect, IssueRecordQuery{Workspace: query.Workspace, Access: query.Access, AllowedTeamIDs: query.AllowedTeamIDs, Archived: "all"})
}

func authorizedIssueByIDStatement(dialect string, query IssueRecordQuery, id, column string) (string, []any, error) {
	where, args, err := issueDetailPredicate(dialect, query)
	if err != nil {
		return "", nil, err
	}
	prefix, prefixArgs := issuePointAccessCTE(query, []string{id})
	args = append(prefixArgs, args...)
	args = append(args, id)
	return prefix + "SELECT " + column + " FROM issue_records i WHERE " + where + " AND i.id=? LIMIT 1", args, nil
}

func authorizedIssueStatement(dialect string, query IssueRecordQuery, id, column string) (string, []any, error) {
	query = IssueRecordQuery{Workspace: query.Workspace, Access: query.Access, AllowedTeamIDs: query.AllowedTeamIDs, Archived: "all"}
	where, args, err := issueRecordWhere(dialect, query)
	if err != nil {
		return "", nil, err
	}
	prefix, prefixArgs := issueAccessCTE(query)
	args = append(prefixArgs, args...)
	upper := strings.ToUpper(id)
	args = append(args, query.Workspace, id, query.Workspace, upper, query.Workspace, upper, id, upper)
	// An issue that moved to another team keeps answering to its old
	// identifiers. An internal id wins over an identifier, and an issue's
	// current identifier over one another issue had before it moved.
	return prefix + "SELECT " + column + " FROM issue_records i WHERE " + where + " AND i.id IN (SELECT id FROM issue_records WHERE workspace_key=? AND id=? UNION SELECT id FROM issue_records WHERE workspace_key=? AND identifier=? UNION SELECT issue_id FROM issue_identifier_aliases WHERE workspace_key=? AND identifier=?) ORDER BY CASE WHEN i.id=? THEN 0 WHEN i.identifier=? THEN 1 ELSE 2 END LIMIT 1", args, nil
}

// TextIssueRecords returns small current matches. Callers use their original
// point lookup for every miss, including aliases, wide rows and read errors.
func (s *SQLiteStore) TextIssueRecords(ctx context.Context, q IssueRecordQuery, keys []string, identifiers bool) map[string]*domain.Issue {
	if len(keys) < 2 || len(keys) > MetadataRecordBatchMaxKeys || DeliveryWorkspaceID(ctx) != "" {
		return nil
	}
	where, args, err := issueDetailPredicate(s.dialect, q)
	if err != nil {
		return nil
	}
	column := "i.id"
	if identifiers {
		column = "i.identifier"
	}
	selection, values := bindList(column, keys)
	if identifiers {
		selection += " AND NOT EXISTS (SELECT 1 FROM issue_records shadow WHERE shadow.workspace_key=i.workspace_key AND shadow.id=i.identifier)"
	}
	prefix, params := issueSelectedAccessCTE(q, selection, values)
	statement := prefix + "SELECT " + column + ",i.data FROM issue_records i WHERE " + where + " AND " + selection + " AND " + metadataByteLength(s.dialect, "i.data") + "<=?"
	rows, err := queryContentRecords[domain.Issue](ctx, s, statement, append(append(append(params, args...), values...), MetadataRecordPageMaxBytes/len(keys))...)
	if err != nil {
		return nil
	}
	issues := make([]domain.Issue, 0, len(rows))
	found := make(map[string]*domain.Issue, len(rows))
	for key, row := range rows {
		normalizeIssueRecord(&row[0])
		issues = append(issues, row[0])
		found[key] = &issues[len(issues)-1]
	}
	limit := 0
	if !identifiers {
		// Loop instructions can replay mentions individually in order.
		limit = MetadataRecordPageMaxBytes - metadataPageOverhead
	}
	if s.resolveIssueReferencesWithin(ctx, q.Workspace, issues, limit) != nil {
		return nil
	}
	return found
}
