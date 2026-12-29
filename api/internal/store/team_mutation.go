package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type mutationAggregateIDKey struct{}

func withMutationAggregateID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, mutationAggregateIDKey{}, id)
}

func mutationAggregateID(ctx context.Context) string {
	id, _ := ctx.Value(mutationAggregateIDKey{}).(string)
	return id
}

type teamMutationSnapshot struct {
	hintID string

	teamsLen, statesLen, labelsLen, cyclesLen int
	usersLen, projectsLen, membersLen         int
	teamMembersLen                            int

	actorIndex    int
	actorAppended bool
	oldActor      domain.User

	teamIndex  int
	oldTeam    domain.Team
	oldTeamKey string

	hadSettings  bool
	oldSettings  domain.TeamSettings
	oldParent    string
	settingsOnly bool

	oldLabels map[int]domain.IssueLabel

	cycleIDs         []string
	oldCycleSettings map[string]domain.CycleSettings

	// team.settings_updated cascades (team_settings_cascade.go): the team
	// and its sub-teams (retired ones included), the sub-teams' settings and
	// the scope's statuses, issue templates and cycles by position.
	scopeIDs      []string
	scopeSettings map[string]domain.TeamSettings
	moveSettings  []string
	oldStates     map[int]domain.WorkflowState
	oldTemplates  map[int]domain.IssueTemplate
	oldCycles     map[int]domain.Cycle
	removedCycles map[string]string // Non-nil defers issue selection until reconciliation identifies each removed cycle's team.
	cycleBacking  []domain.Cycle

	oldTeams          []domain.Team
	oldUsers          []domain.User
	oldProjects       []domain.Project
	oldImportSettings map[string]domain.TeamSettings

	deletion *teamDeletionSnapshot
}

// These events cannot share the generic clone: that path copies every team and
// rewrites every metadata row, so a single write would be O(teams).
func catalogImportMutation(event string) bool {
	switch event {
	case "alm.org_teams_imported", "alm.users_imported", "alm.projects_imported":
		return true
	}
	return false
}

func metadataTeamMutation(event string, payload any) bool {
	if catalogImportMutation(event) {
		return true
	}
	switch event {
	case "team.created", "team.settings_updated", "team.deleted":
		return true
	case "team.updated":
		return metadataFieldsOnly(payload, "name", "color", "icon")
	}
	return false
}

