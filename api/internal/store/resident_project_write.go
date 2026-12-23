package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
)

type residentScopedProjectEdit struct {
	source *metadataLogicalSource
	image  *coldDecodedImage
	scope  MetadataRecordScope
	actor  scopedMetadataActor

	before, next, validationBefore domain.Bootstrap
	aggregate                      string
	callbackErr                    error
}

func (p *residentScopedProjectEdit) close() { p.source.Release() }

func (p *residentScopedProjectEdit) matches(ctx context.Context, source *metadataLogicalSource, scope MetadataRecordScope, role string, teams []string, active bool) bool {
	if !reflect.DeepEqual(p.scope, scope) || p.actor.active != active || p.actor.role != role || !slices.Equal(p.actor.teams, teams) {
		return false
	}
	if p.source == source {
		return true
	}
	// Unrelated collections can change while this edit waits for the lock.
	// Compare every collection the callback read, including its core fields.
	fields := append(metadataRecordFields(scope), "viewer", "viewerRole")
	current, err := coldImageCurrent(ctx, p.image, source, fields)
	return err == nil && current
}

// Prepare the same selected callback inputs as the scoped writer. The
// writer still validates the current generation and actor under its lock
// and rebases the changed rows through its existing canonical writer.
func (s *SQLiteStore) prepareResidentScopedProject(ctx context.Context, workspace string, scope MetadataRecordScope, actor domain.User, hasActor, refreshActor bool, callback func(*domain.Bootstrap) (string, error)) (*residentScopedProjectEdit, error) {
	if coldDecodeCacheBudget() <= 0 {
		return nil, nil
	}
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return nil, nil
	}
	keep := false
	defer func() {
		if !keep {
			source.Release()
		}
	}()
	if source.behind.Load() || source.Stamp().revision < 0 {
		return nil, nil
	}
	// The bootstrap image supplies the project directory. The scoped read
	// selects any omitted fields directly from the pinned source.
	image, ok, err := s.metadataResidency.readResidentImage(ctx, workspace, residentImageRequest{source: source, scope: residentImageBootstrap})
	if err != nil || !ok {
		return nil, nil
	}
	actorState := scopedMetadataActor{actor: mutationInputActor(actor), hasActor: hasActor, refreshActor: refreshActor}
	if hasActor {
		actorState.role, actorState.teams, err = s.mutationActorAccess(ctx, source.Stamp().workspaceID, actor.ID)
		if err != nil && !errors.Is(err, ErrAuthForbidden) {
			return nil, err
		}
		actorState.active = err == nil
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, nil
	}
	defer tx.Rollback()
	if current, err := s.residentStampCurrent(ctx, tx, workspace, source); err != nil || !current {
		return nil, nil
	}
	loadScope, inlineFields, inputLimit, releaseInline, err := s.prepareScopedInlineSelection(ctx, tx, workspace, source, scope)
	if err != nil {
		return nil, nil
	}
	defer releaseInline()
	if len(inlineFields) != 0 {
		return nil, nil
	}
	ctx = withResidentRecordOrdinals(ctx, image)
	before, err := source.selectMetadata(ctx, loadScope, inputLimit, image)
	if err != nil || before.Workspace.ID != source.Stamp().workspaceID || !scopedSelectionDirectoryKept(before, actor, hasActor && refreshActor) {
		return nil, nil
	}
	result := &residentScopedProjectEdit{
		source: source, image: image, scope: loadScope, actor: actorState,
		before: before, next: exactCopyValue(reflect.ValueOf(before)).Interface().(domain.Bootstrap),
	}
	usedLookup := false
	result.aggregate, result.callbackErr = s.runScopedMetadataCallback(ctx, tx, workspace, &result.next, &result.validationBefore, actorState, true, callback, &usedLookup)
	if usedLookup || ctx.Err() != nil {
		return nil, nil
	}
	keep = true
	return result, nil
}

type scopedMetadataActor struct {
	actor                          domain.User
	hasActor, refreshActor, active bool
	role                           string
	teams                          []string
}

