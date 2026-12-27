package main

import (
	"context"
	"database/sql"
	"encoding/json"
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
			if len(initiative.ProjectIDs) > 0 && !slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return slices.Contains(initiative.ProjectIDs, p.ID) }) {
				initiative.ProjectIDs = []string{}
			}
		}
	}
}

// Trash is keyed by entry ID. Resume each project lookup where the last one stopped.
func projectTrashLookup(trash []domain.TrashEntry) func(string) *domain.TrashEntry {
	found := map[string]*domain.TrashEntry{}
	return func(id string) *domain.TrashEntry {
		for ; len(trash) > 0 && found[id] == nil; trash = trash[1:] {
			if entry := &trash[0]; entry.ResourceType == "project" && found[entry.ResourceID] == nil {
				found[entry.ResourceID] = entry
			}
		}
		return found[id]
	}
}

// Keep reciprocal links in the trash only alongside a live project. An
// initiative with no live projects keeps its ordinary workspace visibility.
func initiativeProjectLinks(data *domain.Bootstrap, initiative string, stored, sent []string, removable func(string) bool) []string {
	live := func(id string) bool {
		_, err := fullProjectByID(data, id)
		return err == nil
	}
	if len(sent) == 0 && !slices.ContainsFunc(stored, func(id string) bool { return live(id) && !removable(id) }) {
		return sent
	}
	trashed := projectTrashLookup(data.Trash)
	return keepUnseenLinks(stored, sent, func(id string) bool {
		return live(id) && removable(id)
	}, func(id string) bool {
		if live(id) {
			return true
		}
		entry := trashed(id)
		var deleted deletedProjectPayload
		return entry != nil && json.Unmarshal(entry.Payload, &deleted) == nil &&
			deleted.Project.ID == id && slices.Contains(deleted.Project.Initiatives, initiative)
	})
}

