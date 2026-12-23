package main

import (
	"net/http"
	"slices"

	"flow/api/internal/domain"
)

// answerInitiativeEdit is answerLinkEdit for an edit of an initiative, which can
// also change its contributing teams. The caller cannot know that a shortened
// list leaves out a team that it is not shown, so only the teams it is shown
// may go away.
//
// The answer names the teams and projects that reading the initiative shows the
// caller, and the ones the caller has just linked: a client that keeps the
// answer sends them with its next edit.
func (s *server) answerInitiativeEdit(w http.ResponseWriter, r *http.Request, id string, input domain.InitiativeMutationInput, updated *domain.Initiative, write func(removable func(string) bool, epoch string) error) {
	var projects []string
	if input.ProjectIDs != nil {
		projects = normalizedStrings(*input.ProjectIDs)
	}
	var links linkChanges
	s.answerLinkWrite(w, r, http.StatusOK, func() any {
		initiative := *updated
		if !s.authDisabled {
			initiative.ContributingTeamIDs = keepStrings(initiative.ContributingTeamIDs, links.access.TeamContentAllowed)
			initiative.ProjectIDs = keepStrings(initiative.ProjectIDs, func(id string) bool {
				return slices.Contains(links.shown, id) || slices.Contains(projects, id)
			})
		}
		return initiative
	}, func() (func(string) bool, string, error) {
		if s.authDisabled {
			return func(string) bool { return true }, "", nil
		}
		var err error
		if links, err = s.changedLinks(r, "initiatives", id, projects); err != nil {
			return nil, "", err
		}
		epoch := links.epoch
		if input.ContributingTeamIDs == nil && len(links.removed) == 0 {
			epoch = "" // Nothing depends on the caller's access.
		}
		return func(id string) bool {
			return slices.Contains(links.removed, id) || input.ContributingTeamIDs != nil && links.access.TeamContentAllowed(id)
		}, epoch, nil
	}, write)
}