func (s *SQLiteStore) runScopedMetadataCallback(ctx context.Context, tx *sqlTx, workspace string, next, validationBefore *domain.Bootstrap, actor scopedMetadataActor, revalidate bool, callback func(*domain.Bootstrap) (string, error), usedLookup *bool) (string, error) {
	originalRole := next.ViewerRole
	refreshDisplayReferences(next)
	if actor.hasActor {
		next.Viewer = actor.actor
		if actor.active {
			next.ViewerRole, next.ViewerTeamIDs = actor.role, actor.teams
		}
		if actor.refreshActor {
			if index := slices.IndexFunc(next.Users, func(user domain.User) bool { return user.ID == actor.actor.ID }); index >= 0 {
				next.Users[index] = actor.actor
			} else {
				next.Users = append(next.Users, actor.actor)
			}
		}
	}
	if revalidate {
		*validationBefore = cloneBootstrap(*next)
		validationBefore.ViewerRole, validationBefore.ViewerTeamIDs = originalRole, nil
	}
	next.FormerMembers = s.formerMemberLookup(ctx, tx, next)
	next.CollaborationUpdates = collaborationUpdatesLookup(ctx, tx, workspace)
	if usedLookup != nil {
		former := next.FormerMembers
		next.FormerMembers = func() map[string]bool {
			*usedLookup = true
			return former()
		}
		updates := next.CollaborationUpdates
		next.CollaborationUpdates = func(id string) ([][]byte, error) {
			*usedLookup = true
			return updates(id)
		}
	}
	aggregate, err := callback(next)
	next.ViewerRole, next.ViewerTeamIDs, next.FormerMembers, next.CollaborationUpdates = originalRole, nil, nil, nil
	return aggregate, err
}

func (s *SQLiteStore) rebuildScopedProjectStartDate(ctx context.Context, tx *sqlTx, workspace string, source *metadataLogicalSource, before []domain.Project, project *domain.Project) error {
	previous := slices.IndexFunc(before, func(candidate domain.Project) bool { return candidate.ID == project.ID })
	if previous < 0 {
		return ErrMetadataRecordQuery
	}
	if optionalValue(before[previous].StartDate) == optionalValue(project.StartDate) {
		return nil
	}
	// Serialize with issue writes that update the same project's history.
	stored, projectWork, err := lockRebaseRecords(ctx, tx, workspace, "projects", []string{project.ID}, s)
	if projectWork != nil {
		defer projectWork.Close()
	}
	if err != nil {
		return err
	}
	if row, ok := stored[project.ID]; ok {
		// The installed image can omit the stored series. Rebase the record
		// diff on the locked history before replacing it with the rebuilt one.
		old, next := reflect.ValueOf(before[previous]), reflect.ValueOf(*project)
		grafted, err := graftStoredProjectProgress(row, &old, &next)
		if err != nil {
			return err
		}
		if grafted {
			before[previous], *project = old.Interface().(domain.Project), next.Interface().(domain.Project)
		}
	}
	if err := source.Retain(); err != nil {
		return err
	}
	inputs := &issueHotInputs{store: s, source: source}
	defer inputs.close()
	if err := inputs.reserve(ctx, 128<<10); err != nil {
		return err
	}
	work := &issueProgressWork{inputs: inputs, states: map[string]domain.WorkflowState{}, seen: map[string]bool{}}
	work.prepareTeams = func(ctx context.Context, issues []progressIssue) error {
		teams, err := inputs.keys(ctx)
		if err != nil {
			return err
		}
		for _, issue := range issues {
			if err := inputs.addKey(ctx, teams, issue.teamID); err != nil {
				return err
			}
		}
		return inputs.selectMap(ctx, "teamSettings", teams, "EstimateCountUnestimated")
	}
	ctx = context.WithValue(ctx, issueProgressWorkKey{}, work)
	now := time.Now().UTC()
	start, err := projectProgressStart(ctx, tx, workspace, *project)
	if err != nil {
		return err
	}
	if err := work.admitGrid(ctx, start, now, progressCompactionEnabled(tx) || project.ProgressHistoryCompact); err != nil {
		return err
	}
	_, err = rebuildProjectProgress(ctx, tx, workspace, &inputs.data, project, work.states, now)
	return err
}

func keepScopedProjectIndex(ctx context.Context, before, after *metadataLogicalSource, projects []domain.Project, changes []metadataRecordChange) error {
	field, _, _ := metadataLogicalField("projects")
	prior := before.fields[field].documentProjectIndex()
	if prior == nil {
		return nil
	}
	var replacements []residentRecordChange
	for _, change := range changes {
		if change.field != "projects" {
			continue
		}
		ordinals := prior.projects[change.key]
		if change.insert || change.drop || change.skipped || change.merged || len(ordinals) != 1 {
			return nil
		}
		index := slices.IndexFunc(projects, func(project domain.Project) bool { return project.ID == change.key })
		if index < 0 {
			return nil
		}
		replacements = append(replacements, residentRecordChange{field: "projects", ordinal: ordinals[0], after: projects[index]})
	}
	_, err := buildDocumentProjectIndex(ctx, after, prior, replacements, true)
	return err
}
