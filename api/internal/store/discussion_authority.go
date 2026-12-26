package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"flow/api/internal/domain"
)

// ProjectIssuePolicy is data, the policy IssueQueryAccess returns, without the
// teams its viewer cannot see. The issue rules take every team they find for
// one the viewer sees, as after IssueWriteAuthorizationRead's own projection.
func ProjectIssuePolicy(data domain.Bootstrap) domain.Bootstrap {
	data.Teams, data.TeamSettings = slices.Clone(data.Teams), maps.Clone(data.TeamSettings)
	visible := visibleTeamSet(&data, data.Viewer.ID, data.ViewerRole)
	filterBootstrapTeams(&data, viewerTeamScope(data, visible, data.Viewer.ID, data.ViewerRole), data.ViewerRole == "guest")
	maps.DeleteFunc(data.TeamSettings, func(id string, _ domain.TeamSettings) bool { return !visible[id] })
	data.TeamMembers = slices.DeleteFunc(slices.Clone(data.TeamMembers), func(member domain.TeamMember) bool { return !visible[member.TeamID] })
	return data
}

// DiscussionAuthority reads, in ctx's snapshot, the records that decide whether
// a viewer may write to an issue's discussion: the issue followed by its
// ancestors, whose shares it inherits, and the author of commentID. An issue
// outside query's access has no records, and a missing comment no author.
func (s *SQLiteStore) DiscussionAuthority(ctx context.Context, query IssueRecordQuery, issueID, commentID string) (issues []domain.Issue, author string, err error) {
	visible, err := s.visibleIssueRecordIDs(ctx, query, []string{issueID}, true)
	if err != nil || !visible[issueID] {
		return nil, "", err
	}
	seen := map[string]bool{}
	for id := issueID; id != "" && !seen[id] && len(seen) < 64; {
		seen[id] = true
		var raw []byte
		if err := s.db.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, query.Workspace, id).Scan(&raw); errors.Is(err, sql.ErrNoRows) && id != issueID {
			break
		} else if err != nil {
			return nil, "", err
		}
		var issue domain.Issue
		if err := unmarshalMetadataRecord(raw, &issue); err != nil {
			return nil, "", err
		}
		issues, id = append(issues, issue), ""
		if issue.ParentID != nil {
			id = *issue.ParentID
		}
	}
	if commentID == "" {
		return issues, "", nil
	}
	var raw []byte
	err = s.db.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, query.Workspace, issueID, commentID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return issues, "", nil
	}
	var comment domain.Comment
	if err == nil {
		err = unmarshalMetadataRecord(raw, &comment)
	}
	return issues, comment.User.ID, err
}
