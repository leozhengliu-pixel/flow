package main

import (
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// answerInitiativeEdit is answerLinkEdit for an edit of an initiative, which can
// also change its contributing teams. The caller cannot know that a shortened
// list leaves out a team that it is not shown, so only the teams it is shown
// may go away. The answer names the same teams: a client that keeps the answer
// sends them with its next edit.
func (s *server) answerInitiativeEdit(w http.ResponseWriter, r *http.Request, id string, input domain.InitiativeMutationInput, updated *domain.Initiative, write func(removable func(string) bool, epoch string) error) {
	var projects []string
	if input.ProjectIDs != nil {
		projects = append([]string{}, *input.ProjectIDs...)
	}
	shown := func(string) bool { return true }
	s.answerLinkWrite(w, r, http.StatusOK, func() any {
		initiative := *updated
		initiative.ContributingTeamIDs = slices.DeleteFunc(slices.Clone(initiative.ContributingTeamIDs), func(id string) bool { return !shown(id) })
		return initiative
	}, func() (func(string) bool, string, error) {
		removable, epoch, err := s.linkRemovals(r, "initiatives", id, projects)
		if err != nil || s.authDisabled {
			return removable, epoch, err
		}
		access, err := s.store.ResolveAccess(r.Context(), workspaceKey(r), authUser(r).ID, documentRecordCredential(r))
		if err != nil {
			return nil, "", err
		}
		shown = access.TeamContentAllowed
		if input.ContributingTeamIDs == nil {
			return removable, epoch, nil
		}
		if epoch != "" && epoch != access.AuthzEpoch {
			return nil, "", store.ErrResourceAccessChanged
		}
		return func(id string) bool { return shown(id) || removable(id) }, access.AuthzEpoch, nil
	}, write)
}
