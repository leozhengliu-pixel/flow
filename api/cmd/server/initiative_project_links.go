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
	project.Initiatives = keepUnseenLinks(stored, project.Initiatives, removable, func(id string) bool {
		_, err := initiativeByID(data, id)
		return err == nil
	})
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

// keepUnseenLinks returns the sent list with the stored links that it lacks and
// that the edit may not take away: removable does not name them and their record
// exists. Each keeps its place, so sending a shortened list back unchanged is
// not an edit.
func keepUnseenLinks(stored, sent []string, removable, exists func(string) bool) []string {
	links := slices.Clone(sent)
	for i, id := range stored {
		if !slices.Contains(links, id) && exists(id) && (removable == nil || !removable(id)) {
			links = slices.Insert(links, min(i, len(links)), id)
		}
	}
	return links
}

// answerLinkEdit runs the write of an edit of a project or an initiative (kind,
// id) and answers the request with updated. sent is the edit's list of linked
// records of the other kind, nil when it leaves the links alone.
// removable decides which links the edit may take away. The write commits only
// at the policy epoch of that decision (store.WithExpectedAuthzEpoch); when the
// epoch has moved, the decision is made again and the write runs with the new
// one, three times at most.
func (s *server) answerLinkEdit(w http.ResponseWriter, r *http.Request, kind, id string, sent []string, updated func() any, write func(removable func(string) bool, epoch string) error) {
	for attempt := 1; ; attempt++ {
		removable, epoch, err := s.linkRemovals(r, kind, id, sent)
		if err == nil {
			err = write(removable, epoch)
			if !errors.Is(err, store.ErrResourceAccessChanged) {
				respondMutation(w, err, http.StatusOK, updated())
				return
			}
		}
		if !errors.Is(err, store.ErrResourceAccessChanged) || attempt == 3 {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
}

// linkRemovals decides which links an edit of a project or an initiative may
// take away from it: the ones the caller is shown on the record and whose other
// record the caller may open. It also returns the policy epoch of the decision,
// empty when no link can go. This is the only place that decides about removing
// a link; adding one is decided with the request's authorization
// (projectMutationAllowed).
func (s *server) linkRemovals(r *http.Request, kind, id string, sent []string) (func(string) bool, string, error) {
	if s.authDisabled {
		return func(string) bool { return true }, "", nil
	}
	if sent == nil {
		return func(string) bool { return false }, "", nil
	}
	ids, epoch, err := s.readableLinks(r, kind, id, normalizedStrings(sent))
	if len(ids) == 0 {
		epoch = ""
	}
	return func(id string) bool { return slices.Contains(ids, id) }, epoch, err
}

// readableLinks lists the linked records the caller is shown on the project or
// initiative and may open, without the ones in skip, and returns the policy
// epoch they were read at.
func (s *server) readableLinks(r *http.Request, kind, id string, skip []string) ([]string, string, error) {
	ctx, release := beginIndependentMetadataOutputReads(r.Context())
	defer release()
	access, err := s.store.ResolveAccess(ctx, workspaceKey(r), authUser(r).ID, documentRecordCredential(r))
	if err != nil {
		return nil, "", err
	}
	data, allowed, err := s.store.ResourceReadMetadata(ctx, access, kind, id)
	if err != nil || !allowed {
		return nil, "", err
	}
	var linked []string
	other := "initiatives"
	if kind == "initiatives" {
		other = "projects"
		if initiative, err := initiativeByID(&data, id); err == nil {
			linked = initiative.ProjectIDs
		}
	} else if project, err := fullProjectByID(&data, id); err == nil {
		linked = project.Initiatives
	}
	var ids []string
	for _, id := range linked {
		if slices.Contains(skip, id) {
			continue
		}
		read, err := s.store.BeginResourceAuthorizationRead(ctx, access, other, id)
		if err != nil {
			return nil, "", err
		}
		if read.Allowed {
			ids = append(ids, id)
		}
		read.Close()
	}
	return ids, access.AuthzEpoch, nil
}
