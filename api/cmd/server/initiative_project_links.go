package main

import (
	"errors"
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// linkProjectInitiatives stores the initiative links of a created or edited
// project on both records. Who may open an initiative follows from the
// initiative's own project list, so a link written only to the project would
// not count for its readers.
//
// project.Initiatives is the list the caller sent and stored the project's
// list before the edit. A stored link that is missing from the sent list goes
// away only when removable names it: a caller who is not shown a link cannot
// send it back, and it stays on both records. Links the edit does not change
// are left as they are.
func linkProjectInitiatives(data *domain.Bootstrap, project *domain.Project, stored []string, removable func(string) bool) {
	next, hidden := make([]string, 0, len(stored)+len(project.Initiatives)), false
	for _, id := range stored {
		if !slices.Contains(project.Initiatives, id) {
			if _, err := initiativeByID(data, id); err != nil || removable != nil && removable(id) {
				continue
			}
			hidden = true
		}
		next = appendUnique(next, id)
	}
	if hidden {
		// Keep the stored order, so sending a shortened list back unchanged
		// is not an edit.
		for _, id := range project.Initiatives {
			next = appendUnique(next, id)
		}
		project.Initiatives = next
	}
	for i := range data.Initiatives {
		initiative := &data.Initiatives[i]
		linked := slices.Contains(project.Initiatives, initiative.ID)
		if linked == slices.Contains(stored, initiative.ID) || linked == slices.Contains(initiative.ProjectIDs, project.ID) {
			continue
		}
		// The list may be shared with the installed workspace.
		ids := slices.Clone(initiative.ProjectIDs)
		if linked {
			initiative.ProjectIDs = append(ids, project.ID)
		} else {
			initiative.ProjectIDs = removeString(ids, project.ID)
		}
	}
}

// answerProjectEdit runs the write of a project edit and answers the request.
// sent is the edit's initiative list, nil when it leaves the links alone.
// removable decides which links the edit may take away. The write commits only
// at the policy epoch of that decision (store.WithExpectedAuthzEpoch); when the
// epoch has moved, the decision is made again and the write runs with the new
// one, three times at most.
func (s *server) answerProjectEdit(w http.ResponseWriter, r *http.Request, id string, sent []string, updated *domain.Project, write func(removable func(string) bool, epoch string) error) {
	for attempt := 1; ; attempt++ {
		removable, epoch, err := s.projectInitiativeRemovals(r, id, sent)
		if err == nil {
			err = write(removable, epoch)
			if !errors.Is(err, store.ErrResourceAccessChanged) {
				respondMutation(w, err, http.StatusOK, *updated)
				return
			}
		}
		if !errors.Is(err, store.ErrResourceAccessChanged) || attempt == 3 {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
}

// projectInitiativeRemovals decides which initiative links an edit of the
// project may take away from it: the ones the caller is shown on the project
// and whose initiative the caller may open. It also returns the policy epoch
// of the decision, empty when no link can go. This is the only place that
// decides about removing a link through the project; adding one is decided with
// the request's authorization (projectMutationAllowed).
func (s *server) projectInitiativeRemovals(r *http.Request, projectID string, sent []string) (func(string) bool, string, error) {
	if s.authDisabled {
		return func(string) bool { return true }, "", nil
	}
	if sent == nil {
		return func(string) bool { return false }, "", nil
	}
	ids, epoch, err := s.readableProjectInitiatives(r, projectID, normalizedStrings(sent))
	if len(ids) == 0 {
		epoch = ""
	}
	return func(id string) bool { return slices.Contains(ids, id) }, epoch, err
}

// readableProjectInitiatives lists the initiatives the caller is shown on the
// project and may open, without the ones in skip, and returns the policy epoch
// they were read at.
func (s *server) readableProjectInitiatives(r *http.Request, projectID string, skip []string) ([]string, string, error) {
	ctx, release := beginIndependentMetadataOutputReads(r.Context())
	defer release()
	access, err := s.store.ResolveAccess(ctx, workspaceKey(r), authUser(r).ID, documentRecordCredential(r))
	if err != nil {
		return nil, "", err
	}
	data, allowed, err := s.store.ResourceReadMetadata(ctx, access, "projects", projectID)
	if err != nil || !allowed {
		return nil, "", err
	}
	var ids []string
	for _, project := range data.Projects {
		if project.ID != projectID {
			continue
		}
		for _, id := range project.Initiatives {
			if slices.Contains(skip, id) {
				continue
			}
			read, err := s.store.BeginResourceAuthorizationRead(ctx, access, "initiatives", id)
			if err != nil {
				return nil, "", err
			}
			if read.Allowed {
				ids = append(ids, id)
			}
			read.Close()
		}
	}
	return ids, access.AuthzEpoch, nil
}