func (s *SQLiteStore) mutateTeamMetadata(ctx context.Context, workspaceKey, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if workspaceKey == "" {
		s.mu.RLock()
		workspaceKey = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	if s.coldWrite != nil {
		s.coldWrite.requested = workspaceKey
	}
	var event domain.DomainEvent
	var realtimePayload json.RawMessage
	var deletedIssues bool
	var deletedProjectRefs bool
	var changedIssues []string
	patch, settingsInput, scopedSettings := teamSettingsPatchFromContext(ctx, eventType, payload)
	settingsOnly := scopedSettings && !teamSettingsPatchCascadesMetadata(settingsInput)
	webhookEnabled := s.webhookConfigured() && s.webhookNeeded(ctx, workspaceKey)
	traceStart(ctx, "team")
	apply := func() error {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		parent, moving := teamParentChange(eventType, payload)
		if s.coldWrite != nil {
			// The workspace may have been withdrawn after the request
			// pinned its copy. The caller needs a fresh access decision.
			if moving && !s.coldWrite.parent.HasWorkspace(workspaceKey) {
				return ErrResourceAccessChanged
			}
			var err error
			workspaceKey, err = s.refreshColdFullWriteLocked(ctx)
			if err != nil {
				return err
			}
		}
		if s.coordinator != nil && s.coldWrite == nil {
			s.mu.Lock()
			err := s.refreshWorkspaceCopyLocked(ctx, workspaceKey)
			s.mu.Unlock()
			if moving && errors.Is(err, sql.ErrNoRows) {
				return ErrResourceAccessChanged
			}
			if err != nil {
				return fmt.Errorf("reload workspace before mutation: %w", err)
			}
		}
		var tx *sqlTx
		var moveMembers map[string]bool
		authorize := scopedSettings && !patch.development()
		actor, hasActor := actorFromContext(ctx)
		if authorize || moving && s.dialect != "sqlite" {
			// Take the account, session and membership locks before mu.
			var data domain.Bootstrap
			if moving && s.dialect != "sqlite" {
				var ok bool
				data, ok = s.storedWorkspace(workspaceKey)
				if !ok {
					return ErrResourceAccessChanged
				}
			}
			var err error
			tx, err = s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				return PreWriteDatabaseError(err)
			}
			defer tx.Rollback()
			var accounts []string
			if moving && tx.dialect != "sqlite" {
				accounts, err = lockTeamMoveAccounts(ctx, tx, data, mutationAggregateID(ctx), actor.ID)
				if err != nil {
					return err
				}
			}
			if authorize && patch.authorization.CheckCredential != nil {
				bound := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspaceKey, reader: tx})
				if err := patch.authorization.CheckCredential(bound); err != nil {
					return PreWriteDatabaseError(err)
				}
			}
			if moving && tx.dialect != "sqlite" {
				moveMembers, err = lockTeamMoveMemberships(ctx, tx, data, mutationAggregateID(ctx), parent, accounts, teamIssueCascadeFromContext(ctx) != nil)
				if err != nil {
					return err
				}
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		traceLocked(ctx)
		defer traceUnlocked(ctx)
		event, realtimePayload, changedIssues = domain.DomainEvent{}, nil, nil
		current, ok := s.workspaces[workspaceKey]
		if !ok {
			if moving {
				return ErrResourceAccessChanged
			}
			return fmt.Errorf("workspace %q: %w", workspaceKey, errors.New("not found"))
		}
		// mu holds the copy (and its revision) until the install.
		base, baseKnown := s.copyRevisionLocked(workspaceKey)
		ctx, copyWrite := s.watchMetadataWriteFrom(ctx, workspaceKey, base, baseKnown)
		var settingsMembership issueQueryMembership
		var allowMoved movedTeamMembers
		if tx != nil {
			tx.ctx = ctx
		}
		if authorize {
			var err error
			settingsMembership, err = s.authorizeTeamSettingsWrite(ctx, tx, &current, mutationAggregateID(ctx), settingsInput, actor, patch.authorization)
			if err != nil {
				return err
			}
			allowMoved = patch.authorization.movedMembers(actor.ID, settingsMembership)
		}
		domain.EnsureTeamDirectory(&current)
		next := current
		detachTeamMutationCollections(eventType, &next, settingsOnly)
		snap := snapshotTeamMutation(eventType, mutationAggregateID(ctx), &next, settingsOnly)
		detachTeamMutationRecords(&next, &snap)
		originalViewerRole, originalViewer := next.ViewerRole, next.Viewer
		if hasActor {
			next.Viewer = actor
			if authorize {
				next.ViewerRole = settingsMembership.Role
			} else {
				role, err := s.mutationWorkspaceRole(ctx, next.Workspace.ID, actor.ID)
				if err != nil && !errors.Is(err, ErrAuthForbidden) {
					return err
				}
				if err == nil {
					next.ViewerRole = role
				}
			}
			if index := slices.IndexFunc(next.Users, func(user domain.User) bool { return user.ID == actor.ID }); index >= 0 {
				snap.oldActor = cloneSnapshotValue(reflect.ValueOf(next.Users[index])).Interface().(domain.User)
				snap.actorIndex = index
				next.Users[index] = actor
			} else {
				snap.actorIndex = len(next.Users)
				snap.actorAppended = true
				next.Users = append(next.Users, actor)
			}
		}
		originalTeamMembers := next.TeamMembers
		memberInputCount := len(originalTeamMembers)
		if scopedSettings {
			var reader metadataReader = s.db
			if tx != nil {
				reader = tx
			}
			read, err := s.teamSettingsPatchMembers(ctx, reader, &next, snap.hintID, patch, settingsInput, settingsMembership.Teams)
			if err != nil {
				return PreWriteDatabaseError(err)
			}
			next.TeamMembers = read
			memberInputCount = len(read)
		}
		// The issues a settings write may rewrite are loaded (and locked) in
		// the transaction that writes them back.
		var cascade *teamIssueCascade
		if resolve := teamIssueCascadeFromContext(ctx); resolve != nil && eventType == "team.settings_updated" {
			var issues []domain.Issue
			var err error
			if moving && s.dialect != "sqlite" {
				snap.moveSettings = append(teamChain(next.TeamSettings, parent), snap.hintID)
			}
			if scopedSettings && settingsInput.InheritCycles != nil && *settingsInput.InheritCycles && !moving && settingsInput.DefaultStateID == nil && settingsInput.Access == nil {
				// Inline cycles can have empty or repeated IDs. Let the callback
				// resolve those by team before it changes the cycle list.
				if s.dialect != "sqlite" || len(next.Cycles) == 0 || splitDeltaField(reflect.ValueOf(next.Cycles)) {
					snap.removedCycles = map[string]string{}
				}
			}
			cascade, issues, err = s.loadTeamIssueCascade(ctx, tx, workspaceKey, &next, "team_id", resolve(&next), &snap, nil)
			if err != nil {
				next.ViewerRole, next.Viewer = originalViewerRole, originalViewer
				rollbackTeamMutation(&next, &snap, snap.hintID)
				return err
			}
			if cascade != nil {
				defer cascade.tx.Rollback()
				next.Issues = issues
			}
		}
		aggregateID, err := mutate(&next)
		if scopedSettings && (!(patch.development() && settingsInput.ParentTeamID != nil) || len(next.TeamMembers) == memberInputCount) {
			// Actor grants and privacy-cascade memberships are callback inputs.
			// Do not publish them as the workspace's membership collection.
			next.TeamMembers = originalTeamMembers
		}
		traceMark(ctx, "mutate")
		if cascade != nil {
			cascade.issues = next.Issues
		}
		next.ViewerRole = originalViewerRole
		next.Viewer = originalViewer
		if aggregateID == "" {
			aggregateID = snap.hintID
		}
		if err != nil {
			rollbackTeamMutation(&next, &snap, aggregateID)
			if snap.deletion != nil {
				s.setWorkspaceLocked(workspaceKey, next)
			}
			return err
		}
		upserts, err := collectDirtyTeamRecords(eventType, aggregateID, &snap, next)
		if err == nil && cascade != nil && len(snap.removedCycles) != 0 {
			cascade, next.Issues, err = s.loadTeamIssueCascade(ctx, cascade.tx, workspaceKey, &next, "cycle_id", sortedKeys(snap.removedCycles), nil, snap.removedCycles)
		}
		if err != nil {
			rollbackTeamMutation(&next, &snap, aggregateID)
			if snap.deletion != nil {
				s.setWorkspaceLocked(workspaceKey, next)
			}
			return err
		}
		if snap.deletion != nil {
			upserts = append(upserts, collectTeamDeletionRecords(snap.deletion, next)...)
		}
		membersChanged := len(next.Members) != snap.membersLen
		teamMembersChanged := len(next.TeamMembers) != snap.teamMembersLen
		if scopedSettings {
			if len(upserts) == 0 && !teamMembersChanged {
				return nil
			}
			if upserts, err = stampTeamSettingsPatch(&next, &snap, upserts); err != nil {
				rollbackTeamMutation(&next, &snap, aggregateID)
				return err
			}
		}
		previousValues := json.RawMessage(nil)
		if webhookEnabled {
			previousValues = teamMutationPreviousValues(eventType, aggregateID, &snap, next)
		}
		if eventType == "team.deleted" {
			// Membership rows live in team_memberships. Rewriting the root
			// teamMembers array would marshal every member in the workspace.
			membersChanged = false
			teamMembersChanged = false
		}
		var prepare func(*sqlTx) error
		if s.coldWrite != nil {
			prepare = func(tx *sqlTx) error {
				return s.prepareColdTeamWrite(ctx, tx, workspaceKey, next, upserts)
			}
		}
		if len(upserts) > 0 || membersChanged || teamMembersChanged || cascade != nil {
			payload := payload
			if scopedSettings && !patch.development() && settingsInput.ParentTeamID != nil && *settingsInput.ParentTeamID == snap.oldSettings.ParentTeamID {
				// The same parent team again moves nobody: its members stay as
				// they are.
				unmoved := settingsInput
				unmoved.ParentTeamID = nil
				payload = unmoved
			}
			payloadRaw, err := json.Marshal(payload)
			if err != nil {
				rollbackTeamMutation(&next, &snap, aggregateID)
				return err
			}
			event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregateID, Payload: payloadRaw, PreviousValues: previousValues, CreatedAt: time.Now().UTC()}
			realtimePayload = enrichRealtimePayload(payloadRaw, teamMutationEntity(&next, aggregateID, snap.teamsLen), eventType)
			removedIssues, err := s.persistTeamMetadata(ctx, tx, workspaceKey, current.TeamSettings, next, &event, upserts, membersChanged, teamMembersChanged, prepare, cascade, allowMoved, moveMembers)
			if snap.deletion != nil {
				snap.deletion.removedIssues = removedIssues
			}
			if cascade != nil && err == nil {
				changedIssues = cascade.written
			}
			if err != nil {
				rollbackTeamMutation(&next, &snap, aggregateID)
				if snap.deletion != nil {
					s.setWorkspaceLocked(workspaceKey, next)
				}
				return err
			}
		} else if prepare != nil {
			// The original still installs in-memory callback changes when no
			// tracked rows changed. Admit that exact image before publication.
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := prepare(tx); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		traceMark(ctx, "persist")
		// Records merged with another server's change are installed as written.
		merged := map[metadataRecordKey][]byte{}
		droppedIndexes := false
		for _, change := range upserts {
			if change.skipped {
				merged[metadataRecordKey{change.field, change.key}] = nil
				droppedIndexes = droppedIndexes || change.field == "teams" || change.field == "teamSettings" || change.field == "labels"
			} else if change.merged {
				merged[metadataRecordKey{change.field, change.key}] = change.raw
			}
		}
		if len(merged) > 0 {
			if err := setMetadataRecords(&next, merged); err != nil {
				return err
			}
		}
		noteTeamMutationIndexes(eventType, aggregateID, &snap, &next)
		if droppedIndexes {
			domain.RebuildTeamDirectory(&next)
		}
		if snap.deletion != nil {
			deletedIssues = snap.deletion.removedIssues > 0
			deletedProjectRefs = snap.deletion.projectsTouched
		}
		next = collectionMetadata(next)
		s.installWrittenWorkspaceLocked(workspaceKey, next, copyWrite)
		s.lastWorkspaceKey = workspaceKey
		return nil
	}
	// A record the write changes was changed on another server since the
	// reload (an issue write's triage cursor, a project's progress): rerun on
	// fresh records.
	err := mutationAttempts(ctx, fullMutationAttempts, func(context.Context) error {
		var err error
		if s.coordinator != nil {
			err = s.coordinator.WithWorkspaceLock(ctx, workspaceKey, apply)
		} else {
			err = apply()
		}
		if err != nil {
			// The write edits its detached copy and rolls it back on
			// failure; the next write reloads it rather than trust that.
			s.mu.Lock()
			s.forgetCopyRevisionLocked(workspaceKey)
			s.mu.Unlock()
		}
		return err
	}, s.refreshConflictedMetadata(ctx, workspaceKey))
	if err != nil {
		if errors.Is(err, ErrNoMutation) {
			return nil
		}
		return err
	}
	if event.ID == "" {
		return nil
	}
	if eventType == "team.deleted" {
		s.invalidateDeletedTeamCache(ctx, workspaceKey, deletedIssues, deletedProjectRefs)
	} else {
		s.invalidateHotCache(ctx, workspaceKey, eventType, event.AggregateID)
	}
	if len(changedIssues) > 0 {
		s.invalidateIssueRecords(ctx, workspaceKey, changedIssues)
	}
	if sink := s.webhook(); sink != nil {
		sink(workspaceKey, webhookEvent(ctx, event, realtimePayload))
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		if len(realtimePayload) == 0 {
			realtimePayload = event.Payload
		}
		sink(workspaceKey, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: realtimePayload, CreatedAt: event.CreatedAt})
	}
	return nil
}

