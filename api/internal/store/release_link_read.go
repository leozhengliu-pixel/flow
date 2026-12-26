package store

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"flow/api/internal/domain"
)

// ReleaseLinkRead is available only inside the release write callback.
// Scoped writers use the open transaction, including on a retry.
type ReleaseLinkRead struct {
	projects []domain.Project
	reserve  func(uint64) error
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
		work := &issueHotInputs{store: cmp.Or(s.coldParent, s)}
		defer work.close()
		read.reserve = func(cost uint64) error { return work.reserve(ctx, cost) }
		read.issues = func(q IssueRecordQuery, ids []string) (map[string]bool, error) {
			// Walk up from the linked issues. Walking down reads every issue below any grant.
			return s.visibleIssueRecordIDsFrom(ctx, reader, q, ids, true)
		}
		defer func() { *read = ReleaseLinkRead{} }()
		return mutate(data)
	}
}

// Visible checks only the linked IDs, using the same team and issue policies
// as a paged read. A delegated write needs both principals' decisions.
func (read *ReleaseLinkRead) Visible(data domain.Bootstrap, key *domain.APIKey, requester *domain.Bootstrap, groups ...[]string) (func(string) bool, map[string]bool, error) {
	if read.issues == nil {
		return nil, nil, ErrBoundedMetadataCoverage
	}
	if read.projects != nil {
		data.Projects = read.projects
	}
	projects := MutationProjectVisible(data, key)
	credential := resourceAccessPolicy{key: key}
	var count, cost uint64
	for _, group := range groups {
		count += uint64(len(group))
	}
	if count > 0 {
		if err := read.reserve(count * 32); err != nil { // Combined and reply string headers.
			return nil, nil, err
		}
	}
	var ids []string
	issues := func(view domain.Bootstrap) (map[string]bool, error) {
		access := issueAccessFromPolicy(view, view.Viewer.ID, view.ViewerRole)
		query := IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}
		if count == 0 || access.Admin && len(access.ArchivedTeamIDs) == 0 && !credential.selected() {
			return nil, nil
		}
		if ids == nil {
			ids = slices.Concat(groups...)
			slices.Sort(ids)
			ids = slices.Compact(ids)
			for _, id := range ids {
				cost += 96 + uint64(len(id)) // Per reader, a map entry and its scanned ID.
			}
		}
		if err := read.reserve(cost); err != nil {
			return nil, err
		}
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
	maps.DeleteFunc(visible, func(id string, _ bool) bool { return otherIssues != nil && !otherIssues[id] })
	if visible == nil {
		visible = otherIssues
	}
	return func(id string) bool { return projects(id) && otherProjects(id) }, visible, err
}
