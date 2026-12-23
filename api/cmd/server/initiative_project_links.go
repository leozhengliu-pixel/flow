package main

import (
	"context"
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

// undecidedLink reports whether a project edit adds a link that its access
// decision did not name. The link was stored when the access was decided, so
// it counted as unchanged, and another edit has removed it since. Such a
// removal need not move the policy epoch. A nil function allows any link.
func undecidedLink(stored, sent []string, may func(string) bool) bool {
	return may != nil && slices.ContainsFunc(sent, func(id string) bool { return !slices.Contains(stored, id) && !may(id) })
}

// linkRefusal is the answer to an edit whose links the caller may not change.
type linkRefusal string

func (e linkRefusal) Error() string { return string(e) }

const (
	linkRefusedByRole   linkRefusal = "Your workspace role cannot perform this action"
	linkRefusedByAccess linkRefusal = "You don't have permission to perform this action"
)

// answerLinkEdit runs the write of an edit of a project or an initiative (kind,
// id) and answers the request with updated. sent is the edit's list of linked
// records of the other kind, nil when it leaves the links alone.
func (s *server) answerLinkEdit(w http.ResponseWriter, r *http.Request, kind, id string, sent []string, updated func() any, write func(removable func(string) bool, epoch string) error) {
	s.answerLinkWrite(w, r, http.StatusOK, updated, func() (func(string) bool, string, error) {
		return s.linkRemovals(r, kind, id, sent)
	}, write)
}

func projectForTeams(project domain.Project, shown func(string) bool) domain.Project {
	project.TeamIDs = slices.DeleteFunc(slices.Clone(project.TeamIDs), func(id string) bool { return !shown(id) })
	return project
}

// answerProjectEdit is answerLinkEdit for an edit of a project, which can also
// change the project's teams. The answer names the teams that the caller is
// shown on the project: a client that keeps the answer sends them with its next
// edit.
func (s *server) answerProjectEdit(w http.ResponseWriter, r *http.Request, id string, input domain.ProjectMutationInput, updated *domain.Project, write func(removable func(string) bool, epoch string) error) {
	shown := func(string) bool { return true }
	s.answerLinkWrite(w, r, http.StatusOK, func() any {
		return projectForTeams(*updated, shown)
	}, func() (func(string) bool, string, error) {
		removable, epoch, err := s.linkRemovals(r, "projects", id, input.Initiatives)
		if err != nil || s.authDisabled {
			return removable, epoch, err
		}
		access, err := s.store.ResolveAccess(r.Context(), workspaceKey(r), authUser(r).ID, documentRecordCredential(r))
		if input.TeamIDs == nil && input.Initiatives == nil && errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrResourceAccessChanged) {
			// Nothing in this edit depends on the access: an internal call may
			// name no person or workspace. The answer then names no team.
			shown = func(string) bool { return false }
			return removable, epoch, nil
		}
		if err != nil {
			return nil, "", err
		}
		shown = access.TeamContentAllowed
		if input.TeamIDs == nil {
			return removable, epoch, nil
		}
		if epoch != "" && epoch != access.AuthzEpoch {
			return nil, "", store.ErrResourceAccessChanged
		}
		// The caller cannot know that a shortened list leaves out a team that
		// it is not shown.
		return func(id string) bool { return shown(id) || removable(id) }, access.AuthzEpoch, nil
	}, write)
}

