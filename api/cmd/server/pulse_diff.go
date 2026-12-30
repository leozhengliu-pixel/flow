package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func optionalDate(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func userName(user *domain.User) (string, string) {
	if user == nil {
		return "", ""
	}
	return user.ID, firstNonEmpty(user.DisplayName, user.Name)
}

// projectPulseSnapshot captures a project's state for the update being
// posted. Milestone progress comes from one grouped count over the project's
// indexed issue rows; no issue documents are read.
func (s *server) projectPulseSnapshot(ctx context.Context, workspace string, project domain.Project, now time.Time) *domain.PulseSnapshot {
	priority := project.Priority
	snapshot := &domain.PulseSnapshot{CapturedAt: now, StatusID: project.Status.ID, Status: project.Status.Name, Priority: &priority, PriorityLabel: project.PriorityLabel, StartDate: optionalDate(project.StartDate), TargetDate: optionalDate(project.TargetDate)}
	snapshot.LeadID, snapshot.Lead = userName(project.Lead)
	summary, err := s.store.QueryIssueRecordSummary(ctx, store.IssueRecordQuery{Workspace: workspace, ProjectIDs: []string{project.ID}})
	if err != nil {
		return snapshot
	}
	progress := 0.0
	if summary.Total > 0 {
		progress = float64(summary.Completed) / float64(summary.Total)
	}
	snapshot.Progress = &progress
	for _, milestone := range store.ChildrenOf(&project).Milestones() {
		totals := summary.Milestones[milestone.ID]
		value := 0.0
		if totals.Total > 0 {
			value = float64(totals.Completed) / float64(totals.Total)
		}
		snapshot.Milestones = append(snapshot.Milestones, domain.PulseMilestoneSnapshot{ID: milestone.ID, Name: milestone.Name, Progress: value, Total: totals.Total, Completed: totals.Completed, TargetDate: optionalDate(milestone.TargetDate)})
	}
	return snapshot
}

func initiativePulseSnapshot(data *domain.Bootstrap, initiative domain.Initiative, now time.Time) *domain.PulseSnapshot {
	snapshot := &domain.PulseSnapshot{CapturedAt: now, Status: initiative.Status, StatusID: initiative.Status, TargetDate: optionalDate(initiative.TargetDate), Projects: []domain.PulseRef{}}
	snapshot.LeadID, snapshot.Lead = userName(initiative.Owner)
	// Projects linked from either side: the initiative's list or a project's
	// initiatives (PATCH /api/projects/{id} {initiatives}).
	ids := slices.Clone(initiative.ProjectIDs)
	for _, project := range data.Projects {
		if slices.Contains(project.Initiatives, initiative.ID) && !slices.Contains(ids, project.ID) {
			ids = append(ids, project.ID)
		}
	}
	for _, id := range ids {
		name := id
		if project, err := fullProjectByID(data, id); err == nil {
			name = project.Name
		}
		snapshot.Projects = append(snapshot.Projects, domain.PulseRef{ID: id, Name: name})
	}
	children := []domain.PulseRef{}
	for child, parents := range domain.InitiativeParents(&domain.Bootstrap{Initiatives: data.Initiatives, InitiativeRelations: data.InitiativeRelations}) {
		if slices.Contains(parents, initiative.ID) {
			name := child
			for _, item := range data.Initiatives {
				if item.ID == child {
					name = item.Name
				}
			}
			children = append(children, domain.PulseRef{ID: child, Name: name})
		}
	}
	slices.SortFunc(children, func(a, b domain.PulseRef) int { return strings.Compare(a.ID, b.ID) })
	snapshot.Initiatives = &children
	return snapshot
}

func pulseChange(from, to, fromID, toID string) *domain.PulseValueChange {
	if fromID == toID && from == to {
		return nil
	}
	return &domain.PulseValueChange{From: from, To: to, FromID: fromID, ToID: toID}
}

// pulseDiffBetween compares the previous update's snapshot with the new one.
// It returns nil when there is no previous snapshot or nothing changed.
func pulseDiffBetween(previous, next *domain.PulseSnapshot) *domain.PulseDiff {
	if previous == nil || next == nil {
		return nil
	}
	diff := domain.PulseDiff{}
	diff.Status = pulseChange(previous.Status, next.Status, previous.StatusID, next.StatusID)
	if previous.Priority != nil && next.Priority != nil && *previous.Priority != *next.Priority {
		diff.Priority = &domain.PulseValueChange{From: previous.PriorityLabel, To: next.PriorityLabel, FromID: strconv.Itoa(*previous.Priority), ToID: strconv.Itoa(*next.Priority)}
	}
	diff.Lead = pulseChange(previous.Lead, next.Lead, previous.LeadID, next.LeadID)
	if diff.Lead != nil && previous.LeadID == next.LeadID {
		diff.Lead = nil // only the display name changed
	}
	diff.StartDate = pulseChange(previous.StartDate, next.StartDate, "", "")
	diff.TargetDate = pulseChange(previous.TargetDate, next.TargetDate, "", "")
	before := map[string]domain.PulseMilestoneSnapshot{}
	for _, milestone := range previous.Milestones {
		before[milestone.ID] = milestone
	}
	for _, milestone := range next.Milestones {
		old, existed := before[milestone.ID]
		change := domain.PulseMilestoneChange{ID: milestone.ID, Name: milestone.Name, To: milestone.Progress, Completed: milestone.Progress >= 1, TargetDate: milestone.TargetDate}
		if !existed {
			change.Added = true
			diff.Milestones = append(diff.Milestones, change)
		} else if old.Progress != milestone.Progress {
			from := old.Progress
			change.From = &from
			diff.Milestones = append(diff.Milestones, change)
		}
	}
	if previous.Progress != nil && next.Progress != nil && (*previous.Progress != *next.Progress || len(diff.Milestones) > 0) {
		diff.ProgressSince = &domain.PulseProgressChange{Date: previous.CapturedAt, From: *previous.Progress, To: *next.Progress}
	}
	// Initiative snapshots always record their project list, but an empty
	// list is omitted when stored: a nil previous list there means none.
	if next.Projects != nil && (previous.Projects != nil || previous.Milestones == nil && previous.Progress == nil) {
		diff.Projects = pulseRefChange(previous.Projects, next.Projects)
	}
	if previous.Initiatives != nil && next.Initiatives != nil {
		diff.Initiatives = pulseRefChange(*previous.Initiatives, *next.Initiatives)
	}
	if diff.Empty() {
		return nil
	}
	return &diff
}

// pulseRefChange lists the references added and removed between two sets,
// or nil when they hold the same ids.
func pulseRefChange(previous, next []domain.PulseRef) *domain.PulseProjectsChange {
	change := domain.PulseProjectsChange{Added: []domain.PulseRef{}, Removed: []domain.PulseRef{}}
	for _, item := range next {
		if !slices.ContainsFunc(previous, func(other domain.PulseRef) bool { return other.ID == item.ID }) {
			change.Added = append(change.Added, item)
		}
	}
	for _, item := range previous {
		if !slices.ContainsFunc(next, func(other domain.PulseRef) bool { return other.ID == item.ID }) {
			change.Removed = append(change.Removed, item)
		}
	}
	if len(change.Added) == 0 && len(change.Removed) == 0 {
		return nil
	}
	return &change
}

// A local post can set health even when an import has a later date.
// Only edits to the first post set health. For older histories without
// a matching timestamp, keep the first of the newest updates.
func pulseHealthSource(updated time.Time, edited *time.Time, count int, created func(int) time.Time) int {
	if edited != nil && edited.Equal(updated) {
		return 0
	}
	newest := 0
	for i := range count {
		if created(i).Equal(updated) {
			return i
		}
		if created(i).After(created(newest)) {
			newest = i
		}
	}
	return newest
}

func sortProjectUpdates(updates []domain.ProjectUpdate) {
	slices.SortStableFunc(updates, func(a, b domain.ProjectUpdate) int { return b.CreatedAt.Compare(a.CreatedAt) })
}

func sortInitiativeUpdates(updates []domain.InitiativeUpdate) {
	slices.SortStableFunc(updates, func(a, b domain.InitiativeUpdate) int { return b.CreatedAt.Compare(a.CreatedAt) })
}

// latestProjectSnapshot is the snapshot of the newest update that has one.
func latestProjectSnapshot(updates []domain.ProjectUpdate) *domain.PulseSnapshot {
	for _, update := range updates {
		if update.Snapshot != nil {
			return update.Snapshot
		}
	}
	return nil
}

func latestInitiativeSnapshot(updates []domain.InitiativeUpdate) *domain.PulseSnapshot {
	for _, update := range updates {
		if update.Snapshot != nil {
			return update.Snapshot
		}
	}
	return nil
}

func pulseProjectIn(snapshot *store.PulseFeedSnapshot, id string) *domain.Project {
	for index := range snapshot.Projects {
		if snapshot.Projects[index].ID == id {
			return &snapshot.Projects[index]
		}
	}
	return nil
}

func pulseInitiativeIn(snapshot *store.PulseFeedSnapshot, id string) *domain.Initiative {
	for index := range snapshot.Initiatives {
		if snapshot.Initiatives[index].ID == id {
			return &snapshot.Initiatives[index]
		}
	}
	return nil
}

// projectUpdateDiffPreview returns the diff the next project update would
// record, for the composer. It reads the shared snapshot without copying it.
func (s *server) projectUpdateDiffPreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	access, ok := s.beginResourceSubview(w, r, "projects", id)
	if !ok {
		return
	}
	read, ok := s.pulseSourceRead(w, r)
	if !ok {
		return
	}
	defer read.Close()
	snapshot := read.Snapshot
	project := pulseProjectIn(snapshot, id)
	if project == nil {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	previous, err := read.LoadLatestSnapshot(r.Context(), "project", id)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	next := s.projectPulseSnapshot(r.Context(), snapshot.Workspace.URLKey, *project, time.Now().UTC())
	if s.finishResourceSubview(w, r, access) {
		writeJSON(w, http.StatusOK, map[string]any{"diff": pulseDiffBetween(previous, next), "snapshot": next})
	}
}

// pulseReferences filters both sides of a comparison against today's sources.
// The stored snapshot and the update shared with other readers stay intact.
type pulseReferences struct {
	project, initiative func(string) bool
	selected            bool
}

func (rules *pulseRules) comparisonReferences(r *http.Request, viewer pulseViewer) pulseReferences {
	key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	selected := apiKeyTeamRestrictionSelected(key)
	canReadInitiatives := key.Actor != "app" || apiKeyHasScope(key, "initiative:read") || apiKeyHasScope(key, "initiative:write")
	if workspaceAdminRole(viewer.Role) && !selected && canReadInitiatives {
		return pulseReferences{}
	}
	project := func(id string) bool {
		item := rules.projects[id]
		return rules.projectVisible(viewer, item) && (!selected || len(item.TeamIDs) > 0)
	}
	initiative := func(id string) bool {
		item := rules.initiatives[id]
		return canReadInitiatives && rules.initiativeVisible(viewer, item) && (!selected || slices.ContainsFunc(item.ProjectIDs, project))
	}
	return pulseReferences{project, initiative, selected}
}

func (refs pulseReferences) redact(diff *domain.PulseDiff) *domain.PulseDiff {
	if refs.project == nil {
		return diff
	}
	return redactPulseReferences(diff, refs.project, refs.initiative, refs.selected)
}

// Use the policy already checked for this subview. In-process requests
// without a resource handoff share the request's issue policy.
func (s *server) initiativeReferences(r *http.Request, snapshot *store.PulseFeedSnapshot, access store.AccessContext) (pulseReferences, error) {
	viewer := pulseViewer{Role: access.ViewerRole(), Visible: map[string]bool{}}
	if access.WorkspaceID != "" {
		for _, team := range snapshot.Teams {
			viewer.Visible[team.ID] = access.TeamContentAllowed(team.ID)
		}
	} else {
		data, _, err := s.requestIssueQueryAccess(r)
		if err != nil {
			return pulseReferences{}, err
		}
		viewer = requestPulseViewer(r, snapshot, data.Viewer.ID, data.ViewerRole, data.TeamMembers)
	}
	return newPulseRules(snapshot).comparisonReferences(r, viewer), nil
}

func (s *server) initiativeUpdateDiffPreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	access, ok := s.beginResourceSubview(w, r, "initiatives", id)
	if !ok {
		return
	}
	read, ok := s.pulseSourceRead(w, r)
	if !ok {
		return
	}
	defer read.Close()
	snapshot := read.Snapshot
	initiative := pulseInitiativeIn(snapshot, id)
	if initiative == nil {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	previous, err := read.LoadLatestSnapshot(r.Context(), "initiative", id)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	next := initiativePulseSnapshot(&domain.Bootstrap{Projects: snapshot.Projects, Initiatives: snapshot.Initiatives, InitiativeRelations: snapshot.InitiativeRelations}, *initiative, time.Now().UTC())
	refs, err := s.initiativeReferences(r, snapshot, access)
	if err != nil {
		pulseHistoryReferenceError(w, err)
		return
	}
	diff := refs.redact(pulseDiffBetween(previous, next))
	if refs.project != nil {
		next.Projects = slices.DeleteFunc(next.Projects, func(ref domain.PulseRef) bool { return !refs.project(ref.ID) })
		*next.Initiatives = slices.DeleteFunc(*next.Initiatives, func(ref domain.PulseRef) bool { return !refs.initiative(ref.ID) })
	}
	if s.finishResourceSubview(w, r, access) {
		writeJSON(w, http.StatusOK, map[string]any{"diff": diff, "snapshot": next})
	}
}

func (s *server) pulseSourceRead(w http.ResponseWriter, r *http.Request) (*store.PulseRead, bool) {
	read, found, err := s.store.BeginPulseRead(r.Context(), workspaceKey(r), !s.store.BoundedMetadataEnabled())
	if err != nil {
		if s.retryBrowserRead(w, r, err, nil) {
			return nil, false
		}
		issueRecordsError(w, err)
		return nil, false
	}
	if !found {
		writeError(w, http.StatusNotFound, "workspace not found")
		return nil, false
	}
	return read, true
}

func pulseHistoryReferenceError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrAuthForbidden) {
		writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
	} else {
		writeAPIStoreFailure(w, err, "Could not load workspace data")
	}
}

