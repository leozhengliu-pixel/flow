package main

import (
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type reorderInput struct {
	IDs        []string `json:"ids"`
	PipelineID string   `json:"pipelineId,omitempty"`
	Archived   bool     `json:"archived,omitempty"`
}

type reorderPipelinesInput struct {
	IDs []string `json:"ids"`
}

type issueReleasesInput struct {
	ReleaseIDs []string `json:"releaseIds"`
}

type issueReleaseChange struct {
	teams   map[string]bool
	visible map[string]bool
	apply   func([]string) ([]string, error)
}

// Limit replacements to the caller's view and check the stored pipeline
// again on each attempt. Other associations stay as they are.
func (change issueReleaseChange) editable(data *domain.Bootstrap, release domain.Release) bool {
	if change.visible != nil && !change.visible[release.ID] {
		return false
	}
	if change.teams == nil || release.PipelineID == "" {
		return true
	}
	pipeline := releasePipelineByID(data, release.PipelineID)
	return pipeline != nil && (len(pipeline.TeamIDs) == 0 || slices.ContainsFunc(pipeline.TeamIDs, func(id string) bool { return change.teams[id] }))
}

func (s *server) setIssueReleases(w http.ResponseWriter, r *http.Request) {
	var input issueReleasesInput
	if !decodeJSON(w, r, &input) {
		return
	}
	issueID := r.PathValue("id")
	var updated []domain.Release
	change, tool := r.Context().Value(issueReleaseToolKey{}).(issueReleaseChange)
	// Issue writers load the target issue and its releases. Keep the
	// request's complete team policy for the links on those releases.
	var viewer domain.Bootstrap
	if !s.authDisabled {
		var access store.IssueRecordAccess
		var err error
		viewer, access, err = s.requestIssueQueryAccess(r)
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
		viewer.ViewerTeamIDs = nil
		for _, membership := range viewer.TeamMembers {
			if membership.UserID == viewer.Viewer.ID {
				viewer.ViewerTeamIDs = append(viewer.ViewerTeamIDs, membership.TeamID)
			}
		}
		if !tool {
			key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
			change.teams = map[string]bool{}
			for _, team := range access.VisibleTeamIDs {
				if !apiKeyTeamRestrictionSelected(key) || slices.Contains(key.TeamIDs, team) {
					change.teams[team] = true
				}
			}
			if key.Actor == "app" && !apiKeyHasScope(key, "release:read") {
				change.visible = map[string]bool{}
			}
		}
	}
	ctx, read := store.WithReleaseLinkRead(r.Context())
	if s.store.BoundedMetadataEnabled() {
		ctx = store.ContextWithIssueReleasesMutation(ctx, issueID, input.ReleaseIDs)
	}
	event := input
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "issue.releases_updated", issueID, &event, func(data *domain.Bootstrap) error {
		updated = updated[:0]
		issue, err := issueByID(data, issueID)
		if err != nil {
			return err
		}
		if !toolAccess(ctx).issue(s, *issue, "editor") {
			return store.ErrAuthForbidden
		}
		ids := normalizedStrings(input.ReleaseIDs)
		if len(ids) != len(input.ReleaseIDs) {
			return errInvalid
		}
		previous := []string{}
		for _, release := range data.Releases {
			if slices.Contains(release.IssueIDs, issueID) && change.editable(data, release) {
				previous = append(previous, release.ID)
			}
		}
		if change.apply != nil {
			// A retry must also start from this attempt's stored links.
			ids, err = change.apply(previous)
			if err != nil {
				return err
			}
			event.ReleaseIDs = ids
		}
		for _, id := range ids {
			index := slices.IndexFunc(data.Releases, func(item domain.Release) bool { return item.ID == id && item.ArchivedAt == nil })
			if index < 0 {
				return errInvalid
			}
			if !change.editable(data, data.Releases[index]) {
				return store.ErrAuthForbidden
			}
			if releaseStageFrozen(data, data.Releases[index]) && !slices.Contains(data.Releases[index].IssueIDs, issueID) {
				return errConflict
			}
		}
		now := time.Now().UTC()
		for index := range data.Releases {
			selected := slices.Contains(ids, data.Releases[index].ID)
			linked := slices.Contains(data.Releases[index].IssueIDs, issueID)
			if selected == linked || !change.editable(data, data.Releases[index]) {
				continue
			}
			if selected {
				data.Releases[index].IssueIDs = append(data.Releases[index].IssueIDs, issueID)
			} else {
				data.Releases[index].IssueIDs = slices.DeleteFunc(data.Releases[index].IssueIDs, func(id string) bool { return id == issueID })
			}
			data.Releases[index].UpdatedAt = now
		}
		visibleIndex := func(id string) int {
			return slices.IndexFunc(data.Releases, func(item domain.Release) bool {
				return item.ID == id && change.editable(data, item)
			})
		}
		var issues [][]string
		for _, id := range ids {
			row := data.Releases[visibleIndex(id)]
			updated = append(updated, row)
			issues = append(issues, row.IssueIDs)
		}
		viewer.Projects = data.Projects
		view, err := s.releaseLinks(r, read, &viewer, issues...)
		if err != nil {
			return err
		}
		for i := range updated {
			updated[i] = view.reply(updated[i])
		}
		nameFor := func(id string) string {
			index := visibleIndex(id)
			if index < 0 {
				return id
			}
			return data.Releases[index].Name
		}
		added, removed := []string{}, []string{}
		for _, id := range ids {
			if !slices.Contains(previous, id) {
				added = append(added, nameFor(id))
			}
		}
		for _, id := range previous {
			if !slices.Contains(ids, id) {
				removed = append(removed, nameFor(id))
			}
		}
		if len(added) == 0 && len(removed) == 0 {
			// The issue's current releases again: nothing is written.
			return store.ErrNoMutation
		}
		appendActivity(data, issueID, "issue.releases_updated", data.Viewer, map[string]string{"releaseIds": strings.Join(ids, ","), "added": strings.Join(added, ", "), "removed": strings.Join(removed, ", ")})
		return nil
	})
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "frozen release stages do not accept new issues")
		return
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func releasePipelineByID(data *domain.Bootstrap, id string) *domain.ReleasePipeline {
	index := slices.IndexFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool { return item.ID == id })
	if index < 0 {
		return nil
	}
	return &data.ReleasePipelines[index]
}

