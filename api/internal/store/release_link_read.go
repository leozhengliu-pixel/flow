package store

import (
	"context"

	"flow/api/internal/domain"
)

// ReleaseLinkRead is available only inside the release write callback.
// Scoped writers use the open transaction, including on a retry.
type ReleaseLinkRead struct {
	projects []domain.Project
	issues   func(IssueRecordQuery, []string) (map[string]bool, error)
}

type releaseLinkReadKey struct{}

func WithReleaseLinkRead(ctx context.Context) (context.Context, *ReleaseLinkRead) {
	read := &ReleaseLinkRead{}
	return context.WithValue(ctx, releaseLinkReadKey{}, read), read
}

func (s *SQLiteStore) releaseLinkCallback(ctx context.Context, reader metadataReader, mutate func(*domain.Bootstrap) (string, error)) func(*domain.Bootstrap) (string, error) {
	read, _ := ctx.Value(releaseLinkReadKey{}).(*ReleaseLinkRead)
	if read == nil {
		return mutate
	}
	return func(data *domain.Bootstrap) (string, error) {
		read.issues = func(q IssueRecordQuery, ids []string) (map[string]bool, error) {
			return s.visibleIssueRecordIDsFrom(ctx, reader, q, ids, false)
		}
		defer func() { *read = ReleaseLinkRead{} }()
		return mutate(data)
	}
}

// Visible checks only the linked IDs, using the same team and issue policies
// as a paged read. A delegated write needs both principals' decisions.
func (read *ReleaseLinkRead) Visible(data domain.Bootstrap, key *domain.APIKey, requester *domain.Bootstrap, ids []string) (func(string) bool, map[string]bool, error) {
	if read.issues == nil {
		return nil, nil, ErrBoundedMetadataCoverage
	}
	if read.projects != nil {
		data.Projects = read.projects
	}
	projects := MutationProjectVisible(data, key)
	credential := resourceAccessPolicy{key: key}
	issues := func(view domain.Bootstrap) (map[string]bool, error) {
		access := issueAccessFromPolicy(view, view.Viewer.ID, view.ViewerRole)
		query := IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}
		if credential.selected() {
			query.AllowedTeamIDs = append([]string{}, key.TeamIDs...)
		}
		return read.issues(query, ids)
	}
	visible, err := issues(mutationViewer(data))
	if err != nil || requester == nil {
		return projects, visible, err
	}
	data.Viewer, data.ViewerRole, data.TeamMembers = requester.Viewer, requester.ViewerRole, requester.TeamMembers
	otherProjects := projectLinkVisibility(data, key)
	otherIssues, err := issues(data)
	for id := range visible {
		if !otherIssues[id] {
			delete(visible, id)
		}
	}
	return func(id string) bool { return projects(id) && otherProjects(id) }, visible, err
}
