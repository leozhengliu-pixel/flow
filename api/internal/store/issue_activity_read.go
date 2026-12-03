package store

import "context"

// IssueViewerActivity reads only the viewer's activity on an authorized issue page.
func (s *SQLiteStore) IssueViewerActivity(ctx context.Context, workspace, viewerID string, issueIDs []string) (map[string]string, error) {
	result := make(map[string]string)
	var reader metadataReader = s.db
	if read, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && read.database == s.db && read.workspace == workspace {
		reader = read.reader
	}
	for start := 0; viewerID != "" && start < len(issueIDs); start += 500 {
		if err := readIssueViewerActivity(ctx, reader, workspace, viewerID, issueIDs[start:min(start+500, len(issueIDs))], result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func readIssueViewerActivity(ctx context.Context, reader metadataReader, workspace, viewerID string, ids []string, result map[string]string) error {
	clause, values := bindList("issue_id", ids)
	rows, err := reader.QueryContext(ctx, "SELECT issue_id,last_at FROM issue_actor_records WHERE workspace_key=? AND user_id=? AND "+clause, append([]any{workspace, viewerID}, values...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, at string
		if err := rows.Scan(&id, &at); err != nil {
			return err
		}
		result[id] = at
	}
	return rows.Err()
}