func (s *server) pulseHistoryReferenceRead(w http.ResponseWriter, r *http.Request) (*store.NotificationVisibilityRead, bool) {
	if workspaceKey(r) == "" {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Select a workspace with the X-Workspace-Key header (API keys and OAuth tokens select it automatically)")
		return nil, false
	}
	key := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	access, err := s.store.ResolveAccess(r.Context(), workspaceKey(r), authUser(r).ID, &key)
	var read *store.NotificationVisibilityRead
	if err == nil {
		read, err = s.store.BeginNotificationVisibilityRead(r.Context(), access)
	}
	if err != nil {
		pulseHistoryReferenceError(w, err)
		return nil, false
	}
	return read, true
}

func redactPulseHistoryReferences(reference func(string, string) (bool, error), snapshot *store.PulseFeedSnapshot, diff *domain.PulseDiff, partial bool) (*domain.PulseDiff, error) {
	var err error
	visible := func(kind, id string) bool {
		if err != nil {
			return false
		}
		if reference == nil {
			if kind == "project" {
				return pulseProjectIn(snapshot, id) != nil
			}
			return pulseInitiativeIn(snapshot, id) != nil
		}
		var allowed bool
		allowed, err = reference(kind, id)
		return allowed
	}
	result := redactPulseReferences(diff, func(id string) bool { return visible("project", id) }, func(id string) bool { return visible("initiative", id) }, partial)
	return result, err
}