// detachTeamMutationCollections gives a team write's working copy its own
// top-level maps and slices for everything the write (its callback, the
// actor upkeep, the directory indexes and the rollback) may change in place.
// Readers keep the installed snapshot after releasing mu (workspaceByID,
// BootstrapFor), so an in-place write to an installed map or element races
// them (a fatal concurrent map read and write) and shows them a change that
// may yet be rolled back. Appends past an installed length stay shared: no
// installed copy exposes those slots, and every shrink below happens on a
// detached slice. Collections a write type only appends to are not copied.
func detachTeamMutationCollections(eventType string, next *domain.Bootstrap, settingsOnly bool) {
	next.Teams = slices.Clone(next.Teams)
	next.Users = slices.Clone(next.Users)
	next.TeamSettings = maps.Clone(next.TeamSettings)
	if settingsOnly {
		return
	}
	next.CycleSettings = maps.Clone(next.CycleSettings)
	next.TeamByID = maps.Clone(next.TeamByID)
	next.TeamByKey = maps.Clone(next.TeamByKey)
	next.TeamChildren = maps.Clone(next.TeamChildren)
	next.LabelIndex = maps.Clone(next.LabelIndex)
	switch eventType {
	case "team.settings_updated":
		// Cascades rewrite the scope's statuses, labels, templates and
		// cycles in place (and the rollback rebuilds the cycles' array).
		next.States = slices.Clone(next.States)
		next.Labels = slices.Clone(next.Labels)
		next.IssueTemplates = slices.Clone(next.IssueTemplates)
		next.Cycles = slices.Clone(next.Cycles)
	case "team.deleted":
		// ApplyTeamDeletion swaps the dropped rows out of these slices.
		next.States = slices.Clone(next.States)
		next.Labels = slices.Clone(next.Labels)
		next.IssueTemplates = slices.Clone(next.IssueTemplates)
		next.Cycles = slices.Clone(next.Cycles)
		next.TeamResourceSections = slices.Clone(next.TeamResourceSections)
		next.TeamPinnedResources = slices.Clone(next.TeamPinnedResources)
		next.TeamMembers = slices.Clone(next.TeamMembers)
		next.Favorites = slices.Clone(next.Favorites)
		next.Subscriptions = slices.Clone(next.Subscriptions)
		next.Projects = slices.Clone(next.Projects)
		next.ReleasePipelines = slices.Clone(next.ReleasePipelines)
	case "alm.projects_imported":
		next.Projects = slices.Clone(next.Projects)
	}
}

// detachTeamMutationRecords deep-copies, in the detached collections, the
// records the snapshot keeps for rollback: the callback may edit their
// nested maps and lists (a team's Slack channels, a template's labels),
// which the shallow collection copies still share with the installed
// snapshot.
func detachTeamMutationRecords(next *domain.Bootstrap, snap *teamMutationSnapshot) {
	if snap.oldTeams != nil {
		next.Teams = cloneSnapshotValue(reflect.ValueOf(next.Teams)).Interface().([]domain.Team)
	} else if snap.teamIndex >= 0 && snap.teamIndex < len(next.Teams) {
		next.Teams[snap.teamIndex] = cloneSnapshotValue(reflect.ValueOf(next.Teams[snap.teamIndex])).Interface().(domain.Team)
	}
	// The snapshot clone drops json:"-" fields; the request-scoped Via
	// attribution of a user (alone among these records) is kept as it was.
	if snap.oldUsers != nil {
		for i, user := range next.Users {
			next.Users[i] = cloneSnapshotValue(reflect.ValueOf(user)).Interface().(domain.User)
			next.Users[i].Via = user.Via
		}
	}
	if snap.oldProjects != nil {
		for i, project := range next.Projects {
			next.Projects[i] = cloneSnapshotValue(reflect.ValueOf(project)).Interface().(domain.Project)
			if project.Lead != nil {
				next.Projects[i].Lead.Via = project.Lead.Via
			}
		}
	}
	detachSettings := func(id string) {
		if settings, ok := next.TeamSettings[id]; ok {
			next.TeamSettings[id] = cloneMutationTeamSettings(settings)
		}
	}
	if snap.hadSettings {
		detachSettings(snap.hintID)
	}
	for id := range snap.scopeSettings {
		detachSettings(id)
	}
	for id := range snap.oldImportSettings {
		detachSettings(id)
	}
	for index := range snap.oldLabels {
		if index >= 0 && index < len(next.Labels) {
			next.Labels[index] = cloneSnapshotValue(reflect.ValueOf(next.Labels[index])).Interface().(domain.IssueLabel)
		}
	}
	for index := range snap.oldTemplates {
		if index >= 0 && index < len(next.IssueTemplates) {
			via := next.IssueTemplates[index].Creator.Via
			next.IssueTemplates[index] = cloneSnapshotValue(reflect.ValueOf(next.IssueTemplates[index])).Interface().(domain.IssueTemplate)
			next.IssueTemplates[index].Creator.Via = via
		}
	}
	for index := range snap.oldCycles {
		if index >= 0 && index < len(next.Cycles) {
			next.Cycles[index] = cloneSnapshotValue(reflect.ValueOf(next.Cycles[index])).Interface().(domain.Cycle)
		}
	}
}

func snapshotTeamMutation(eventType, hintID string, data *domain.Bootstrap, settingsOnly bool) teamMutationSnapshot {
	snap := teamMutationSnapshot{
		hintID:         hintID,
		teamsLen:       len(data.Teams),
		statesLen:      len(data.States),
		labelsLen:      len(data.Labels),
		cyclesLen:      len(data.Cycles),
		usersLen:       len(data.Users),
		projectsLen:    len(data.Projects),
		membersLen:     len(data.Members),
		teamMembersLen: len(data.TeamMembers),
		actorIndex:     -1,
		teamIndex:      -1,
		settingsOnly:   settingsOnly,
	}
	if catalogImportMutation(eventType) {
		snapshotImportCatalog(&snap, eventType, data)
		return snap
	}
	if eventType == "team.deleted" {
		snap.deletion = snapshotTeamDeletion(hintID, data)
		return snap
	}
	if hintID == "" {
		return snap
	}
	if eventType == "team.updated" || eventType == "team.settings_updated" {
		if index := domain.TeamIndex(data, hintID); index >= 0 {
			snap.teamIndex = index
			snap.oldTeam = cloneSnapshotValue(reflect.ValueOf(data.Teams[index])).Interface().(domain.Team)
			snap.oldTeamKey = data.Teams[index].Key
		}
	}
	if settings, ok := data.TeamSettings[hintID]; ok {
		snap.hadSettings = true
		snap.oldSettings = cloneMutationTeamSettings(settings)
		snap.oldParent = settings.ParentTeamID
	}
	if eventType != "team.settings_updated" || settingsOnly {
		return snap
	}
	snap.oldParent = data.TeamSettings[hintID].ParentTeamID
	scopes := teamSubtreeIncludingRetired(data, hintID)
	snapshotTeamSettingsCascade(&snap, data, scopes)
	snap.oldLabels = snapshotScopedLabels(data, scopes)
	snap.cycleIDs = scopes
	if data.CycleSettings != nil {
		snap.oldCycleSettings = make(map[string]domain.CycleSettings, len(scopes))
		for _, id := range scopes {
			if settings, ok := data.CycleSettings[id]; ok {
				snap.oldCycleSettings[id] = settings
			}
		}
	}
	return snap
}

func snapshotImportCatalog(snap *teamMutationSnapshot, eventType string, data *domain.Bootstrap) {
	switch eventType {
	case "alm.org_teams_imported":
		snap.oldTeams = cloneSnapshotValue(reflect.ValueOf(data.Teams)).Interface().([]domain.Team)
		if len(data.TeamSettings) > 0 {
			snap.oldImportSettings = make(map[string]domain.TeamSettings, len(data.TeamSettings))
			for id, settings := range data.TeamSettings {
				snap.oldImportSettings[id] = cloneMutationTeamSettings(settings)
			}
		}
	case "alm.users_imported":
		snap.oldUsers = cloneSnapshotValue(reflect.ValueOf(data.Users)).Interface().([]domain.User)
	case "alm.projects_imported":
		snap.oldProjects = cloneSnapshotValue(reflect.ValueOf(data.Projects)).Interface().([]domain.Project)
	}
}

func snapshotScopedLabels(data *domain.Bootstrap, scopes []string) map[int]domain.IssueLabel {
	if data.LabelIndex == nil || len(data.Labels) == 0 {
		return nil
	}
	result := map[int]domain.IssueLabel{}
	for _, scope := range scopes {
		for _, index := range data.LabelIndex[scope] {
			if index >= 0 && index < len(data.Labels) {
				result[index] = cloneSnapshotValue(reflect.ValueOf(data.Labels[index])).Interface().(domain.IssueLabel)
			}
		}
	}
	return result
}

