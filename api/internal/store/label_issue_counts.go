package store

import (
	"context"
	"errors"
	"time"
)

// VisibleLabelIssueCounts is the issue term of refreshResourceCounts over a
// viewer projection, read from the issue indexes instead of hydrated issues:
// per label ID, the unarchived issues access reads (nil access: every issue,
// as the unprojected workspace counts them). Each issue counts a label once
// (issue_label_records holds an issue's distinct label IDs) and an empty ID
// never counts. teamIDs, when not nil, further narrows the issues to those
// teams (an API key's selected teams; empty selects none).
func (s *SQLiteStore) VisibleLabelIssueCounts(ctx context.Context, workspace string, access *IssueRecordAccess, teamIDs []string) (map[string]int, error) {
	counts := map[string]int{}
	if teamIDs != nil && len(teamIDs) == 0 {
		return counts, ctx.Err()
	}
	query := IssueRecordQuery{Workspace: workspace, Access: access, TeamIDs: teamIDs}
	if access == nil || issueRecordSQLSnapshot(ctx) {
		counts, err := s.readLabelIssueCounts(ctx, query)
		if err != nil {
			return nil, err
		}
		return s.liveLabelIssueCounts(ctx, workspace, counts)
	}
	// Deleting a label only changes the visibility of its own count. Reuse
	// the physical counts across deletes and check their keys at delivery.
	cache := &s.issueGroupCounts
	generation := cache.generation.Load()
	revision, err := s.cacheRevision(ctx, s.db, workspace, cacheKindIssues)
	if err != nil {
		return nil, err
	}
	cacheQuery := query
	cacheQuery.GroupBy = "physicalLabelIssueCounts"
	if access.Admin {
		cacheQuery.Access = &IssueRecordAccess{WorkspaceID: access.WorkspaceID, Admin: true, ArchivedTeamIDs: access.ArchivedTeamIDs}
	}
	key := issueGroupCountKey(cacheQuery, revision, access.WorkspaceID)
	for attempt := 0; ; attempt++ {
		result := cache.loading.DoChan(string(key[:]), func() (any, error) {
			now := time.Now()
			if groups, ok := cache.get(key, now); ok {
				return groups, nil
			}
			counts, err := s.readLabelIssueCounts(ctx, query)
			if err != nil {
				return nil, err
			}
			groups := make([]IssueRecordGroup, 0, len(counts))
			for id, count := range counts {
				groups = append(groups, IssueRecordGroup{Value: id, Count: int64(count)})
			}
			if len(groups) <= 256 {
				cache.put(key, workspace, groups, now, generation)
			}
			return groups, nil
		})
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case loaded := <-result:
			if loaded.Err != nil {
				// A requesting reader can leave while another still needs the count.
				if attempt == 0 && ctx.Err() == nil && (errors.Is(loaded.Err, context.Canceled) || errors.Is(loaded.Err, context.DeadlineExceeded)) {
					continue
				}
				return nil, loaded.Err
			}
			for _, group := range loaded.Val.([]IssueRecordGroup) {
				counts[group.Value] = int(group.Count)
			}
			return s.liveLabelIssueCounts(ctx, workspace, counts)
		}
	}
}

func (s *SQLiteStore) liveLabelIssueCounts(ctx context.Context, workspace string, counts map[string]int) (map[string]int, error) {
	ids := make([]string, 0, len(counts))
	for id := range counts {
		ids = append(ids, id)
	}
	deleted, err := readIssueLabelTombstones(ctx, s.db, workspace, ids, nil, "")
	if err != nil {
		return nil, err
	}
	for id := range deleted {
		delete(counts, id)
	}
	return counts, ctx.Err()
}

func (s *SQLiteStore) readLabelIssueCounts(ctx context.Context, query IssueRecordQuery) (map[string]int, error) {
	where, args, err := issueRecordWhere(s.dialect, query)
	if err != nil {
		return nil, err
	}
	prefix, prefixArgs := issueAccessCTE(query)
	// Label IDs are grouped exactly, not by a case-insensitive collation.
	label := "l.label_id"
	from := "issue_records i JOIN issue_label_records l ON l.workspace_key=i.workspace_key AND l.issue_id=i.id"
	if s.dialect == "mysql" {
		label = "BINARY l.label_id"
		// Walk the label index in issue order. A workspace-wide count only
		// needs the issue's archived flag and, for scoped reads, its team.
		index := "issue_records_label_cover_idx"
		if len(query.TeamIDs) == 0 && (query.Access == nil || query.Access.Admin && len(query.Access.ArchivedTeamIDs) == 0) {
			index = "issue_records_search_ids_idx"
		}
		from = "issue_label_records l FORCE INDEX (PRIMARY) STRAIGHT_JOIN issue_records i FORCE INDEX (" + index + ") ON i.workspace_key=l.workspace_key AND i.id=l.issue_id"
		where = "l.workspace_key=? AND " + where
		args = append([]any{query.Workspace}, args...)
	}
	rows, err := s.db.QueryContext(ctx, prefix+`SELECT `+label+`,COUNT(*) FROM `+from+` WHERE `+where+` GROUP BY `+label, append(prefixArgs, args...)...)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for rows.Next() {
		var id string
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		if id != "" {
			counts[id] += count
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return counts, ctx.Err()
}
