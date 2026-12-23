package main

import (
	"net/http"
	"slices"

	"flow/api/internal/domain"
)

// answerInitiativeEdit is answerLinkEdit for an edit of an initiative, which can
// also change its contributing teams and its parents. The caller cannot know
// that a shortened list leaves out a team or a parent that it is not shown, so
// only the ones it is shown may go away.
//
// The answer names the teams, projects and parents that reading the initiative
// shows the caller, and the ones the caller has just linked: a client that keeps
// the answer sends them with its next edit.
func (s *server) answerInitiativeEdit(w http.ResponseWriter, r *http.Request, id string, input domain.InitiativeMutationInput, updated *domain.Initiative, write func(removable func(string) bool, epoch string) error) {
	var projects, parents []string
	if input.ProjectIDs != nil {
		projects = normalizedStrings(*input.ProjectIDs)
	}
	if input.ParentInitiativeIDs != nil {
		parents = normalizedStrings(*input.ParentInitiativeIDs)
	}
	var links linkChanges
	s.answerLinkWrite(w, r, http.StatusOK, func() any {
		initiative := *updated
		if !s.authDisabled {
			initiative.ContributingTeamIDs = keepStrings(initiative.ContributingTeamIDs, links.access.TeamContentAllowed)
			initiative.ProjectIDs = keepStrings(initiative.ProjectIDs, func(id string) bool {
				return slices.Contains(links.shown, id) || slices.Contains(projects, id)
			})
			initiative.ParentInitiativeIDs = keepStrings(initiative.ParentInitiativeIDs, func(id string) bool {
				return slices.Contains(links.parents, id) || slices.Contains(parents, id)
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
		if input.ContributingTeamIDs == nil && parents == nil && len(links.removed) == 0 {
			epoch = "" // Nothing depends on the caller's access.
		}
		return func(id string) bool {
			return slices.Contains(links.removed, id) ||
				input.ContributingTeamIDs != nil && links.access.TeamContentAllowed(id) ||
				parents != nil && slices.Contains(links.parents, id)
		}, epoch, nil
	}, write)
}