func rollbackTeamMutation(next *domain.Bootstrap, snap *teamMutationSnapshot, aggregateID string) {
	if restoreTeamDeletion(next, snap.deletion) {
		return
	}
	restoreCatalogByID(next.Teams, snap.oldTeams, func(item domain.Team) string { return item.ID })
	restoreCatalogByID(next.Users, snap.oldUsers, func(item domain.User) string { return item.ID })
	restoreCatalogByID(next.Projects, snap.oldProjects, func(item domain.Project) string { return item.ID })
	if next.TeamSettings != nil {
		for id, settings := range snap.oldImportSettings {
			next.TeamSettings[id] = settings
		}
	}
	if snap.teamIndex >= 0 && snap.teamIndex < len(next.Teams) {
		next.Teams[snap.teamIndex] = snap.oldTeam
	}
	if snap.actorIndex >= 0 && !snap.actorAppended && snap.actorIndex < len(next.Users) {
		next.Users[snap.actorIndex] = snap.oldActor
	}
	settingsKey := snap.hintID
	if settingsKey == "" {
		settingsKey = aggregateID
	}
	if next.TeamSettings != nil {
		if snap.hadSettings && settingsKey != "" {
			next.TeamSettings[settingsKey] = snap.oldSettings
		} else if settingsKey != "" {
			delete(next.TeamSettings, settingsKey)
		}
		for i := snap.teamsLen; i < len(next.Teams); i++ {
			id := next.Teams[i].ID
			if !snap.hadSettings || id != settingsKey {
				delete(next.TeamSettings, id)
			}
		}
	}
	if snap.settingsOnly {
		return
	}
	if next.CycleSettings != nil {
		for _, id := range snap.cycleIDs {
			if old, ok := snap.oldCycleSettings[id]; ok {
				next.CycleSettings[id] = old
			} else {
				delete(next.CycleSettings, id)
			}
		}
		if settingsKey != "" {
			if _, ok := snap.oldCycleSettings[settingsKey]; !ok && !cycleIDKnown(snap.cycleIDs, settingsKey) {
				delete(next.CycleSettings, settingsKey)
			}
		}
		for i := snap.teamsLen; i < len(next.Teams); i++ {
			id := next.Teams[i].ID
			if _, ok := snap.oldCycleSettings[id]; !ok {
				delete(next.CycleSettings, id)
			}
		}
	}
	for index, label := range snap.oldLabels {
		if index >= 0 && index < len(next.Labels) {
			next.Labels[index] = label
		}
	}
	rollbackTeamSettingsCascade(next, snap)
}

func restoreCatalogByID[T any](items []T, previous []T, idOf func(T) string) {
	if len(previous) == 0 || len(items) == 0 {
		return
	}
	index := make(map[string]int, len(items))
	for i, item := range items {
		if id := idOf(item); id != "" {
			index[id] = i
		}
	}
	for _, old := range previous {
		if i, ok := index[idOf(old)]; ok {
			items[i] = old
		}
	}
}

func cycleIDKnown(ids []string, target string) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

func noteTeamMutationIndexes(eventType, aggregateID string, snap *teamMutationSnapshot, next *domain.Bootstrap) {
	switch eventType {
	case "team.deleted":
		if next.TeamByID != nil && len(next.TeamByID) != len(next.Teams) {
			domain.RebuildTeamDirectory(next)
		}
		return
	case "team.created", "alm.org_teams_imported":
		domain.NoteTeamsAppended(next, snap.teamsLen)
	case "team.updated":
		if snap.teamIndex >= 0 && snap.teamIndex < len(next.Teams) {
			if key := next.Teams[snap.teamIndex].Key; key != snap.oldTeamKey {
				domain.NoteTeamKeyChanged(next, aggregateID, snap.oldTeamKey, key)
			}
		}
	case "team.settings_updated":
		parent := ""
		if settings, ok := next.TeamSettings[aggregateID]; ok {
			parent = settings.ParentTeamID
		}
		if parent != snap.oldParent {
			domain.NoteTeamParentChanged(next, aggregateID, snap.oldParent, parent)
		}
	}
	if next.LabelIndex == nil {
		next.LabelIndex = map[string][]int{}
	}
	for i := snap.labelsLen; i < len(next.Labels); i++ {
		if scope := next.Labels[i].Scope; scope != "" {
			next.LabelIndex[scope] = append(next.LabelIndex[scope], i)
		}
	}
}

func teamMutationEntity(next *domain.Bootstrap, aggregateID string, teamsLen int) any {
	if next.TeamByID != nil && len(next.TeamByID) == len(next.Teams) {
		if index, ok := next.TeamByID[aggregateID]; ok && index >= 0 && index < len(next.Teams) {
			return next.Teams[index]
		}
	}
	for i := teamsLen; i < len(next.Teams); i++ {
		if next.Teams[i].ID == aggregateID {
			return next.Teams[i]
		}
	}
	if index, ok := next.TeamByID[aggregateID]; ok && index >= 0 && index < teamsLen && index < len(next.Teams) {
		return next.Teams[index]
	}
	return aggregateJSONValue(*next, aggregateID)
}

func teamMutationPreviousValues(eventType, aggregateID string, snap *teamMutationSnapshot, next domain.Bootstrap) json.RawMessage {
	if eventType == "team.created" || snap.teamIndex < 0 || snap.teamIndex >= len(next.Teams) {
		return nil
	}
	previous := domain.Bootstrap{Teams: []domain.Team{snap.oldTeam}}
	updated := domain.Bootstrap{Teams: []domain.Team{next.Teams[snap.teamIndex]}}
	if snap.hadSettings {
		previous.TeamSettings = map[string]domain.TeamSettings{aggregateID: snap.oldSettings}
		if settings, ok := next.TeamSettings[aggregateID]; ok {
			updated.TeamSettings = map[string]domain.TeamSettings{aggregateID: settings}
		}
	}
	return aggregatePreviousValues(previous, updated, aggregateID)
}

func cloneMutationTeamSettings(settings domain.TeamSettings) domain.TeamSettings {
	return cloneSnapshotValue(reflect.ValueOf(settings)).Interface().(domain.TeamSettings)
}

