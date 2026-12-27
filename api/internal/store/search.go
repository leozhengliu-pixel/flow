package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

func (s *SQLiteStore) WorkspaceSearchViewer(workspace string) (domain.User, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, ok := s.workspaces[workspace]
	return data.Viewer, ok
}

// SearchResourceSlugs resolves links for the final search page (at most 100
// results). Absent records do not get link targets.
func (s *SQLiteStore) SearchResourceSlugs(ctx context.Context, workspace, field string, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	where, args := bindList("record_key", ids)
	rows, err := s.db.QueryContext(ctx, "SELECT record_key,"+s.jsonText("data", "slugId")+" FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND "+where, append([]any{workspace, field}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byKey := make(map[string]sql.NullString, len(ids))
	for rows.Next() {
		var id string
		var slug sql.NullString
		if err := rows.Scan(&id, &slug); err != nil {
			return nil, err
		}
		byKey[id] = slug
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slugs := make(map[string]string, len(ids))
	for _, id := range ids {
		key := s.searchTextID(id)
		if slug, found := byKey[key]; found {
			switch {
			case !slug.Valid:
				slugs[id] = key
			case slug.String == "":
				slugs[id] = id
			default:
				slugs[id] = slug.String
			}
		}
	}
	return slugs, nil
}

func (s *SQLiteStore) MatchingIssueSearchLabels(ctx context.Context, q IssueRecordQuery, text string) ([]string, error) {
	ctx = s.db.withSQLiteSearchReads(ctx)
	rows, err := s.db.QueryContext(ctx, "SELECT record_key,COALESCE("+s.jsonText("data", "scope")+",'') FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND LOWER("+s.jsonText("data", "name")+") LIKE ? ESCAPE '!' AND COALESCE("+s.jsonText("data", "resourceType")+",'issue')='issue' LIMIT 500", q.Workspace, "%"+escapeIssueLike(strings.ToLower(text))+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id, scope string
		if err := rows.Scan(&id, &scope); err != nil {
			return nil, err
		}
		if scope == "" || scope == "workspace" || (q.Access == nil || q.Access.Admin || slices.Contains(q.Access.VisibleTeamIDs, scope)) && (q.AllowedTeamIDs == nil || slices.Contains(q.AllowedTeamIDs, scope)) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (s *SQLiteStore) SearchRecentIssues(ctx context.Context, q IssueRecordQuery, ids []string) ([]domain.Issue, error) {
	q.Filter = IssueFilter{And: []IssueFilter{q.Filter, {Field: "id", Values: ids}}}
	q.Summary = true
	q.Limit = 100
	page, err := s.QueryIssueRecords(s.db.withSQLiteSearchReads(ctx), q)
	return page.Items, err
}

func (s *SQLiteStore) RecordSearch(ctx context.Context, workspaceID, userID, query string) error {
	// History, not content: a long query is kept cut to its column
	// (VARCHAR(300) on MySQL) on a character boundary, as valid UTF-8.
	query = strings.TrimSpace(TruncateRunes(storableText(query, 4*domain.SearchQueryMaxLength), domain.SearchQueryMaxLength))
	if query == "" {
		return nil
	}
	// Both kinds of erasure lock the account first. Check membership in
	// the insert so a workspace departure is visible after the lock wait.
	return s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		var live int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM auth_users WHERE id=? AND active=1 AND deleted_at IS NULL`+fenceLock(tx, false), userID).Scan(&live)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO search_history(user_id,workspace_id,query,use_count,last_used_at)
			SELECT user_id,workspace_id,?,1,? FROM workspace_memberships WHERE workspace_id=? AND user_id=? AND status='active'
			ON CONFLICT(user_id,workspace_id,query) DO UPDATE SET use_count=search_history.use_count+1,last_used_at=excluded.last_used_at`,
			query, formatStoredTime(time.Now()), workspaceID, userID)
		return err
	})
}

func (s *SQLiteStore) SearchHistory(ctx context.Context, workspaceID, userID string, limit int) ([]domain.SearchHistoryEntry, error) {
	if limit < 1 || limit > 50 {
		limit = 8
	}
	rows, err := s.db.QueryContext(ctx, `SELECT query,use_count,last_used_at FROM search_history WHERE user_id=? AND workspace_id=? ORDER BY last_used_at DESC LIMIT ?`, userID, workspaceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.SearchHistoryEntry{}
	for rows.Next() {
		var item domain.SearchHistoryEntry
		var raw string
		if err := rows.Scan(&item.Query, &item.UseCount, &raw); err != nil {
			return nil, err
		}
		item.LastUsedAt, _ = time.Parse(time.RFC3339Nano, raw)
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *SQLiteStore) ClearSearchHistory(ctx context.Context, workspaceID, userID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM search_history WHERE user_id=? AND workspace_id=?`, userID, workspaceID)
	return err
}

func (s *SQLiteStore) RecordRecent(ctx context.Context, workspaceID, userID, resourceType, resourceID string) error {
	resourceType, resourceID = strings.TrimSpace(resourceType), strings.TrimSpace(resourceID)
	if resourceType == "" || resourceID == "" {
		return nil
	}
	defer telemetry.Begin(ctx, telemetry.RecentUpsert).End()
	const insert = `INSERT INTO recently_viewed(user_id,workspace_id,resource_type,resource_id,last_viewed_at) VALUES(?,?,?,?,?)
		ON CONFLICT(user_id,workspace_id,resource_type,resource_id) DO UPDATE SET last_viewed_at=excluded.last_viewed_at`
	args := []any{userID, workspaceID, resourceType, resourceID, formatStoredTime(time.Now())}
	if auth := writeAuthorityFrom(ctx); auth != nil {
		session, _ := ctx.Value(projectResourceSessionKey{}).(projectResourceSession)
		if auth.workspaceID != workspaceID || auth.actor != userID || session.token == "" {
			return ErrAuthForbidden
		}
		return s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
			err := lockDocumentJournalMode(ctx, tx)
			if err == nil {
				tx.familyDeadline, err = s.lockCommentSession(ctx, tx, auth.workspace, session.token, userID)
			}
			if err == nil {
				_, err = tx.ExecContext(ctx, insert, args...)
			}
			if err != nil {
				return err
			}
			return s.lockWriteAuthority(ctx, tx, auth, authzEpochShared)
		})
	}
	_, err := s.db.ExecContext(ctx, insert, args...)
	return err
}

func (s *SQLiteStore) RecentResources(ctx context.Context, workspaceID, userID string, limit int) ([]domain.RecentResource, error) {
	if limit < 1 || limit > 100 {
		limit = 12
	}
	rows, err := s.db.QueryContext(ctx, `SELECT resource_type,resource_id,last_viewed_at FROM recently_viewed WHERE user_id=? AND workspace_id=? ORDER BY last_viewed_at DESC LIMIT ?`, userID, workspaceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.RecentResource{}
	for rows.Next() {
		var item domain.RecentResource
		var raw string
		if err := rows.Scan(&item.ResourceType, &item.ResourceID, &raw); err != nil {
			return nil, err
		}
		item.LastViewedAt, _ = time.Parse(time.RFC3339Nano, raw)
		result = append(result, item)
	}
	return result, rows.Err()
}