// keepUnseenLinks returns the sent list with the stored links that it lacks and
// that the edit may not take away: removable does not name them and their record
// exists. A nil exists keeps links even while their targets are in the trash.
// Each keeps its place, so sending a shortened list back unchanged is not an edit.
func keepUnseenLinks(stored, sent []string, removable, exists func(string) bool) []string {
	links := slices.Clone(sent)
	for i, id := range stored {
		if !slices.Contains(links, id) && (exists == nil || exists(id)) && (removable == nil || !removable(id)) {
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

// recordEdit is what the caller's access decides about an edit of a project or an
// initiative (kind, id): links are the linked records of the other kind that it
// sends, nil when it leaves them alone, and teams and parents tell whether it
// sends the record's teams and an initiative's parents.
type recordEdit struct {
	kind, id       string
	links          []string
	teams, parents bool
}

// namesNobody reports whether an internal call names no person or no workspace,
// so that no access can be resolved for it.
func namesNobody(r *http.Request) bool { return authUser(r).ID == "" || workspaceKey(r) == "" }

// answerRecordEdit runs the write of an edit and answers the request with
// answer. The caller cannot know that a shortened list leaves out a team, a
// link or a parent that it is not shown, so only the ones it is shown may go
// away. answer leaves out what the caller is not shown: a client that keeps the
// answer sends it with its next edit. It is given what was decided before the
// write, which counts for the answer only when the write was bound to its epoch.
func (s *server) answerRecordEdit(w http.ResponseWriter, r *http.Request, edit recordEdit, answer func(links linkChanges) any, write func(may func(string) bool, epoch string) error) {
	var links linkChanges
	s.answerLinkWrite(w, r, http.StatusOK, func() any { return answer(links) }, func() (func(string) bool, string, error) {
		if s.authDisabled {
			return func(string) bool { return true }, "", nil
		}
		links = linkChanges{}
		if edit.links == nil && !edit.teams && !edit.parents {
			// Only whether the caller still has an access counts, unless an
			// internal call names no person or workspace.
			if !namesNobody(r) {
				ctx, release := beginIndependentMetadataOutputReads(r.Context())
				defer release()
				var err error
				if links.views, err = s.editViews(ctx, r, nil); err != nil {
					return nil, "", err
				}
			}
			return func(string) bool { return false }, "", nil
		}
		var err error
		if links, err = s.changedLinks(r, edit.kind, edit.id, edit.links); err != nil {
			return nil, "", err
		}
		epoch := links.epoch
		// The links that a project edit sends back count as unchanged only while
		// they are stored.
		sendsLinks := edit.kind == "projects" && len(edit.links) != 0
		if !edit.teams && !edit.parents && !sendsLinks && len(links.removed) == 0 {
			epoch = "" // Nothing depends on the caller's access.
		} else if !sameEpoch(links.views) {
			return nil, "", store.ErrResourceAccessChanged
		}
		links.bound = epoch != ""
		return func(id string) bool {
			return slices.Contains(links.removed, id) || slices.Contains(links.added, id) ||
				edit.teams && links.showsTeam(id) ||
				edit.parents && slices.Contains(links.parents, id)
		}, epoch, nil
	}, write)
}

// answerProjectEdit is answerRecordEdit for an edit of a project. Its answer
// names the teams, initiatives and dependencies that reading the project shows
// the caller.
func (s *server) answerProjectEdit(w http.ResponseWriter, r *http.Request, id string, input domain.ProjectMutationInput, updated *domain.Project, write func(may func(string) bool, epoch string) error) {
	edit := recordEdit{kind: "projects", id: id, teams: input.TeamIDs != nil}
	if input.Initiatives != nil {
		edit.links = normalizedStrings(input.Initiatives)
	}
	s.answerRecordEdit(w, r, edit, func(links linkChanges) any {
		if s.authDisabled {
			return *updated
		}
		return s.shownProject(r, links, *updated)
	}, write)
}

// shownProject returns an edited project with the teams, initiatives and
// dependencies that reading the project now shows the caller. Only a credential
// limits the initiatives.
func (s *server) shownProject(r *http.Request, links linkChanges, project domain.Project) any {
	limited := len(project.DependencyIDs) != 0 || len(project.Initiatives) != 0 && documentRecordCredential(r) != nil
	if links.bound && !limited {
		project.TeamIDs = keepStrings(project.TeamIDs, links.showsTeam)
		return project
	}
	if namesNobody(r) {
		return projectWithoutLinks{Project: project}
	}
	var initiatives, dependencies []string
	views, err := s.readAfterEdit(r, links.views, func(ctx context.Context, views []store.AccessContext) error {
		initiatives, dependencies = project.Initiatives, project.DependencyIDs
		if !limited {
			return nil
		}
		for _, view := range views {
			shown, err := s.store.AuthorizedProjectRecord(ctx, view, project.ID)
			if err != nil {
				return err
			}
			initiatives = commonStrings(initiatives, shown.Initiatives)
			dependencies = commonStrings(dependencies, shown.DependencyIDs)
		}
		return nil
	})
	if err != nil {
		answer := projectWithoutLinks{Project: project}
		if links.bound {
			teams := keepStrings(project.TeamIDs, links.showsTeam)
			answer.TeamIDs = &teams
		}
		return answer
	}
	project.TeamIDs = keepStrings(project.TeamIDs, linkChanges{views: views}.showsTeam)
	project.Initiatives, project.DependencyIDs = initiatives, dependencies
	return project
}

// projectWithoutLinks answers a stored edit whose links could not be read again,
// or are no longer shown to the caller. It leaves the lists out: an empty list
// would say that the project has no links.
type projectWithoutLinks struct {
	domain.Project
	TeamIDs       *[]string `json:"teamIds,omitempty"`
	Initiatives   *[]string `json:"initiatives,omitempty"`
	DependencyIDs *[]string `json:"dependencyIds,omitempty"`
}

// projectAnswer returns project without the lists that the answer of its edit
// leaves out. An empty list would come back as the removal of every link.
func projectAnswer(answer any, project domain.Project) any {
	fields, _ := answer.(map[string]any)
	named := func(field string, list *[]string) *[]string {
		if _, ok := fields[field]; ok {
			return list
		}
		return nil
	}
	lists := projectWithoutLinks{
		Project:       project,
		TeamIDs:       named("teamIds", &project.TeamIDs),
		Initiatives:   named("initiatives", &project.Initiatives),
		DependencyIDs: named("dependencyIds", &project.DependencyIDs),
	}
	if lists.TeamIDs != nil && lists.Initiatives != nil && lists.DependencyIDs != nil {
		return project
	}
	return lists
}

// answerInitiativeEdit is answerRecordEdit for an edit of an initiative. Its
// answer names the teams, projects and parents that reading the initiative shows
// the caller, and the ones the caller has just linked.
func (s *server) answerInitiativeEdit(w http.ResponseWriter, r *http.Request, id string, input domain.InitiativeMutationInput, updated *domain.Initiative, write func(may func(string) bool, epoch string) error) {
	edit := recordEdit{kind: "initiatives", id: id, teams: input.ContributingTeamIDs != nil, parents: input.ParentInitiativeIDs != nil}
	if input.ProjectIDs != nil {
		edit.links = normalizedStrings(*input.ProjectIDs)
	}
	var parents []string
	if edit.parents {
		parents = normalizedStrings(*input.ParentInitiativeIDs)
	}
	s.answerRecordEdit(w, r, edit, func(links linkChanges) any {
		if s.authDisabled {
			return *updated
		}
		initiative := *updated
		// Adding a parent does not move the policy epoch. One that is neither
		// shown nor sent is hidden from the caller, or somebody else added it
		// before the write; only a new read tells which.
		unknownParent := slices.ContainsFunc(initiative.ParentInitiativeIDs, func(id string) bool {
			return !slices.Contains(links.parents, id) && !slices.Contains(parents, id)
		})
		if !links.bound || unknownParent {
			if namesNobody(r) {
				return initiativeWithoutLinks{Initiative: initiative}
			}
			var err error
			links.views, err = s.readAfterEdit(r, links.views, func(ctx context.Context, views []store.AccessContext) error {
				links.shown, links.parents = initiative.ProjectIDs, initiative.ParentInitiativeIDs
				for _, view := range views {
					shown, err := s.store.AuthorizedInitiativeRecord(ctx, view, id)
					if err != nil {
						return err
					}
					links.shown, links.parents = commonStrings(links.shown, shown.ProjectIDs), commonStrings(links.parents, shown.ParentInitiativeIDs)
				}
				return nil
			})
			if errors.Is(err, sql.ErrNoRows) {
				// A key may edit an initiative that it cannot read. Its answer
				// names the visible teams and what the edit itself sent.
				teams := keepStrings(initiative.ContributingTeamIDs, links.showsTeam)
				answer := initiativeWithoutLinks{Initiative: initiative, ContributingTeamIDs: &teams}
				if edit.links != nil {
					sent := commonStrings(initiative.ProjectIDs, edit.links)
					answer.ProjectIDs = &sent
				}
				return answer
			}
			if err != nil {
				return initiativeWithoutLinks{Initiative: initiative}
			}
		}
		initiative.ContributingTeamIDs = keepStrings(initiative.ContributingTeamIDs, links.showsTeam)
		initiative.ProjectIDs = keepStrings(initiative.ProjectIDs, func(id string) bool {
			return slices.Contains(links.shown, id) || slices.Contains(edit.links, id)
		})
		initiative.ParentInitiativeIDs = keepStrings(initiative.ParentInitiativeIDs, func(id string) bool {
			return slices.Contains(links.parents, id) || slices.Contains(parents, id)
		})
		return initiative
	}, write)
}

// initiativeWithoutLinks is projectWithoutLinks for an initiative.
type initiativeWithoutLinks struct {
	domain.Initiative
	ContributingTeamIDs *[]string `json:"contributingTeamIds,omitempty"`
	ProjectIDs          *[]string `json:"projectIds,omitempty"`
	ParentInitiativeIDs *[]string `json:"parentInitiativeIds,omitempty"`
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
			if err == nil {
				respondMutation(w, nil, success, written())
				return
			}
			if !errors.Is(err, store.ErrResourceAccessChanged) || store.MayHaveCommitted(err) {
				respondMutation(w, err, success, nil)
				return
			}
			if success == http.StatusCreated {
				markCreateReceiptRefused(w)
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

// newProjectLinks decides which initiatives a new project may join. Creating a
// project with a link also edits the initiative, and is refused when the caller
// may not do that. The initiatives that only its template names are left out
// instead. The policy epoch of the decision is empty when nothing depends on it.
func (s *server) newProjectLinks(r *http.Request, input domain.ProjectMutationInput) (func(string) bool, string, error) {
	if s.authDisabled {
		return func(string) bool { return true }, "", nil
	}
	named, templated := input.Initiatives, input.TemplateID != "" && len(input.Initiatives) == 0
	if templated {
		ctx, release := beginIndependentMetadataOutputReads(r.Context())
		defer release()
		access, err := s.store.ResolveAccess(ctx, workspaceKey(r), authUser(r).ID, documentRecordCredential(r))
		if err != nil {
			return nil, "", err
		}
		if named, err = s.store.ProjectTemplateInitiatives(ctx, access, input.TemplateID); err != nil {
			return nil, "", err
		}
	}
	if len(named) == 0 {
		return func(string) bool { return false }, "", nil
	}
	links, err := s.changedLinks(r, "projects", "", normalizedStrings(named))
	var refused linkRefusal
	if templated && errors.As(err, &refused) {
		err = nil
	}
	if len(links.added) == 0 {
		links.epoch = ""
	}
	return func(id string) bool { return slices.Contains(links.added, id) }, links.epoch, err
}

// linkChanges are the links that a list sent for a record changes, at a policy
// epoch: the ones it adds and the ones it may take away. shown are the stored
// links that reading the record shows the caller, whose access is views, and
// parents an initiative's parents that it shows. bound tells that the write
// committed at the epoch.
type linkChanges struct {
	added, removed, shown, parents []string
	epoch                          string
	bound                          bool
	views                          []store.AccessContext
}

// showsTeam reports whether the caller is shown the content of a team.
func (c linkChanges) showsTeam(id string) bool {
	return len(c.views) != 0 && !slices.ContainsFunc(c.views, func(view store.AccessContext) bool { return !view.TeamContentAllowed(id) })
}

// sameEpoch reports whether the accesses belong to one state of the policy, so
// that a write can be bound to it.
func sameEpoch(views []store.AccessContext) bool {
	return !slices.ContainsFunc(views, func(view store.AccessContext) bool { return view.AuthzEpoch != views[0].AuthzEpoch })
}

// commonStrings returns the values that the other list has too.
func commonStrings(values, other []string) []string {
	return keepStrings(values, func(value string) bool { return slices.Contains(other, value) })
}

// changedLinks compares the sent list with the links the caller is shown on the
// project or initiative; a new project has no id and no links. A nil list
// changes no link, and a project is not read for it. changedLinks fails with
// linkRefusedByRole or linkRefusedByAccess when a project's links change and the
// caller may not edit initiatives, and with linkRefusedByAccess when the caller
// may not open an initiative that the list adds; the links that it may add are
// returned with this refusal. What an initiative edit adds is decided with the
// request's authorization.
func (s *server) changedLinks(r *http.Request, kind, id string, sent []string) (linkChanges, error) {
	ctx, release := beginIndependentMetadataOutputReads(r.Context())
	defer release()
	views, err := s.editViews(ctx, r, nil)
	if err != nil {
		return linkChanges{}, err
	}
	changes := linkChanges{epoch: views[0].AuthzEpoch, views: views}
	if kind == "projects" && sent == nil {
		return changes, nil
	}
	var linked []string
	for i, view := range views {
		if id == "" {
			break
		}
		data, allowed, err := s.store.ResourceReadMetadata(ctx, view, kind, id)
		if err != nil {
			return linkChanges{}, err
		}
		var links, parents []string
		if initiative, err := initiativeByID(&data, id); allowed && kind == "initiatives" && err == nil {
			links, parents = initiative.ProjectIDs, initiative.ParentInitiativeIDs
		}
		if project, err := fullProjectByID(&data, id); allowed && kind == "projects" && err == nil {
			links = project.Initiatives
		}
		if i == 0 {
			linked, changes.parents = links, parents
		} else {
			linked, changes.parents = commonStrings(linked, links), commonStrings(changes.parents, parents)
		}
	}
	if changes.shown = linked; sent == nil {
		return changes, nil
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
			opens := true
			for _, view := range views {
				read, err := s.store.BeginResourceAuthorizationRead(ctx, view, other, id)
				if err != nil {
					return nil, nil, err
				}
				opens = opens && read.Allowed
				read.Close()
			}
			if opens {
				allowed = append(allowed, id)
			} else {
				denied = append(denied, id)
			}
		}
		return allowed, denied, nil
	}
	if changes.removed, _, err = open(linked, sent); err != nil {
		return linkChanges{}, err
	}
	if kind == "initiatives" {
		return changes, nil
	}
	var denied []string
	if changes.added, denied, err = open(sent, linked); err != nil {
		return linkChanges{}, err
	}
	if len(changes.added)+len(denied)+len(changes.removed) != 0 {
		if err := s.checkInitiativeEdit(ctx, r, views); err != nil {
			return linkChanges{}, err
		}
	}
	if len(denied) != 0 {
		return changes, linkRefusedByAccess
	}
	return changes, nil
}

// checkInitiativeEdit applies the conditions of an initiative edit that do not
// depend on the initiative: the credential's scope and the workspace setting.
// When an application acts for a person, the person's role counts.
func (s *server) checkInitiativeEdit(ctx context.Context, r *http.Request, views []store.AccessContext) error {
	if key := documentRecordCredential(r); key != nil && key.Actor == "app" && !apiKeyHasScope(*key, "initiative:write") {
		return linkRefusedByAccess
	}
	permission, err := s.store.InitiativePermission(ctx, views[0])
	if err != nil {
		return err
	}
	if !sameEpoch(views) {
		return store.ErrResourceAccessChanged
	}
	if !workspacePermissionAllows(domain.WorkspaceSettings{InitiativePermission: permission}, "initiative", views[len(views)-1].ViewerRole()) {
		return linkRefusedByRole
	}
	return nil
}