func collectDirtyTeamRecords(eventType, aggregateID string, snap *teamMutationSnapshot, next domain.Bootstrap) ([]metadataRecordChange, error) {
	var upserts []metadataRecordChange
	// base is the record as the mutation loaded it (nil: a new record), so
	// the write applies only this change onto the row as stored.
	appendRecord := func(field, key string, base, value any) error {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		var baseRaw json.RawMessage
		if base != nil {
			if baseRaw, err = json.Marshal(base); err != nil {
				return err
			}
		}
		upserts = append(upserts, metadataRecordChange{field: field, key: key, insert: base == nil, base: baseRaw, raw: raw})
		return nil
	}
	appendRange := func(field string, start int, idOf func(int) string, valueOf func(int) any) error {
		for i := start; i < lenForField(next, field); i++ {
			if err := appendRecord(field, idOf(i), nil, valueOf(i)); err != nil {
				return err
			}
		}
		return nil
	}
	switch eventType {
	case "team.created", "alm.org_teams_imported":
		if eventType == "alm.org_teams_imported" {
			if err := collectExistingTeamImportUpdates(snap, next, appendRecord); err != nil {
				return nil, err
			}
		}
		for i := snap.teamsLen; i < len(next.Teams); i++ {
			team := next.Teams[i]
			if eventType == "team.created" && aggregateID != "" && team.ID != aggregateID {
				continue
			}
			if err := appendRecord("teams", team.ID, nil, team); err != nil {
				return nil, err
			}
			if settings, ok := next.TeamSettings[team.ID]; ok {
				if err := appendRecord("teamSettings", team.ID, nil, settings); err != nil {
					return nil, err
				}
			}
			if settings, ok := next.CycleSettings[team.ID]; ok {
				if err := appendRecord("cycleSettings", team.ID, nil, settings); err != nil {
					return nil, err
				}
			}
		}
		if err := appendRange("states", snap.statesLen, func(i int) string { return next.States[i].ID }, func(i int) any { return next.States[i] }); err != nil {
			return nil, err
		}
		if err := appendRange("labels", snap.labelsLen, func(i int) string { return next.Labels[i].ID }, func(i int) any { return next.Labels[i] }); err != nil {
			return nil, err
		}
		if err := appendRange("cycles", snap.cyclesLen, func(i int) string { return next.Cycles[i].ID }, func(i int) any { return next.Cycles[i] }); err != nil {
			return nil, err
		}
	case "alm.users_imported":
		if err := collectExistingUserImportUpdates(snap, next, appendRecord); err != nil {
			return nil, err
		}
		if err := appendRange("users", snap.usersLen, func(i int) string { return next.Users[i].ID }, func(i int) any { return next.Users[i] }); err != nil {
			return nil, err
		}
	case "alm.projects_imported":
		if err := collectExistingProjectImportUpdates(snap, next, appendRecord); err != nil {
			return nil, err
		}
		if err := appendRange("projects", snap.projectsLen, func(i int) string { return next.Projects[i].ID }, func(i int) any { return next.Projects[i] }); err != nil {
			return nil, err
		}
	case "team.updated":
		index := snap.teamIndex
		if index < 0 || index >= len(next.Teams) {
			index = domain.TeamIndex(&next, aggregateID)
		}
		if index >= 0 && index < len(next.Teams) {
			team := next.Teams[index]
			var base any
			if index == snap.teamIndex {
				base = snap.oldTeam
			}
			if err := appendRecord("teams", team.ID, base, team); err != nil {
				return nil, err
			}
		}
		if settings, ok := next.TeamSettings[aggregateID]; ok {
			if !snap.hadSettings || !metadataTeamSettingsEqual(snap.oldSettings, settings) {
				var base any
				if snap.hadSettings {
					base = snap.oldSettings
				}
				if err := appendRecord("teamSettings", aggregateID, base, settings); err != nil {
					return nil, err
				}
			}
		}
	default:
		if settings, ok := next.TeamSettings[aggregateID]; ok {
			if !snap.hadSettings || !metadataTeamSettingsEqual(snap.oldSettings, settings) {
				var base any
				if snap.hadSettings {
					base = snap.oldSettings
				}
				if err := appendRecord("teamSettings", aggregateID, base, settings); err != nil {
					return nil, err
				}
			}
		}
		if err := appendRange("states", snap.statesLen, func(i int) string { return next.States[i].ID }, func(i int) any { return next.States[i] }); err != nil {
			return nil, err
		}
		index := snap.teamIndex
		if index >= 0 && index < len(next.Teams) && !metadataTeamEqual(snap.oldTeam, next.Teams[index]) {
			team := next.Teams[index]
			if err := appendRecord("teams", team.ID, snap.oldTeam, team); err != nil {
				return nil, err
			}
		}
		if snap.settingsOnly {
			return upserts, nil
		}
		for i, old := range snap.oldLabels {
			if i >= 0 && i < len(next.Labels) && !metadataLabelEqual(old, next.Labels[i]) {
				label := next.Labels[i]
				if err := appendRecord("labels", label.ID, old, label); err != nil {
					return nil, err
				}
			}
		}
		if err := appendRange("labels", snap.labelsLen, func(i int) string { return next.Labels[i].ID }, func(i int) any { return next.Labels[i] }); err != nil {
			return nil, err
		}
		if snap.scopeIDs != nil {
			drop := func(field, key string) {
				upserts = append(upserts, metadataRecordChange{field: field, key: key, drop: true})
			}
			if err := collectTeamSettingsCascade(aggregateID, snap, next, appendRecord, drop); err != nil {
				return nil, err
			}
		} else if err := appendRange("cycles", snap.cyclesLen, func(i int) string { return next.Cycles[i].ID }, func(i int) any { return next.Cycles[i] }); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, id := range append([]string{aggregateID}, snap.cycleIDs...) {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			settings, ok := next.CycleSettings[id]
			if !ok {
				continue
			}
			old, existed := snap.oldCycleSettings[id]
			if existed && old == settings {
				continue
			}
			var base any
			if existed {
				base = old
			}
			if err := appendRecord("cycleSettings", id, base, settings); err != nil {
				return nil, err
			}
		}
	}
	return upserts, nil
}

func collectExistingTeamImportUpdates(snap *teamMutationSnapshot, next domain.Bootstrap, appendRecord func(string, string, any, any) error) error {
	if len(snap.oldTeams) == 0 {
		return nil
	}
	previous := make(map[string]domain.Team, len(snap.oldTeams))
	for _, team := range snap.oldTeams {
		previous[team.ID] = team
	}
	limit := snap.teamsLen
	if limit > len(next.Teams) {
		limit = len(next.Teams)
	}
	for i := 0; i < limit; i++ {
		team := next.Teams[i]
		old, ok := previous[team.ID]
		if !ok {
			continue
		}
		if !metadataTeamEqual(old, team) {
			if err := appendRecord("teams", team.ID, old, team); err != nil {
				return err
			}
		}
		settings, hasSettings := next.TeamSettings[team.ID]
		oldSettings, hadSettings := snap.oldImportSettings[team.ID]
		if hasSettings && (!hadSettings || !metadataTeamSettingsEqual(oldSettings, settings)) {
			var base any
			if hadSettings {
				base = oldSettings
			}
			if err := appendRecord("teamSettings", team.ID, base, settings); err != nil {
				return err
			}
		}
	}
	return nil
}

func collectExistingUserImportUpdates(snap *teamMutationSnapshot, next domain.Bootstrap, appendRecord func(string, string, any, any) error) error {
	if len(snap.oldUsers) == 0 {
		return nil
	}
	previous := make(map[string]domain.User, len(snap.oldUsers))
	for _, user := range snap.oldUsers {
		previous[user.ID] = user
	}
	limit := snap.usersLen
	if limit > len(next.Users) {
		limit = len(next.Users)
	}
	for i := 0; i < limit; i++ {
		user := next.Users[i]
		old, ok := previous[user.ID]
		if !ok || metadataUserEqual(old, user) {
			continue
		}
		if err := appendRecord("users", user.ID, old, user); err != nil {
			return err
		}
	}
	return nil
}

func collectExistingProjectImportUpdates(snap *teamMutationSnapshot, next domain.Bootstrap, appendRecord func(string, string, any, any) error) error {
	if len(snap.oldProjects) == 0 {
		return nil
	}
	previous := make(map[string]domain.Project, len(snap.oldProjects))
	for _, project := range snap.oldProjects {
		previous[project.ID] = project
	}
	limit := snap.projectsLen
	if limit > len(next.Projects) {
		limit = len(next.Projects)
	}
	for i := 0; i < limit; i++ {
		project := next.Projects[i]
		old, ok := previous[project.ID]
		if !ok || metadataProjectEqual(old, project) {
			continue
		}
		if err := appendRecord("projects", project.ID, old, project); err != nil {
			return err
		}
	}
	return nil
}

func lenForField(next domain.Bootstrap, field string) int {
	switch field {
	case "states":
		return len(next.States)
	case "labels":
		return len(next.Labels)
	case "cycles":
		return len(next.Cycles)
	case "users":
		return len(next.Users)
	case "projects":
		return len(next.Projects)
	default:
		return 0
	}
}

// Mirror the original postcommit installation on a detached cold graph after
// SQL has selected merged/skipped rows, while preparation can still roll back.
func (s *SQLiteStore) prepareColdTeamWrite(ctx context.Context, tx *sqlTx, workspace string, next domain.Bootstrap, upserts []metadataRecordChange) error {
	installed := next
	merged := map[metadataRecordKey][]byte{}
	for _, change := range upserts {
		if change.skipped {
			merged[metadataRecordKey{change.field, change.key}] = nil
		} else if change.merged {
			merged[metadataRecordKey{change.field, change.key}] = change.raw
		}
	}
	if len(merged) > 0 {
		root := reflect.ValueOf(&installed).Elem()
		cloned := map[int]bool{}
		for key := range merged {
			field, _, ok := metadataRecordType(key.field)
			if !ok || cloned[field.index] {
				continue
			}
			cloned[field.index] = true
			value := root.Field(field.index)
			switch value.Kind() {
			case reflect.Slice:
				if value.IsNil() {
					continue
				}
				copy := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
				reflect.Copy(copy, value)
				value.Set(copy)
			case reflect.Map:
				if value.IsNil() {
					continue
				}
				copy := reflect.MakeMapWithSize(value.Type(), value.Len())
				iter := value.MapRange()
				for iter.Next() {
					copy.SetMapIndex(iter.Key(), iter.Value())
				}
				value.Set(copy)
			}
		}
		if err := s.setColdMetadataRecords(ctx, &installed, merged); err != nil {
			return err
		}
	}
	// Directory updates touch only json:"-" fields, which source preparation
	// already clears. The original postcommit path still applies them once.
	return s.prepareColdFullWrite(ctx, tx, workspace, collectionMetadata(installed))
}