// answerLinkWrite runs a write that can change links and answers the request
// with written. decide names the links the write may change and the policy epoch
// of that decision. The write commits only at this epoch
// (store.WithExpectedAuthzEpoch); when the epoch has moved, the decision is made
// again and the write runs with the new one, three times at most.
func (s *server) answerLinkWrite(w http.ResponseWriter, r *http.Request, success int, written func() any, decide func() (func(string) bool, string, error), write func(may func(string) bool, epoch string) error) {
	for attempt := 1; ; attempt++ {
		may, epoch, err := decide()
		if err == nil {
			err = write(may, epoch)
			if !errors.Is(err, store.ErrResourceAccessChanged) {
				respondMutation(w, err, success, written())
				return
			}
		}
		var refused linkRefusal
		if errors.As(err, &refused) {
			writeError(w, http.StatusForbidden, refused.Error())
			return
		}
		if errors.Is(err, store.ErrDatabaseUnavailable) || store.IsDatabaseConnectionError(err) {
			respondMutation(w, err, success, nil) // The answer of the write.
			return
		}
		if !errors.Is(err, store.ErrResourceAccessChanged) || attempt == 3 {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
}

// linkRemovals decides about the links an edit of a project or an initiative
// changes. It returns the ones the edit may change: the ones it may take away,
// which the caller is shown on the record and whose other record the caller may
// open, and the ones a project edit adds. The policy epoch of the decision is
// empty when nothing depends on it.
//
// A project edit that adds or takes away a link also edits the initiative, and
// is refused when the caller may not do that.
func (s *server) linkRemovals(r *http.Request, kind, id string, sent []string) (func(string) bool, string, error) {
	if s.authDisabled {
		return func(string) bool { return true }, "", nil
	}
	if sent == nil || id == "" && len(sent) == 0 {
		return func(string) bool { return false }, "", nil
	}
	links, err := s.changedLinks(r, kind, id, normalizedStrings(sent))
	if err == nil && len(links.denied) != 0 {
		err = linkRefusedByAccess
	}
	// The links that a project edit sends back count as unchanged only while
	// they are stored.
	if len(links.removed) == 0 && (kind == "initiatives" || len(sent) == 0) {
		links.epoch = ""
	}
	return func(id string) bool { return slices.Contains(links.removed, id) || slices.Contains(links.added, id) }, links.epoch, err
}

// newProjectLinks decides which initiatives a new project may join, as
// linkRemovals does for an edit. The ones that only its template names are left
// out when the caller may not edit them.
func (s *server) newProjectLinks(r *http.Request, input domain.ProjectMutationInput) (func(string) bool, string, error) {
	if s.authDisabled || input.TemplateID == "" || len(input.Initiatives) != 0 {
		return s.linkRemovals(r, "projects", "", input.Initiatives)
	}
	ctx, release := beginIndependentMetadataOutputReads(r.Context())
	defer release()
	access, err := s.store.ResolveAccess(ctx, workspaceKey(r), authUser(r).ID, documentRecordCredential(r))
	if err != nil {
		return nil, "", err
	}
	named, err := s.store.ProjectTemplateInitiatives(ctx, access, input.TemplateID)
	if err != nil {
		return nil, "", err
	}
	links, err := s.changedLinks(r, "projects", "", normalizedStrings(named))
	var refused linkRefusal
	if errors.As(err, &refused) {
		err = nil
	}
	if len(links.added) == 0 {
		links.epoch = ""
	}
	return func(id string) bool { return slices.Contains(links.added, id) }, links.epoch, err
}

// linkChanges are the links that a list sent for a record changes, at a policy
// epoch: the ones it adds, the ones it adds to a record the caller may not
// open, and the ones it may take away.
type linkChanges struct {
	added, denied, removed []string
	epoch                  string
}

// changedLinks compares the sent list with the links the caller is shown on the
// project or initiative; a new project has no id and no links. It fails with
// linkRefusedByRole or linkRefusedByAccess when a project's links change and the
// caller may not edit initiatives. What an initiative edit adds is decided with
// the request's authorization.
func (s *server) changedLinks(r *http.Request, kind, id string, sent []string) (linkChanges, error) {
	ctx, release := beginIndependentMetadataOutputReads(r.Context())
	defer release()
	access, err := s.store.ResolveAccess(ctx, workspaceKey(r), authUser(r).ID, documentRecordCredential(r))
	if err != nil {
		return linkChanges{}, err
	}
	changes := linkChanges{epoch: access.AuthzEpoch}
	var linked []string
	if id != "" {
		data, allowed, err := s.store.ResourceReadMetadata(ctx, access, kind, id)
		if err != nil {
			return linkChanges{}, err
		}
		if initiative, err := initiativeByID(&data, id); allowed && kind == "initiatives" && err == nil {
			linked = initiative.ProjectIDs
		}
		if project, err := fullProjectByID(&data, id); allowed && kind == "projects" && err == nil {
			linked = project.Initiatives
		}
	}
	other := "initiatives"
	if kind == "initiatives" {
		other = "projects"
	}
	// open splits the records of the other kind by whether the caller may open them.
	open := func(ids, skip []string) (allowed, denied []string, err error) {
		for _, id := range ids {
			if slices.Contains(skip, id) {
				continue
			}
			read, err := s.store.BeginResourceAuthorizationRead(ctx, access, other, id)
			if err != nil {
				return nil, nil, err
			}
			if read.Allowed {
				allowed = append(allowed, id)
			} else {
				denied = append(denied, id)
			}
			read.Close()
		}
		return allowed, denied, nil
	}
	if changes.removed, _, err = open(linked, sent); err != nil {
		return linkChanges{}, err
	}
	if kind == "initiatives" {
		return changes, nil
	}
	if changes.added, changes.denied, err = open(sent, linked); err != nil {
		return linkChanges{}, err
	}
	if len(changes.added)+len(changes.denied)+len(changes.removed) != 0 {
		if err := s.checkInitiativeEdit(ctx, r, access); err != nil {
			return linkChanges{}, err
		}
	}
	return changes, nil
}

// checkInitiativeEdit applies the conditions of an initiative edit that do not
// depend on the initiative: the credential's scope and the workspace setting.
// When an application acts for a person, the person's role counts.
func (s *server) checkInitiativeEdit(ctx context.Context, r *http.Request, access store.AccessContext) error {
	if key := documentRecordCredential(r); key != nil && key.Actor == "app" && !apiKeyHasScope(*key, "initiative:write") {
		return linkRefusedByAccess
	}
	permission, err := s.store.InitiativePermission(ctx, access)
	if err != nil {
		return err
	}
	role := access.ViewerRole()
	if auth, ok := r.Context().Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization); ok && auth.actor.AuthorizationUserID != "" {
		requester, err := s.store.ResolveAccess(ctx, workspaceKey(r), auth.actor.AuthorizationUserID, nil)
		if err != nil {
			return err
		}
		if requester.AuthzEpoch != access.AuthzEpoch {
			return store.ErrResourceAccessChanged
		}
		role = requester.ViewerRole()
	}
	if !workspacePermissionAllows(domain.WorkspaceSettings{InitiativePermission: permission}, "initiative", role) {
		return linkRefusedByRole
	}
	return nil
}