// listProjectUpdates serves a project's updates (newest first) for paged
// clients, which no longer receive updates in the workspace bootstrap.
func (s *server) listProjectUpdates(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() && !s.authDisabled {
		s.listSelectedProjectUpdates(w, r)
		return
	}
	id := r.PathValue("id")
	access, ok := s.beginResourceSubview(w, r, "projects", id)
	if !ok {
		return
	}
	read, ok := s.pulseSourceRead(w, r)
	if !ok {
		return
	}
	defer read.Close()
	snapshot := read.Snapshot
	if pulseProjectIn(snapshot, id) == nil {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	if err := read.LoadUpdates(r.Context(), "project", id, nil); err != nil {
		issueRecordsError(w, err)
		return
	}
	updates := append([]domain.ProjectUpdate{}, snapshot.ProjectUpdates[id]...)
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		if s.store.BoundedMetadataEnabled() {
			var references *store.NotificationVisibilityRead
			var reference func(string, string) (bool, error)
			referenceSnapshot := snapshot
			if s.authDisabled {
				current, found := s.pulseSourceRead(w, r)
				if !found {
					return
				}
				defer current.Close()
				referenceSnapshot = current.Snapshot
			} else {
				references, ok = s.pulseHistoryReferenceRead(w, r)
				if !ok {
					return
				}
				defer references.Close()
				reference = references.ReferenceVisible
			}
			partial := slices.ContainsFunc(pulseProjectIn(snapshot, id).TeamIDs, func(id string) bool { return !slices.Contains(key.TeamIDs, id) })
			for i := range updates {
				var err error
				updates[i].Diff, err = redactPulseHistoryReferences(reference, referenceSnapshot, updates[i].Diff, partial)
				if err != nil {
					pulseHistoryReferenceError(w, err)
					return
				}
				store.RedactUserTeams(&updates[i].User, func(id string) bool { return slices.Contains(key.TeamIDs, id) })
			}
			if references != nil {
				if err := references.FinishReferences(); err != nil {
					pulseHistoryReferenceError(w, err)
					return
				}
			}
		} else {
			data, ok := s.publicMetadata(w, r)
			if !ok {
				return
			}
			partial := slices.ContainsFunc(pulseProjectIn(snapshot, id).TeamIDs, func(id string) bool { return !slices.Contains(key.TeamIDs, id) })
			for i := range updates {
				updates[i].Diff = redactPulseReferences(updates[i].Diff, func(id string) bool { return resourceExists(&data, "project", id) }, func(id string) bool { return resourceExists(&data, "initiative", id) }, partial)
				store.RedactUserTeams(&updates[i].User, func(id string) bool { return slices.Contains(key.TeamIDs, id) })
			}
		}
	}
	for index := range updates {
		updates[index].Snapshot = nil
	}
	if r.URL.Query().Get("window") == "1" {
		s.scaleUpdatePage(w, r, "projects", updates, func(w http.ResponseWriter) bool {
			return s.finishResourceSubview(w, r, access)
		})
		return
	}
	if s.finishResourceSubview(w, r, access) {
		writeJSON(w, http.StatusOK, updates)
	}
}