// persistTeamMetadata writes a team write's records. cascade (a settings
// write's) also writes back, in the transaction that loaded them, the issue
// records its cascades changed. allowMoved decides about the parent teams that
// the members of a moved team join; nil lets them join.
func (s *SQLiteStore) persistTeamMetadata(ctx context.Context, tx *sqlTx, workspaceKey string, before map[string]domain.TeamSettings, next domain.Bootstrap, event *domain.DomainEvent, upserts []metadataRecordChange, membersChanged, teamMembersChanged bool, prepare func(*sqlTx) error, cascade *teamIssueCascade, allowMoved movedTeamMembers, moveMembers map[string]bool) (int64, error) {
	if cascade != nil {
		tx = cascade.tx
	}
	deleting := event != nil && event.Type == "team.deleted"
	if tx == nil {
		var err error
		if tx, err = s.db.BeginTx(ctx, s.recordTxOptions()); err != nil {
			return 0, err
		}
		defer tx.Rollback()
	}
	var err error
	var parentSettings map[string]domain.TeamSettings
	if event != nil && event.Type == "team.settings_updated" {
		var change map[string]json.RawMessage
		if json.Unmarshal(event.Payload, &change) == nil && change["parentTeamId"] != nil {
			if parentID := next.TeamSettings[event.AggregateID].ParentTeamID; parentID != "" {
				parentSettings, err = s.unchangedTeamParents(ctx, tx, workspaceKey, &next, parentID)
				if err != nil {
					return 0, err
				}
			}
		}
	}
	if cascade != nil && len(cascade.issues) > 0 {
		metadata := next
		metadata.Issues = nil
		// A record the cascade changed moves to its next version, as other
		// writers' cascades do, so a write based on the old one is refused.
		refs := newIssueReferences(metadata)
		for index := range cascade.issues {
			if !refs.equalOwned(cascade.base[cascade.issues[index].ID], cascade.issues[index]) {
				cascade.issues[index].Version++
			}
		}
		if cascade.written, err = s.writeIssueRecordBatch(ctx, tx, workspaceKey, cascade.issues, metadata, cascade.base); err != nil {
			return 0, err
		}
	}
	if event != nil && event.Type == "team.created" {
		if err := s.checkTeamCreator(ctx, tx, workspaceKey, &next, event.AggregateID); err != nil {
			return 0, err
		}
	}
	var owner *ResourceRead
	if deleting {
		owner = &ResourceRead{store: s}
		if s.coldParent != nil {
			owner.store = s.coldParent
		}
		defer owner.Close()
		// Row scratch, bounded SQL batches and metadata key/field lists.
		if err := owner.reserve(ctx, 1<<20+320*uint64(len(upserts))); err != nil {
			return 0, err
		}
	}
	// Fields stored inline (entries without unique IDs) have no rows: write
	// them whole as the legacy delta writer does, the rest row by row.
	var fields []string
	for _, change := range upserts {
		fields = append(fields, change.field)
	}
	if deleting {
		if err := lockTeamDeletion(ctx, tx, workspaceKey, next.Workspace.ID, event.AggregateID, upserts); err != nil {
			return 0, err
		}
	}
	inline, err := s.inlineMetadataFields(ctx, tx, workspaceKey, fields...)
	if err != nil {
		return 0, err
	}
	var deletion *teamIssueDeletion
	if deleting {
		if err := s.checkTeamPurge(ctx, tx, workspaceKey, event.AggregateID, slices.Contains(inline, "teams")); err != nil {
			return 0, err
		}
		deletion, err = readTeamIssueDeletion(ctx, tx, owner.store, workspaceKey, event.AggregateID)
		if err != nil {
			return 0, err
		}
		defer deletion.close()
		if err := lockTeamDeletionChildren(ctx, tx, workspaceKey, &deletion.ids, upserts, inline); err != nil {
			return 0, err
		}
	}
	rows, positions := upserts, []int(nil)
	if len(inline) > 0 {
		if err := s.writeInlineMetadataFields(ctx, tx, workspaceKey, next, inline); err != nil {
			return 0, err
		}
		rows = nil
		for index, change := range upserts {
			if !slices.Contains(inline, change.field) {
				rows = append(rows, change)
				positions = append(positions, index)
			}
		}
	}
	if event != nil && event.Type == "team.settings_updated" && tx.dialect != "sqlite" && tx.database.journalReady.Load() {
		// These are the patch's final canonical record writes. Give the journal
		// their stored bytes so it can project the catalog without rereading them.
		tx.journalCatalogInputs = make(map[recordJournalDirty]recordJournalCatalogInput, len(rows))
	}
	if err := writeMetadataRecordChanges(ctx, tx, workspaceKey, newIssueReferences(domain.Bootstrap{Users: next.Users}), rows); err != nil {
		return 0, err
	}
	if parentSettings != nil {
		gained, err := syncTeamAncestorMembers(ctx, tx, next, event.AggregateID, moveMembers)
		if err != nil {
			return 0, err
		}
		if allowMoved != nil {
			// A refusal rolls back the move and the memberships.
			if err := allowMoved(parentSettings, gained); err != nil {
				return 0, err
			}
		}
	}
	for index, position := range positions {
		upserts[position] = rows[index]
	}
	var removedIssues int64
	if deleting {
		removedIssues, err = deleteTeamOwnedIssueRecords(ctx, tx, workspaceKey, event.AggregateID, deletion)
		if err != nil {
			return 0, err
		}
		if next.Workspace.ID != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM team_memberships WHERE workspace_id=? AND team_id=?`, next.Workspace.ID, event.AggregateID); err != nil {
				return 0, err
			}
		}
	}
	if membersChanged {
		raw, err := json.Marshal(next.Members)
		if err != nil {
			return 0, err
		}
		if err := writeRootCollectionArray(ctx, tx, workspaceKey, "members", raw); err != nil {
			return 0, err
		}
	}
	if teamMembersChanged {
		raw, err := json.Marshal(next.TeamMembers)
		if err != nil {
			return 0, err
		}
		if err := writeRootCollectionArray(ctx, tx, workspaceKey, "teamMembers", raw); err != nil {
			return 0, err
		}
	}
	if event != nil {
		row := domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: []byte(event.Payload), PreviousValues: []byte(event.PreviousValues), CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: next.Workspace.ID}
		if tx.journalToken != "" {
			row.WorkspaceKey = workspaceKey
		}
		if event.Type == "team.settings_updated" || deleting {
			if err := tx.queueEstimateChanges(ctx, workspaceKey, before, next.TeamSettings); err != nil {
				return 0, err
			}
		}
		if _, err := insertDomainEvent(ctx, tx, row); err != nil {
			return 0, err
		}
	}
	viewerRaw, _ := json.Marshal(s.viewer)
	if len(viewerRaw) == 0 || string(viewerRaw) == "{}" {
		viewerRaw, _ = json.Marshal(next.Viewer)
	}
	if err := writeAccountMetadata(ctx, tx, workspaceKey, viewerRaw); err != nil {
		return 0, err
	}
	if prepare != nil {
		if err := prepare(tx); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	// The commit moved the metadata revision on, so the copy is stale even
	// with these records patched in: readers refill it.
	s.dropMetadataCache(ctx, workspaceKey)
	return removedIssues, nil
}

type metadataRecordChange struct {
	field      string
	key        string
	insert     bool
	drop       bool
	orderKnown bool // An issue move already read this row under its write lock.
	order      int
	raw        json.RawMessage
	// base is the record the writer loaded and changed into raw (nil: it saw
	// none). writeMetadataRecordChanges merges raw's change onto the row when
	// another write changed it since (rebaseMetadataRecordWrite).
	base json.RawMessage
	// merged: raw is a merge with another write's change, so the writer's
	// in-memory record must be replaced with it.
	merged bool
	// skipped: another write deleted the record meanwhile; it was not
	// written.
	skipped bool
}

// writeMetadataRecordChanges applies changes inside tx and records each
// upsert's collection order in changes, so the hot cache can mirror it. Each
// upsert is first rebased onto its row as stored (rebaseMetadataRecordWrite),
// in field then key order: changes then holds the merged records (merged), a
// record another write deleted meanwhile is left out, and a value both
// changed fails the write with a *metadataConflictError.
func writeMetadataRecordChanges(ctx context.Context, tx *sqlTx, workspace string, refs issueReferences, changes []metadataRecordChange) error {
	// A settings cascade deletes retired cycles before writing the new
	// settings. Include deletions in the canonical row pass as well.
	if tx.dialect != "sqlite" && slices.ContainsFunc(changes, func(c metadataRecordChange) bool { return c.drop && c.field == "cycles" }) {
		keys := make([]RecordKey, 0, len(changes))
		for _, change := range changes {
			keys = append(keys, RecordKey{change.field, change.key})
		}
		if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
			return err
		}
	}
	order := make([]int, 0, len(changes))
	for index, change := range changes {
		if !change.drop {
			order = append(order, index)
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := changes[order[i]], changes[order[j]]
		if a.field != b.field {
			return a.field < b.field
		}
		return a.key < b.key
	})
	skipped := map[int]bool{}
	for _, index := range order {
		change := &changes[index]
		raw, write, err := rebaseMetadataRecordWrite(ctx, tx, workspace, refs, change.field, change.key, change.base, change.raw)
		if err != nil {
			return err
		}
		if !write {
			skipped[index], change.skipped = true, true
			continue
		}
		if !bytes.Equal(raw, change.raw) {
			change.raw, change.merged = raw, true
		}
	}
	// A project fence holds these counters while checking policy. Reserve
	// them in field order before the first policy-changing statement.
	if tx.dialect != "sqlite" && (tx.database.journalReady.Load() || tx.captureApplication()) && len(changes) > 1 {
		for _, field := range orderedFenceableFields {
			if !slices.ContainsFunc(order, func(i int) bool { return !skipped[i] && changes[i].field == field }) {
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,?,0) ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version", workspace, field); err != nil {
				return err
			}
		}
	}
	upserts := make([]metadataRecordChange, 0, len(changes))
	positions := make([]int, 0, len(changes))
	for index, change := range changes {
		if skipped[index] {
			continue
		}
		if !change.drop {
			upserts = append(upserts, change)
			positions = append(positions, index)
			continue
		}
		if err := tx.deleteMetadataParentRow(ctx, workspace, metadataRecordKey{change.field, change.key}); err != nil {
			return err
		}
		if err := syncMetadataSearchDocument(ctx, tx, workspace, change.field, change.key, nil); err != nil {
			return err
		}
		if err := writeReleaseIssueRecords(ctx, tx, workspace, change.field, change.key, nil); err != nil {
			return err
		}
	}
	if err := writeMetadataRecordUpserts(ctx, tx, workspace, upserts); err != nil {
		return err
	}
	for index, position := range positions {
		changes[position].order = upserts[index].order
	}
	return nil
}

// A group changes the policy of each moved document in the same workspace.
type movedDocumentGroupKey struct{}

func writeMetadataRecordUpserts(ctx context.Context, tx *sqlTx, workspace string, upserts []metadataRecordChange) error {
	// A settings PATCH can change both rows for one team. Their rebases have
	// already locked them, and neither has a search or release projection.
	// One small upsert lets application capture read and journal both keys
	// together. New and large records keep the single-row path.
	batchTeamSettings := tx.journalCatalogInputs != nil && tx.captureApplication() && len(upserts) == 2 &&
		upserts[0].field == "teamSettings" && upserts[1].field == "teams" && upserts[0].key == upserts[1].key &&
		upserts[0].base != nil && upserts[1].base != nil && len(upserts[0].raw)+len(upserts[1].raw) <= 64<<10
	const insert = `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`
	const conflict = ` ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`
	var batchArgs []any

	// Only issue moves supply locked orders. Keep large and offloaded bodies
	// on the original path. Search follows the canonical write in input order.
	const documentRows, documentLimit = 32, 64 << 10
	var documents []any
	documentBytes := 0
	flushDocuments := func() error {
		n := len(documents) / 5
		if n == 0 {
			return nil
		}
		query := insert + strings.Repeat(",(?,?,?,?,?)", n-1) + conflict
		writeCtx := ctx
		if n > 1 {
			// Keep the transaction byte charge identical to n individual upserts.
			if err := tx.admitStatementWriteBytes(n*len(insert+conflict) - len(query)); err != nil {
				return err
			}
			if tx.captureApplication() {
				writeCtx = context.WithValue(ctx, movedDocumentGroupKey{}, true)
			}
		}
		if _, err := tx.ExecContext(writeCtx, query, documents...); err != nil {
			return err
		}
		for row := range slices.Chunk(documents, 5) {
			if err := syncMetadataSearchDocument(ctx, tx, workspace, "documents", row[2].(string), row[4].([]byte)); err != nil {
				return err
			}
		}
		clear(documents)
		documents = documents[:0]
		documentBytes = 0
		return nil
	}
	bases := map[string]int{}
	orderQuery := `SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`
	if tx.journalCatalogInputs != nil {
		orderQuery += ` FOR UPDATE`
	}
	for i, change := range upserts {
		// Limit both placeholders and total input, including keys and framing.
		size := len(workspace) + len(change.key) + len(change.raw) + 128
		group := change.orderKnown && change.field == "documents" && tx.dialect != "sqlite" &&
			tx.journalCatalogInputs == nil && len(upserts) > 1 && size <= documentLimit && issueKeyUsable(RecordKey{change.field, change.key})
		// The same target must never occur twice in one conflict update.
		for j := 2; j < len(documents); j += 5 {
			if documents[j] == change.key {
				group = false
				break
			}
		}
		if !group || len(documents) == documentRows*5 || documentBytes+size > documentLimit {
			if err := flushDocuments(); err != nil {
				return err
			}
		}
		var existing sql.NullInt64
		var err error
		if change.orderKnown {
			existing = sql.NullInt64{Int64: int64(change.order), Valid: true}
		} else if order, known := tx.recordJournalOrder(workspace, change.field, change.key); known {
			existing = sql.NullInt64{Int64: order, Valid: true}
		} else {
			err = tx.QueryRowContext(ctx, orderQuery, workspace, change.field, change.key).Scan(&existing)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		order := 0
		if existing.Valid {
			order = int(existing.Int64)
		} else {
			base, known := bases[change.field]
			if !known {
				var highest sql.NullInt64
				if err := tx.QueryRowContext(ctx, `SELECT MAX(collection_order) FROM workspace_metadata_records WHERE workspace_key=? AND field=?`, workspace, change.field).Scan(&highest); err != nil {
					return err
				}
				base = -1
				if highest.Valid {
					base = int(highest.Int64)
				}
			}
			base++
			bases[change.field] = base
			order = base
		}
		upserts[i].order = order
		// Metadata JSON is parsed in SQL (journal triggers, search), where
		// PostgreSQL refuses \u0000: as in writeMetadataRecordRow, NUL is dropped.
		change.raw = StripJSONNUL(change.raw)
		// The hot cache mirrors the row as stored.
		stored, err := offloadRecord(ctx, tx, workspace, change.field, change.raw)
		if err != nil {
			return err
		}
		upserts[i].raw = stored
		if group && bytes.Equal(stored, change.raw) {
			// Only a second row needs the packet check. Leave room for
			// encoding and application capture statements as in full writes.
			if len(documents) > 0 && tx.dialect == "mysql" {
				if err := tx.readImportPacket(ctx); err != nil {
					return err
				}
			}
			if tx.dialect != "mysql" || len(documents) == 0 || tx.importPacket >= 4<<20 {
				documents = append(documents, workspace, change.field, change.key, order, stored)
				documentBytes += size
				continue
			}
		}
		if err := flushDocuments(); err != nil {
			return err
		}
		if batchTeamSettings {
			batchArgs = append(batchArgs, workspace, change.field, change.key, order, stored)
		} else {
			if change.field == "projects" {
				if err := tx.checkProjectWriter(ctx, workspace); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, insert+conflict, workspace, change.field, change.key, order, stored); err != nil {
				return err
			}
		}
		if change.field == "labels" {
			if err := rejectDeletedIssueLabelIDs(ctx, tx, workspace, []string{change.key}); err != nil {
				return err
			}
		}
		if tx.journalCatalogInputs != nil && (batchTeamSettings || tx.journalToken != "") {
			dirty := recordJournalDirty{workspace: workspace, field: change.field, id: change.key, source: "workspace_metadata_records"}
			if tx.dialect == "postgres" {
				dirty.workspace, dirty.id = StripNUL(dirty.workspace), StripNUL(dirty.id)
			}
			tx.journalCatalogInputs[dirty] = recordJournalCatalogInput{raw: stored, order: existing}
		}
		if err := syncMetadataSearchDocument(ctx, tx, workspace, change.field, change.key, []byte(change.raw)); err != nil {
			return err
		}
		if err := writeReleaseIssueRecords(ctx, tx, workspace, change.field, change.key, []byte(change.raw)); err != nil {
			return err
		}
	}
	if batchTeamSettings {
		_, err := tx.ExecContext(ctx, insert+`,(?,?,?,?,?)`+conflict, batchArgs...)
		return err
	}
	return flushDocuments()
}

func writeRootCollectionArray(ctx context.Context, tx *sqlTx, workspace, field string, raw json.RawMessage) error {
	var encoded []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&encoded); err != nil {
		return err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &root); err != nil {
		return err
	}
	root[field] = raw
	if manifest, known := root[metadataCollectionsKey]; known {
		var shapes map[string]string
		if json.Unmarshal(manifest, &shapes) == nil {
			if shapes[field] == "array" && (bytes.Equal(raw, []byte("[]")) || bytes.Equal(raw, []byte("null"))) {
				return nil
			}
			if _, exists := shapes[field]; exists {
				delete(shapes, field)
				root[metadataCollectionsKey], _ = json.Marshal(shapes)
			}
		}
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return err
	}
	// The root JSON is parsed in SQL, where PostgreSQL refuses \u0000.
	encoded = StripJSONNUL(encoded)
	_, err = tx.ExecContext(ctx, `UPDATE workspace_states SET data=?,updated_at=? WHERE workspace_key=?`, encoded, formatStoredTime(time.Now()), workspace)
	return err
}

func equalTimePointer(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func metadataTeamEqual(a, b domain.Team) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Key == b.Key && a.Color == b.Color && a.Icon == b.Icon &&
		a.Private == b.Private && a.ExternalSource == b.ExternalSource && equalTimePointer(a.RetiredAt, b.RetiredAt) &&
		equalTimePointer(a.CreatedAt, b.CreatedAt) && equalTimePointer(a.UpdatedAt, b.UpdatedAt)
}

func metadataUserEqual(a, b domain.User) bool {
	return a.ID == b.ID && a.UserID == b.UserID && a.Name == b.Name && a.DisplayName == b.DisplayName &&
		a.JobTitle == b.JobTitle && a.Email == b.Email && a.AvatarURL == b.AvatarURL && a.Active == b.Active &&
		a.EmailVerified == b.EmailVerified && a.App == b.App && a.BuiltinAgent == b.BuiltinAgent &&
		a.OAuthClientID == b.OAuthClientID && slices.Equal(a.AppScopes, b.AppScopes) && slices.Equal(a.AppTeamIDs, b.AppTeamIDs) &&
		equalTimePointer(a.OutOfOfficeUntil, b.OutOfOfficeUntil)
}

func metadataProjectEqual(a, b domain.Project) bool {
	return a.ID == b.ID && a.Name == b.Name && a.SlugID == b.SlugID && a.Summary == b.Summary &&
		a.Description == b.Description && a.Icon == b.Icon && a.Color == b.Color && a.Priority == b.Priority &&
		a.Health == b.Health && a.Status.ID == b.Status.ID && a.Status.Name == b.Status.Name &&
		a.Status.Type == b.Status.Type && slices.Equal(a.TeamIDs, b.TeamIDs) && slices.Equal(a.MemberIDs, b.MemberIDs) &&
		equalStringPointer(a.StartDate, b.StartDate) && equalStringPointer(a.TargetDate, b.TargetDate)
}

func equalStringPointer(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func metadataLabelEqual(a, b domain.IssueLabel) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Color == b.Color && a.Description == b.Description &&
		a.IssueCount == b.IssueCount && a.Scope == b.Scope && a.ResourceType == b.ResourceType &&
		a.GroupID == b.GroupID && a.CreatorID == b.CreatorID && a.CreatedAt.Equal(b.CreatedAt) &&
		equalTimePointer(a.LastAppliedAt, b.LastAppliedAt) && equalTimePointer(a.ArchivedAt, b.ArchivedAt)
}

func metadataTeamSettingsEqual(a, b domain.TeamSettings) bool {
	return a.TeamID == b.TeamID && a.Description == b.Description && a.Timezone == b.Timezone &&
		a.EstimateType == b.EstimateType && a.EstimateAllowZero == b.EstimateAllowZero && a.EstimateExtended == b.EstimateExtended &&
		boolPointerEqual(a.EstimateCountUnestimated, b.EstimateCountUnestimated) && a.DefaultStateID == b.DefaultStateID &&
		a.DefaultIssueTemplateForMembersID == b.DefaultIssueTemplateForMembersID && a.DefaultIssueTemplateForNonMembersID == b.DefaultIssueTemplateForNonMembersID &&
		a.DefaultProjectTemplateID == b.DefaultProjectTemplateID &&
		a.DefaultPriority == b.DefaultPriority && a.IssueEmailEnabled == b.IssueEmailEnabled &&
		a.DetailedHistory == b.DetailedHistory && a.Access == b.Access &&
		a.MembershipRestriction == b.MembershipRestriction && a.SettingsPermission == b.SettingsPermission &&
		a.LabelPermission == b.LabelPermission && a.TemplatePermission == b.TemplatePermission &&
		a.AgentSkillPermission == b.AgentSkillPermission && a.LoopPermission == b.LoopPermission &&
		a.MemberPermission == b.MemberPermission && a.PinnedViewPermission == b.PinnedViewPermission && a.IssueSharingEnabled == b.IssueSharingEnabled && a.IssueSharingPermission == b.IssueSharingPermission && a.SlackChannelID == b.SlackChannelID &&
		a.SlackChannelName == b.SlackChannelName && maps.Equal(a.SlackNotifications, b.SlackNotifications) &&
		maps.Equal(a.PRAutomations, b.PRAutomations) && a.AutoCloseParents == b.AutoCloseParents &&
		a.AutoCloseSubIssues == b.AutoCloseSubIssues && a.AutoCloseStale == b.AutoCloseStale &&
		a.StaleMonths == b.StaleMonths && a.StaleStatusID == b.StaleStatusID &&
		a.AutoArchiveMonths == b.AutoArchiveMonths && a.ProgressOrder == b.ProgressOrder &&
		slices.Equal(a.ReleaseAutomations, b.ReleaseAutomations) && a.TriageEnabled == b.TriageEnabled &&
		a.TriageRequirePriority == b.TriageRequirePriority && a.TriageAction == b.TriageAction &&
		slices.Equal(a.TriageRules, b.TriageRules) && slices.Equal(a.TriageActionUserIDs, b.TriageActionUserIDs) &&
		slices.Equal(a.AgentSkills, b.AgentSkills) && slices.Equal(a.AgentConnectors, b.AgentConnectors) &&
		a.ProjectUpdatePrompt == b.ProjectUpdatePrompt && a.AgentGuidance == b.AgentGuidance && a.ResolvedSummaries == b.ResolvedSummaries &&
		a.ShowInitiatives == b.ShowInitiatives && a.InheritIssueEstimation == b.InheritIssueEstimation &&
		a.InheritWorkflowStatuses == b.InheritWorkflowStatuses && a.InheritProjectStatuses == b.InheritProjectStatuses &&
		a.InheritCycles == b.InheritCycles && a.ParentTeamID == b.ParentTeamID &&
		rawMessageMapEqual(a.IssueViewDefaults, b.IssueViewDefaults) && rawMessageMapEqual(a.IssueViewInsights, b.IssueViewInsights)
}

func rawMessageMapEqual(a, b map[string]json.RawMessage) bool {
	return maps.EqualFunc(a, b, func(left, right json.RawMessage) bool { return bytes.Equal(left, right) })
}

func boolPointerEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