// releaseStageFrozen reports whether issues may no longer be added to a
// release, either because the release itself or its pipeline stage is frozen.
func releaseStageFrozen(data *domain.Bootstrap, release domain.Release) bool {
	if release.StageFrozenAt != nil {
		return true
	}
	pipeline := releasePipelineByID(data, release.PipelineID)
	return pipeline != nil && release.Stage != "" && slices.Contains(pipeline.FrozenStages, release.Stage)
}

// publicReleasePipeline strips key hashes; only prefixes and timestamps leave the server.
func publicReleasePipeline(item domain.ReleasePipeline) domain.ReleasePipeline {
	item.AccessKeyHash = ""
	item.PreviousAccessKeyHash = ""
	return item
}

func nextReleasePosition(data *domain.Bootstrap, pipelineID string) float64 {
	position := 0.0
	for _, item := range data.Releases {
		if item.PipelineID == pipelineID && item.Position >= position {
			position = item.Position + 1
		}
	}
	return position
}

func nextReleasePipelinePosition(data *domain.Bootstrap) float64 {
	position := 0.0
	for _, item := range data.ReleasePipelines {
		if item.Position >= position {
			position = item.Position + 1
		}
	}
	return position
}

func releaseLess(a, b domain.Release) bool {
	if a.Position != b.Position {
		return a.Position < b.Position
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.ID < b.ID
}

func releasePipelineLess(a, b domain.ReleasePipeline) bool {
	if a.Position != b.Position {
		return a.Position < b.Position
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.ID < b.ID
}

func archiveFilter(r *http.Request) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("archived")))
	if value == "" || value == "false" {
		return "active", true
	}
	if value == "true" {
		return "archived", true
	}
	if value == "all" {
		return "all", true
	}
	return "", false
}

