package main

import (
	"context"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// projectEditCallback is PATCH /api/projects/{id}'s workspace callback. Both
// writers run this one callback: the literal MutateWorkspace dispatch and,
// with bounded metadata on, the scoped metadata writer for the edits
// boundedProjectEditScope admits. may names the initiative links the edit may
// add or take away and the teams it may take away (answerProjectEdit).
func projectEditCallback(id string, input domain.ProjectMutationInput, may func(string) bool, updated *domain.Project) func(*domain.Bootstrap) error {
	return func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, id)
		if err != nil {
			return err
		}
		before := *project
		input := input // The callback can run again.
		if input.TeamIDs != nil {
			input.TeamIDs = keepUnseenLinks(before.TeamIDs, input.TeamIDs, may, func(id string) bool {
				return slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == id })
			})
		}
		var relationsBefore []domain.ProjectRelation
		editsRelations := input.DependencyIDs != nil || input.DependencyRelations != nil
		if editsRelations {
			relationsBefore = projectRelationsOf(data, id)
		}
		if input.Description != nil && *input.Description != project.Description {
			project.DescriptionRevisions = append([]domain.ProjectDescriptionRevision{{ID: idgen.New("project_description_revision_"), ProjectID: id, Description: project.Description, Author: data.Viewer, CreatedAt: time.Now().UTC()}}, project.DescriptionRevisions...)
		}
		previous := projectTrackedProperties(*project)
		if err := applyProjectUpdate(data, project, input); err != nil {
			return err
		}
		if input.Initiatives != nil {
			if undecidedLink(before.Initiatives, project.Initiatives, may) {
				return store.ErrResourceAccessChanged
			}
			linkProjectInitiatives(data, project, before.Initiatives, may)
		}
		if unchangedEdit(before, *project) && (!editsRelations || unchangedEdit(relationsBefore, projectRelationsOf(data, id))) {
			*updated = before
			return store.ErrNoMutation
		}
		project.UpdatedAt = time.Now().UTC()
		appendProjectPropertyAudit(data, previous, *project)
		*updated = *project
		return nil
	}
}

// projectTeamsSeenKey carries the teams of the project that a tool's caller saw
// when it named the new ones.
type projectTeamsSeenKey struct{}

// keepUnseenProjectTeams adds the project's teams that the caller did not see,
// each at its place: the caller could not know that it takes the project out of
// them. answerProjectEdit keeps the teams that a person or key is not shown.
func keepUnseenProjectTeams(ctx context.Context, data *domain.Bootstrap, id string, input domain.ProjectMutationInput) domain.ProjectMutationInput {
	seen, ok := ctx.Value(projectTeamsSeenKey{}).([]string)
	if !ok || input.TeamIDs == nil {
		return input
	}
	project, err := fullProjectByID(data, id)
	if err != nil {
		return input // The edit reports it.
	}
	teams := slices.Clone(input.TeamIDs)
	for index, teamID := range project.TeamIDs {
		if !slices.Contains(seen, teamID) && !slices.Contains(teams, teamID) {
			teams = slices.Insert(teams, min(index, len(teams)), teamID)
		}
	}
	input.TeamIDs = teams
	return input
}

// boundedProjectEditScope routes a project edit with bounded metadata on. It
// answers the scoped writer's declared inputs and true for an edit whose
// callback uses the project and the validation records named by its input.
// The portfolio image handles edits with further effects:
//
//   - updateSchedule keeps the project resource scope: "never" also archives
//     reminder notifications and clears its updates' due state;
//   - teamIds: re-derives the scope of every document attached to the
//     project (refreshProjectDocuments reads all documents);
//   - initiatives: also edits the project list of each initiative the project
//     joins or leaves, which only the stored project names;
//   - an ID the record key cannot hold (empty, over 191 bytes, NUL), which
//     the image resolves by native project ID.
func boundedProjectEditScope(id string, input domain.ProjectMutationInput) (store.MetadataRecordScope, bool) {
	if id == "" || len(id) > 191 || strings.ContainsRune(id, '\x00') ||
		input.UpdateSchedule != nil || input.TeamIDs != nil || input.Initiatives != nil ||
		input.Archived != nil && *input.Archived {
		return store.MetadataRecordScope{}, false
	}
	scope := projectRecordRequirements("project", "edit", id, input)
	// Leave room for the scoped writer's actor record.
	return scope, len(scope.Read)+len(scope.Write) < store.MetadataRecordBatchMaxKeys &&
		!slices.Contains(scope.Fields, "users") && !slices.Contains(scope.Fields, "projects")
}