// listSelectedProjectUpdates is listProjectUpdates with bounded metadata. It
// opens the installed Pulse source without the workspace's teams, settings,
// projects, initiatives, subscriptions or saved views, reads the selected
// project's ID and teams, and decodes the project's updates without their
// snapshots, which no listing returns. A windowed client's page streams the
// history once into the continuation binding and encodes only the page's
// updates. Selected-key reference and actor redaction is unchanged.
func (s *server) listSelectedProjectUpdates(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	point := projectPointReadFor(r)
	var read *store.PulseRead
	var access store.AccessContext
	var err error
	found := true
	if point != nil {
		read, err = point.authority.BeginProjectUpdates(ctx)
	} else {
		var ok bool
		access, ok = s.beginResourceSubview(w, r, "projects", id)
		if !ok {
			return
		}
		read, found, err = s.store.BeginPulseSourceRead(ctx, workspaceKey(r))
	}
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	defer read.Close()
	if err := read.LoadProjectHeader(ctx, id); err != nil {
		issueRecordsError(w, err)
		return
	}
	project := pulseProjectIn(read.Snapshot, id)
	if project == nil {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	key, selected := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	selected = selected && apiKeyTeamRestrictionSelected(key)
	partial := selected && slices.ContainsFunc(project.TeamIDs, func(id string) bool { return !slices.Contains(key.TeamIDs, id) })
	var references *store.NotificationVisibilityRead
	var reference func(string, string) (bool, error)
	if selected {
		if point != nil {
			reference = func(kind, id string) (bool, error) {
				return point.authority.ProjectUpdateReferenceVisible(ctx, kind, id)
			}
		} else {
			var ok bool
			if references, ok = s.pulseHistoryReferenceRead(w, r); !ok {
				return
			}
			reference = references.ReferenceVisible
		}
	}
	defer func() {
		if references != nil {
			references.Close()
		}
	}()
	redact := func(update *domain.ProjectUpdate) error {
		var err error
		update.Diff, err = redactPulseHistoryReferences(reference, read.Snapshot, update.Diff, partial)
		if err != nil {
			return err
		}
		store.RedactUserTeams(&update.User, func(id string) bool { return slices.Contains(key.TeamIDs, id) })
		return nil
	}
	finish := func(w http.ResponseWriter) bool {
		if references != nil {
			if err := references.FinishReferences(); err != nil {
				pulseHistoryReferenceError(w, err)
				return false
			}
		}
		if point == nil {
			return s.finishResourceSubview(w, r, access)
		}
		if !s.validateIssueRead(w, r, func() { read.Close(); point.authority.Close() }) {
			return false
		}
		if err := s.validatePointAuthorization(r, point.authority); err != nil {
			issueRecordsErrorFor(w, r, err)
			return false
		}
		return true
	}
	if r.URL.Query().Get("window") != "1" {
		updates := []domain.ProjectUpdate{}
		if err := read.VisitUpdateBodies(ctx, "project", id, nil, false, func(_ int, value any) error {
			updates = append(updates, value.(domain.ProjectUpdate))
			return nil
		}); err != nil {
			issueRecordsError(w, err)
			return
		}
		if selected {
			for index := range updates {
				if err := redact(&updates[index]); err != nil {
					pulseHistoryReferenceError(w, err)
					return
				}
			}
		}
		if !finish(w) {
			return
		}
		writeJSON(w, http.StatusOK, updates)
		return
	}
	records := func(want func(int) bool, visit func(int, scaleUpdateRecord) error) error {
		var visitErr error
		err := read.VisitUpdateBodies(ctx, "project", id, want, true, func(index int, value any) error {
			update := value.(domain.ProjectUpdate)
			if selected {
				if err := redact(&update); err != nil {
					pulseHistoryReferenceError(w, err)
					return errScaleUpdateWritten
				}
			}
			visitErr = visit(index, scaleUpdateRecord{update.ID, update})
			return visitErr
		})
		if err != nil && err != visitErr && !errors.Is(err, errScaleUpdateWritten) {
			issueRecordsError(w, err)
			return errScaleUpdateWritten
		}
		return err
	}
	s.scaleUpdateWindow(w, r, "projects", records, finish)
}

func (s *server) listInitiativeUpdates(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	access, ok := s.beginResourceSubview(w, r, "initiatives", id)
	if !ok {
		return
	}
	id = authorizedInitiativeID(r, access, id)
	read, ok := s.pulseSourceRead(w, r)
	if !ok {
		return
	}
	defer read.Close()
	snapshot := read.Snapshot
	if pulseInitiativeIn(snapshot, id) == nil {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	if err := read.LoadUpdates(r.Context(), "initiative", id, nil); err != nil {
		issueRecordsError(w, err)
		return
	}
	updates := append([]domain.InitiativeUpdate{}, snapshot.InitiativeUpdates[id]...)
	refs, err := s.initiativeReferences(r, snapshot, access)
	if err != nil {
		pulseHistoryReferenceError(w, err)
		return
	}
	teams, selected := requestKeyTeams(r)
	for i := range updates {
		updates[i].Snapshot = nil
		updates[i].Diff = refs.redact(updates[i].Diff)
		if selected {
			store.RedactUserTeams(&updates[i].User, func(id string) bool { return slices.Contains(teams, id) })
		}
	}
	finish := func(w http.ResponseWriter) bool {
		if _, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned {
			return s.validateIssueRead(w, r, read.Close)
		}
		return s.finishResourceSubview(w, r, access) && s.validateIssueRead(w, r, read.Close)
	}
	if r.URL.Query().Get("window") == "1" {
		s.scaleUpdatePage(w, r, "initiatives", updates, finish)
		return
	}
	if finish(w) {
		writeJSON(w, http.StatusOK, updates)
	}
}

// withoutPulseSnapshot drops the stored snapshot from an update value before
// it leaves the server; snapshots only feed the next update's diff.
func withoutPulseSnapshot(value any) any {
	switch update := value.(type) {
	case domain.ProjectUpdate:
		update.Snapshot = nil
		return update
	case domain.InitiativeUpdate:
		update.Snapshot = nil
		return update
	}
	return value
}

// stripPulseSnapshots replaces the update collections of an outgoing
// bootstrap with copies whose updates carry no stored snapshot. The maps and
// slices may be shared with the store, so they are never edited in place.
func stripPulseSnapshots(data *domain.Bootstrap) {
	if len(data.ProjectUpdates) > 0 {
		projects := make(map[string][]domain.ProjectUpdate, len(data.ProjectUpdates))
		for id, updates := range data.ProjectUpdates {
			copied := slices.Clone(updates)
			for index := range copied {
				copied[index].Snapshot = nil
			}
			projects[id] = copied
		}
		data.ProjectUpdates = projects
	}
	if len(data.InitiativeUpdates) > 0 {
		initiatives := make(map[string][]domain.InitiativeUpdate, len(data.InitiativeUpdates))
		for id, updates := range data.InitiativeUpdates {
			copied := slices.Clone(updates)
			for index := range copied {
				copied[index].Snapshot = nil
			}
			initiatives[id] = copied
		}
		data.InitiativeUpdates = initiatives
	}
}