func archiveMatches(archivedAt *time.Time, filter string) bool {
	return filter == "all" || filter == "archived" && archivedAt != nil || filter == "active" && archivedAt == nil
}

func (s *server) prepareReleaseRead(r *http.Request, data *domain.Bootstrap) error {
	// Paged reads carry the issue IDs without their teams. Check the key's
	// teams before counting progress, as for releases in bootstrap.
	links := domain.Bootstrap{Workspace: data.Workspace, Releases: data.Releases}
	if err := s.filterPreferenceIssueTeams(r, &links); err != nil {
		return err
	}
	return s.store.PopulateReleaseProgress(r.Context(), data)
}

func (s *server) listReleases(w http.ResponseWriter, r *http.Request) {
	filter, ok := archiveFilter(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "archived must be true, false, or all")
		return
	}
	pipelineID, status := strings.TrimSpace(r.URL.Query().Get("pipelineId")), strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" && !slices.Contains([]string{"planned", "inProgress", "released", "canceled"}, status) {
		writeError(w, http.StatusBadRequest, "invalid release status")
		return
	}
	data := s.workspaceData(r)
	if err := s.prepareReleaseRead(r, &data); err != nil {
		issueRecordsError(w, err)
		return
	}
	result := []domain.Release{}
	for _, item := range data.Releases {
		if archiveMatches(item.ArchivedAt, filter) && (pipelineID == "" || item.PipelineID == pipelineID) && (status == "" || item.Status == status) {
			result = append(result, item)
		}
	}
	sort.SliceStable(result, func(i, j int) bool { return releaseLess(result[i], result[j]) })
	writeJSON(w, http.StatusOK, result)
}

func (s *server) getRelease(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data := s.workspaceData(r)
	index := slices.IndexFunc(data.Releases, func(item domain.Release) bool { return item.ID == id })
	if index < 0 {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	if err := s.prepareReleaseRead(r, &data); err != nil {
		issueRecordsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, data.Releases[index])
}

type releaseLinkView struct {
	projectVisible func(string) bool
	issueVisible   func(string) bool
	hideLinks      bool
	raw            bool
}

func (s *server) releaseLinks(r *http.Request, read *store.ReleaseLinkRead, data *domain.Bootstrap, ids ...[]string) (releaseLinkView, error) {
	if s.authDisabled {
		return releaseLinkView{
			projectVisible: func(id string) bool { return validateResourceIDs(data, "project", []string{id}) },
			issueVisible:   func(string) bool { return true },
			raw:            true,
		}, nil
	}
	if namesNobody(r) {
		hidden := func(string) bool { return false }
		return releaseLinkView{projectVisible: hidden, issueVisible: hidden, hideLinks: true}, nil
	}
	auth, _ := r.Context().Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization)
	projects, issues, err := read.Visible(*data, documentRecordCredential(r), auth.actor.requester, ids...)
	return releaseLinkView{projectVisible: projects, issueVisible: func(id string) bool { return issues == nil || issues[id] }}, err
}

// Each reply owns its filtered lists. The stored release keeps every link.
func (view releaseLinkView) reply(row domain.Release) domain.Release {
	if view.hideLinks {
		row.ProjectIDs, row.IssueIDs = nil, nil
	} else if !view.raw {
		row.ProjectIDs = keepStrings(row.ProjectIDs, view.projectVisible)
		row.IssueIDs = keepStrings(row.IssueIDs, view.issueVisible)
	}
	return row
}

func (s *server) reorderReleases(w http.ResponseWriter, r *http.Request) {
	var input reorderInput
	if !decodeJSON(w, r, &input) {
		return
	}
	var reordered []domain.Release
	ctx, read := store.WithReleaseLinkRead(r.Context())
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "release.reordered", input.PipelineID, input, func(data *domain.Bootstrap) error {
		reordered = reordered[:0]
		scope := []string{}
		var issues [][]string
		for _, item := range data.Releases {
			if item.PipelineID == input.PipelineID && (item.ArchivedAt != nil) == input.Archived {
				scope = append(scope, item.ID)
				issues = append(issues, item.IssueIDs)
			}
		}
		if !sameIDs(scope, input.IDs) {
			return errInvalid
		}
		view, err := s.releaseLinks(r, read, data, issues...)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		for position, id := range input.IDs {
			index := slices.IndexFunc(data.Releases, func(item domain.Release) bool { return item.ID == id })
			data.Releases[index].Position, data.Releases[index].UpdatedAt = float64(position), now
			reordered = append(reordered, view.reply(data.Releases[index]))
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, reordered)
}

func (s *server) listReleasePipelines(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("archived") {
		writeError(w, http.StatusBadRequest, "archived pipeline filtering is not supported")
		return
	}
	result := []domain.ReleasePipeline{}
	for _, item := range s.workspaceData(r).ReleasePipelines {
		result = append(result, publicReleasePipeline(item))
	}
	sort.SliceStable(result, func(i, j int) bool { return releasePipelineLess(result[i], result[j]) })
	writeJSON(w, http.StatusOK, result)
}

func (s *server) getReleasePipeline(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	item := releasePipelineByID(&data, r.PathValue("id"))
	if item == nil {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	writeJSON(w, http.StatusOK, publicReleasePipeline(*item))
}

func (s *server) reorderReleasePipelines(w http.ResponseWriter, r *http.Request) {
	var input reorderPipelinesInput
	if !decodeJSON(w, r, &input) {
		return
	}
	var reordered []domain.ReleasePipeline
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "release_pipeline.reordered", "release_pipelines", input, func(data *domain.Bootstrap) error {
		reordered = reordered[:0]
		scope := []string{}
		for _, item := range data.ReleasePipelines {
			scope = append(scope, item.ID)
		}
		if !sameIDs(scope, input.IDs) {
			return errInvalid
		}
		now := time.Now().UTC()
		for position, id := range input.IDs {
			index := slices.IndexFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool { return item.ID == id })
			data.ReleasePipelines[index].Position, data.ReleasePipelines[index].UpdatedAt = float64(position), now
			reordered = append(reordered, publicReleasePipeline(data.ReleasePipelines[index]))
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, reordered)
}

func sameIDs(expected, actual []string) bool {
	if len(expected) != len(actual) {
		return false
	}
	seen := map[string]bool{}
	for _, id := range expected {
		seen[id] = true
	}
	for _, id := range actual {
		if !seen[id] {
			return false
		}
		delete(seen, id)
	}
	return len(seen) == 0
}

func (s *server) deleteReleasePipeline(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	role, teamRoles, ok := s.requestWorkspaceRole(w, r)
	if !ok {
		return
	}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "release_pipeline.deleted", id, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		if !releasePipelineAdministrable(data, data.ReleasePipelines[index].TeamIDs, teamRoles, role) {
			return store.ErrAuthForbidden
		}
		remainingReleases := make([]domain.Release, 0, len(data.Releases))
		removedReleaseIDs := make([]string, 0)
		for _, release := range data.Releases {
			if release.PipelineID != id {
				remainingReleases = append(remainingReleases, release)
				continue
			}
			removedReleaseIDs = append(removedReleaseIDs, release.ID)
			releaseLinks := domain.TrashLinks{}
			captureResourcePreferences(data, "release", release.ID, &releaseLinks)
			if err := appendTrashWithLinks(data, "release", release.ID, release.Name, release, releaseLinks); err != nil {
				return err
			}
		}
		data.Releases = remainingReleases
		for _, releaseID := range removedReleaseIDs {
			removeResourcePreferences(data, "release", releaseID)
		}
		item := publicReleasePipeline(data.ReleasePipelines[index])
		links := domain.TrashLinks{PipelineReleaseIDs: removedReleaseIDs}
		captureResourcePreferences(data, "release_pipeline", item.ID, &links)
		if err := appendTrashWithLinks(data, "release_pipeline", item.ID, item.Name, item, links); err != nil {
			return err
		}
		data.ReleasePipelines = slices.Delete(data.ReleasePipelines, index, index+1)
		removeResourcePreferences(data, "release_pipeline", item.ID)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}
