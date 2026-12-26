package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) AddProjectResource(ctx context.Context, workspace, id string, payload domain.ProjectResourceMutationInput, mutate func(*domain.Bootstrap) error) error {
	return s.writeProjectResources(ctx, workspace, id, "", "project.resource_created", payload, mutate, func() error {
		return s.MutateWorkspace(ctx, workspace, "project.resource_created", id, payload, mutate)
	})
}

func (s *SQLiteStore) RemoveProjectResource(ctx context.Context, workspace, id, resourceID string, mutate func(*domain.Bootstrap) error) error {
	payload := map[string]string{"id": resourceID}
	return s.writeProjectResources(ctx, workspace, id, resourceID, "project.resource_deleted", payload, mutate, func() error {
		return s.MutateWorkspace(ctx, workspace, "project.resource_deleted", id, payload, mutate)
	})
}

func (s *SQLiteStore) writeProjectResources(ctx context.Context, workspace, id, resourceID, event string, payload any, mutate func(*domain.Bootstrap) error, legacy func() error) error {
	if !s.SmallRecordWritesEnabled() || id == "" || !utf8.ValidString(id) || !validMetadataKey(RecordKey{Kind: "projects", ID: id}) {
		return legacy()
	}
	_, keyed := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential)
	actor, hasActor := actorFromContext(ctx)
	audit, hasAudit := AuditRequestFrom(ctx)
	if hasAudit && audit.UserID != "" && (!hasActor || audit.UserID != actor.ID) {
		return ErrAuthForbidden
	}
	if !projectWriterCredentialed(ctx, actor) || !keyed && hasAudit && audit.ActorType != "" && audit.ActorType != AuditActorUser {
		return ErrAuthForbidden
	}
	err := s.smallRecordWrite(ctx, workspace, keyed, func(ctx context.Context, a *smallRecordAttempt) error {
		f, err := a.beginProjectResourceFence(ctx, id)
		if err != nil {
			return err
		}
		if f == nil || resourceID != "" && !slices.ContainsFunc(f.project.Resources, func(link domain.ProjectResource) bool { return link.ID == resourceID }) {
			return mutate(&domain.Bootstrap{})
		}
		if keyed && f.revision != a.base.revision {
			return errMutationCopyStale
		}
		a.base.revision = f.revision
		var data domain.Bootstrap
		if err := f.authorize(ctx, a, &data); err != nil {
			return err
		}
		actor := data
		// Keep the event preimage independent of in-place deletion by the callback.
		prior := f.project
		data.Projects = []domain.Project{{ID: id, SlugID: prior.SlugID, Position: prior.Position, Resources: slices.Clone(prior.Resources), UpdatedAt: prior.UpdatedAt}}
		if err := mutate(&data); err != nil {
			return err
		}
		if len(data.Projects) != 1 || data.Projects[0].ID != id {
			return ErrBoundedMetadataCoverage
		}
		updated := prior
		updated.Resources, updated.UpdatedAt = data.Projects[0].Resources, data.Projects[0].UpdatedAt
		// New links have the same wire representation as loaded links.
		// Keep the stored row, event preimage and next installed edit in sync.
		for i := range updated.Resources {
			if updated.Resources[i].PinnedTeamIDs == nil {
				updated.Resources[i].PinnedTeamIDs = []string{}
			}
		}
		if !keyed {
			// A different local write can publish during the callback. Reapply
			// this key to that winner and let Install compare the retained base.
			current, err := s.retainMetadataLogicalSource(ctx, a.workspace)
			if err != nil {
				return err
			}
			if current.Stamp().workspaceID != a.base.workspaceID {
				current.Release()
				return ErrResourceAccessChanged
			}
			a.owner.source.Release()
			a.source, a.owner.source = current, current
		}
		if !validProjectWorkspace(a.base.workspaceID) {
			return ErrMetadataRecordQuery
		}
		exact := a.source.Stamp() == a.base && !a.source.behind.Load()
		patch, err := a.prepareRecordJSONPatch(ctx, "projects", f.physicalKey(), []string{"resources", "updatedAt"}, []any{updated.Resources, updated.UpdatedAt})
		if err != nil {
			return err
		}
		prior = f.project
		updated.Lead, updated.Creator, updated.CreatorID = prior.Lead, prior.Creator, prior.CreatorID
		updated.Comments, updated.DescriptionRevisions, updated.Milestones = prior.Comments, prior.DescriptionRevisions, prior.Milestones
		// A certified local install since the header read can also take the
		// two-field patch. The project version is checked again under lock.
		// Never replace a lagging copy with a header lacking its histories.
		overlay := exact || !a.source.behind.Load() && metadataStampPrecedes(a.base, a.source.Stamp())
		var candidate *metadataLogicalSource
		if overlay {
			candidate, err = f.resourceCandidate(ctx, a, updated, overlay)
			if err != nil {
				return err
			}
		} else if keyed {
			return errMutationCopyStale
		}
		a.fenceRecipients = true
		return a.commitResolvedEvent(ctx, candidate, event, id, payload, func(before bool) (metadataAggregateNode, error) {
			if before {
				return metadataAggregateNativeNode{reflect.ValueOf(prior)}, nil
			}
			return metadataAggregateNativeNode{reflect.ValueOf(updated)}, nil
		}, func() error {
			if err := f.lock(ctx, a, actor); err != nil {
				return err
			}
			a.recordFenced = !keyed
			if err := a.tx.checkProjectWriter(ctx, a.workspace); err != nil {
				return err
			}
			if a.tx.projectRoot.id != a.base.workspaceID {
				return ErrConcurrentWrite
			}
			return patch()
		}, nil)
	})
	if errors.Is(err, ErrMetadataFieldInline) {
		return legacy()
	}
	return err
}

func (f *projectResourceFence) candidate(ctx context.Context, a *smallRecordAttempt, updated domain.Project) (*metadataLogicalSource, error) {
	return f.resourceCandidate(ctx, a, updated, a.source.Stamp() == a.base && !a.source.behind.Load())
}

func (f *projectResourceFence) resourceCandidate(ctx context.Context, a *smallRecordAttempt, updated domain.Project, exact bool) (*metadataLogicalSource, error) {
	if !exact {
		// Replace only the named key. An earlier incarnation of this project
		// can occupy a different ordinal, or be absent altogether. Replacing
		// one complete project cannot certify the rest of the workspace.
		scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: updated.ID}}}
		return a.source.Fork(WithScopedSelectionWrite(ctx), domain.Bootstrap{}, domain.Bootstrap{Projects: []domain.Project{updated}}, scope, a.source.Stamp(), map[metadataRecordKey]int{{"projects", updated.ID}: f.order})
	}
	ordinal, _, err := findProjectWriteNode(ctx, a.source, updated.ID)
	if err != nil {
		return nil, err
	}
	changes := map[string]reflect.Value{
		"Resources": reflect.ValueOf(updated.Resources), "UpdatedAt": reflect.ValueOf(updated.UpdatedAt),
	}
	candidate, err := a.replaceFields(ctx, "projects", ordinal, changes)
	if err != nil {
		return nil, err
	}
	field, _, _ := metadataLogicalField("projects")
	if prior := a.source.fields[field].documentProjectIndex(); prior != nil {
		if _, err := buildDocumentProjectIndex(ctx, candidate, prior, []residentRecordChange{{field: "projects", ordinal: ordinal, after: updated}}, false); err != nil {
			candidate.Release()
			return nil, err
		}
	}
	return candidate, nil
}

func findProjectWriteNode(ctx context.Context, source *metadataLogicalSource, id string) (int, metadataLogicalNode, error) {
	field, _, _ := metadataLogicalField("projects")
	if index := source.fields[field].documentProjectIndex(); index != nil {
		matches := index.projects[id]
		if len(matches) == 1 {
			return matches[0], index.rows[matches[0]].node, nil
		}
		return 0, metadataLogicalNode{}, ErrMetadataFieldInline
	}
	var ordinal int
	var result metadataLogicalNode
	err := scopedImageVisit(ctx, source, "projects", func(i int, node metadataLogicalNode) error {
		key, err := issueHotField(ctx, node, "ID")
		if err != nil {
			return err
		}
		match, err := key.StringEqual(ctx, id)
		if !match || err != nil {
			return err
		}
		ordinal, result = i, node
		return ErrMetadataIterationDone
	})
	if errors.Is(err, ErrMetadataIterationDone) {
		return ordinal, result, nil
	}
	if err == nil {
		err = ErrConcurrentWrite
	}
	return 0, metadataLogicalNode{}, err
}

// CreateProjectRecord uses the existing creation callback with the exact next
// position and its selected inputs. Templates can also migrate and create
// issues and continue to use the template writer's issue-family contract.
func (s *SQLiteStore) CreateProjectRecord(ctx context.Context, workspace string, input domain.ProjectMutationInput, mutate func(*domain.Bootstrap, *float64) (string, error)) error {
	const event = "project.created"
	legacy := func() error {
		return s.MutateWorkspaceWithAggregate(ctx, workspace, event, input, func(data *domain.Bootstrap) (string, error) {
			return mutate(data, nil)
		})
	}
	// Links to initiatives also edit the initiatives' project lists.
	if !s.SmallRecordWritesEnabled() || input.TemplateID != "" || len(input.Initiatives) != 0 {
		return legacy()
	}
	simple := simpleProjectCreate(ctx, input)
	_, keyed := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential)
	_, session := ctx.Value(projectResourceSessionKey{}).(projectResourceSession)
	_, run := ctx.Value(projectResourceRunScopeKey{}).(projectResourceRunScope)
	// Only a server without authentication leaves the team to the callback. A
	// request with a credential to recheck stays with the fence.
	defaultTeam := simple && len(input.TeamIDs) == 0 && !keyed && !session && !run
	if simple {
		actor, _ := actorFromContext(ctx)
		audit, hasAudit := AuditRequestFrom(ctx)
		if !projectWriterCredentialed(ctx, actor) || hasAudit && (audit.UserID != "" && audit.UserID != actor.ID || !keyed && audit.ActorType != "" && audit.ActorType != AuditActorUser) {
			return ErrAuthForbidden
		}
	}
	create := func(ctx context.Context, a *smallRecordAttempt) error {
		var sqliteEpoch string
		var f *projectCreateFence
		var data domain.Bootstrap
		var position float64
		var err error
		if simple {
			f, data, position, err = a.prepareProjectCreate(ctx, input, keyed)
			if err != nil {
				return err
			}
		} else {
			if a.tx.dialect == "sqlite" {
				sqliteEpoch, err = readAuthzEpoch(ctx, a.tx, a.base.workspaceID)
				if err != nil {
					return err
				}
			}
			index, err := buildDocumentProjectIndex(ctx, a.source, nil, nil, false)
			if err != nil {
				return err
			}
			if index == nil {
				return ErrMetadataFieldInline
			}
			data, err = a.projectCreateInputs(ctx, input, index)
			if err != nil {
				return err
			}
			position = index.nextPosition
		}
		id, err := mutate(&data, &position)
		if err != nil {
			return err
		}
		if len(data.Projects) == 0 || id == "" || data.Projects[0].ID != id {
			return ErrBoundedMetadataCoverage
		}
		newProject := data.Projects[0]
		if f != nil {
			if defaultTeam && len(newProject.TeamIDs) != 0 {
				return errProjectCreateDefaultTeam
			}
			if err := f.validate(newProject, data); err != nil {
				return err
			}
			a.fenceRecipients = true
			a.recordFenced = f.point
			if a.recordFenced {
				current, err := s.retainMetadataLogicalSource(ctx, a.workspace)
				if err != nil {
					return err
				}
				if current.Stamp().workspaceID != a.base.workspaceID {
					current.Release()
					return ErrResourceAccessChanged
				}
				defer a.owner.source.Release() // Retain the rank index through the locking check.
				a.source, a.owner.source = current, current
			}
		}
		index, err := buildDocumentProjectIndex(ctx, a.source, nil, nil, false)
		if err != nil {
			return err
		}
		if index == nil {
			return ErrMetadataFieldInline
		}
		if len(index.projects[id]) != 0 {
			if a.source.Stamp() != a.base || a.source.behind.Load() {
				return errMutationCopyStale
			}
			return ErrConcurrentWrite
		}
		if a.tx.preparation {
			// No preparation reader or writer is held across the callback.
			tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				return err
			}
			a.tx = tx
			if err := a.tx.beginRecordJournal(ctx); err != nil {
				return err
			}
		}
		project, err := a.prepareProjectArrayInsert(ctx, "projects", id, newProject, true, 0)
		if err != nil {
			return err
		}
		relations := make([]func() error, 0, len(data.ProjectRelations))
		for i, relation := range data.ProjectRelations {
			insert, err := a.prepareProjectArrayInsert(ctx, "projectRelations", relation.ID, relation, false, i)
			if err != nil {
				return err
			}
			relations = append(relations, insert)
		}
		frames, err := newMetadataLogicalBuilderIn(ctx, a.source.spoolGroup())
		if err != nil {
			return err
		}
		defer frames.Close()
		candidate, err := a.source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			overlay := portfolioCollection{base: node}
			switch name {
			case "projects":
				overlay.first = []metadataAggregateNode{legacyMetadataWriteNativeRecord{reflect.ValueOf(newProject)}}
			case "projectRelations":
				for _, relation := range data.ProjectRelations {
					overlay.last = append(overlay.last, legacyMetadataWriteNativeRecord{reflect.ValueOf(relation)})
				}
			}
			if len(overlay.first)+len(overlay.last) == 0 {
				return metadataAggregateStoredNode{node}, false, nil
			}
			shape, err := legacyDiscussionShape(frames, node.typ, false)
			overlay.shape = shape
			return overlay, true, err
		})
		if err != nil {
			return err
		}
		var check func() error
		if a.tx.dialect == "mysql" {
			// A create writes new records. Recheck membership at commit so
			// these inserts and their journal changes do not hold the grants.
			actor := data
			if f != nil {
				actor = f.actor
			}
			check = func() error { return a.lockProjectActor(ctx, actor, true, true) }
		}
		if f != nil && f.point {
			membership := check
			check = func() error {
				if membership != nil {
					if err := membership(); err != nil {
						return err
					}
				}
				return f.checkOrder(ctx, a, id)
			}
		}
		return a.commitResolvedEvent(ctx, candidate, event, id, input, func(prior bool) (metadataAggregateNode, error) {
			if prior {
				return nil, nil
			}
			return metadataAggregateNativeNode{reflect.ValueOf(newProject)}, nil
		}, func() error {
			if f != nil {
				if err := f.lock(ctx, a, id); err != nil {
					return err
				}
				return project()
			}
			if a.tx.dialect == "sqlite" {
				if err := a.reserveSQLiteProjectWrite(ctx, sqliteEpoch); err != nil {
					return err
				}
			}
			if check == nil {
				if err := a.lockProjectActor(ctx, data, true, false); err != nil {
					return err
				}
			}
			keys := projectLinkKeys(newProject.LabelIDs, newProject.DependencyIDs, nil)
			for _, relation := range data.ProjectRelations {
				for _, other := range []string{relation.ProjectID, relation.RelatedProjectID} {
					if other != "" && other != id {
						keys = append(keys, RecordKey{"projects", other})
					}
				}
			}
			if err := checkProjectLinks(ctx, a.tx, workspace, keys); err != nil {
				return err
			}
			if err := project(); err != nil {
				return err
			}
			for _, insert := range relations {
				if err := insert(); err != nil {
					return err
				}
			}
			return nil
		}, check)
	}
	initial := s.recordTxOptions()
	if simple && s.dialect == "sqlite" {
		initial = sqlitePreparation
	}
	err := s.smallRecordAttempts(ctx, workspace, !simple || keyed, initial, create)
	if errors.Is(err, errProjectCreateDefaultTeam) {
		simple = false
		err = s.smallRecordWrite(ctx, workspace, true, create)
	}
	if errors.Is(err, ErrMetadataFieldInline) {
		return legacy()
	}
	return err
}

func (a *smallRecordAttempt) reserveSQLiteProjectWrite(ctx context.Context, epoch string) error {
	restarted, err := a.startSQLiteProjectWrite(ctx)
	if err != nil || !restarted {
		return err
	}
	tx := a.tx
	stamp, currentEpoch, err := a.store.accessStampAndEpochFrom(ctx, tx, a.workspace)
	if err != nil {
		return err
	}
	if stamp != a.base {
		return errMutationCopyStale
	}
	if currentEpoch != epoch {
		return ErrConcurrentWrite
	}
	return checkRecordJournalCoverage(ctx, tx, a.workspace)
}

func (a *smallRecordAttempt) projectCreateInputs(ctx context.Context, input domain.ProjectMutationInput, index *documentProjectIndex) (domain.Bootstrap, error) {
	data := domain.Bootstrap{}
	fields := []string{"workspace", "viewer", "teams", "projectStatuses"}
	if input.LabelIDs != nil {
		fields = append(fields, "labels", "labelGroups", "teamSettings", "teamParents")
	}
	if len(input.Initiatives)+len(input.Customers) != 0 {
		fields = append(fields, "workspaceSettings")
	}
	if err := portfolioReadFields(ctx, a.owner, a.source, &data, fields...); err != nil {
		return data, err
	}
	if actor, found := actorFromContext(ctx); found {
		if err := a.readActorRole(ctx, &data, actor, ""); err != nil {
			return data, err
		}
		if err := a.readMemberTeams(ctx, actor.ID, func(id string) { data.ViewerTeamIDs = append(data.ViewerTeamIDs, id) }); err != nil {
			return data, err
		}
	}
	profile := portfolioProjectImage{input: input}
	if err := profile.readUsers(ctx, a.owner, a.source, &data); err != nil {
		return data, err
	}
	if len(data.Users) != 0 {
		data.FormerMembers = a.store.formerMemberLookup(ctx, a.tx, &data)
	}
	if len(data.ProjectStatuses) == 0 && len(index.rows) > 0 {
		value, err := a.owner.projectNode(ctx, index.rows[0].node, "Status")
		if err != nil {
			return data, err
		}
		data.ProjectStatuses = []domain.ProjectStatus{value.Interface().(domain.Project).Status}
	}
	for _, id := range input.DependencyIDs {
		if id = strings.TrimSpace(id); len(index.projects[id]) > 0 {
			data.Projects = append(data.Projects, domain.Project{ID: id})
		}
	}
	for _, relation := range input.DependencyRelations {
		if id := strings.TrimSpace(relation.ProjectID); len(index.projects[id]) > 0 {
			data.Projects = append(data.Projects, domain.Project{ID: id})
		}
	}
	return data, (&boundedDiscussionAttempt{owner: a.owner}).reserveCallback(ctx, data, input)
}

// Recheck the inputs used by the unlocked callback before making a write.
func (a *smallRecordAttempt) lockProjectActor(ctx context.Context, data domain.Bootstrap, checkTeams, nowait bool) error {
	actor, found := actorFromContext(ctx)
	if !found {
		return nil
	}
	if !checkTeams {
		var live domain.Bootstrap
		if err := a.tx.measureWriteLock(ctx, func() error { return a.loadActorRole(ctx, &live, actor) }); err != nil {
			return PreWriteDatabaseError(err)
		}
		if live.ViewerRole != data.ViewerRole {
			return ErrConcurrentWrite
		}
		return nil
	}
	// Compare the grants in the same statement that locks the active member.
	// Build the comparison set before taking the lock.
	teams := make(map[string]bool, len(data.ViewerTeamIDs))
	for _, id := range data.ViewerTeamIDs {
		teams[id] = true
	}
	lock := a.shareLock
	if lock != "" {
		lock += " OF m"
	}
	if nowait {
		// Lock the member and the grants it used. A concurrent policy
		// writer can already hold one and need a row this create wrote.
		lock = " FOR SHARE NOWAIT"
	}
	lockError := func(err error) error {
		if nowait && DatabaseErrorCode(err) == "mysql_3572" {
			return errors.Join(ErrConcurrentWrite, err)
		}
		return PreWriteDatabaseError(err)
	}
	var rows *sql.Rows
	err := a.tx.measureWriteLock(ctx, func() error {
		var err error
		rows, err = a.tx.QueryContext(ctx, `SELECT m.role,m.status,t.team_id FROM workspace_memberships m
			LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id
			WHERE m.workspace_id=? AND m.user_id=?`+lock, a.base.workspaceID, actor.ID)
		return err
	})
	if err != nil {
		return lockError(err)
	}
	defer rows.Close()
	active := false
	for rows.Next() {
		var role, status string
		var team sql.NullString
		if err := rows.Scan(&role, &status, &team); err != nil {
			return lockError(err)
		}
		if status != "active" {
			return ErrAuthForbidden
		}
		active = true
		if role != data.ViewerRole || team.Valid && !teams[team.String] {
			return ErrConcurrentWrite
		}
		delete(teams, team.String)
	}
	if err := rows.Err(); err != nil {
		return lockError(err)
	}
	if !active {
		return ErrAuthForbidden
	}
	if len(teams) > 0 {
		return ErrConcurrentWrite
	}
	return nil
}

func (a *smallRecordAttempt) prepareProjectArrayInsert(ctx context.Context, kind, id string, value any, prepend bool, offset int) (func() error, error) {
	var shape sql.NullString
	order, step := "DESC", 1
	if prepend {
		order, step = "ASC", -1
	}
	var boundary sql.NullInt64
	err := a.tx.QueryRowContext(ctx, `SELECT `+a.store.jsonText("data", metadataCollectionsKey+"."+kind)+`,
		(SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? ORDER BY collection_order `+order+` LIMIT 1)
		FROM workspace_states WHERE workspace_key=?`, a.workspace, kind, a.workspace).Scan(&shape, &boundary)
	if err != nil {
		return nil, err
	}
	if !boundary.Valid {
		// The first record starts at zero, as in the full writer.
		step = 0
	}
	if err := (&boundedDiscussionAttempt{owner: a.owner}).reserveValue(ctx, value); err != nil {
		return nil, err
	}
	raw, err := marshalMetadataRecord(value)
	if err != nil {
		return nil, err
	}
	return func() error {
		if shape.String != "array" {
			if err := ensureOAuthMetadataShape(ctx, a.tx, a.workspace, kind, "array", a.lock); err != nil {
				return err
			}
		}
		return writeOwnedMetadataRecordRow(ctx, a.store, a.tx, a.workspace, metadataRecordKey{kind, id}, metadataRecord{order: int(boundary.Int64) + step + offset, data: raw}, nil)
	}, nil
}

// If the read snapshot expired, the caller must recheck its own inputs
// under the replacement transaction's SQLite writer reservation.
func (a *smallRecordAttempt) startSQLiteProjectWrite(ctx context.Context) (bool, error) {
	if err := a.tx.beginRecordJournal(ctx); !sqliteBusy(err) {
		return false, err
	}
	// A concurrent SQLite writer can invalidate the read snapshot. Keep the
	// prepared project if its metadata and policy are still current. The first
	// statement of the replacement transaction can wait for the writer slot.
	if err := a.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return false, err
	}
	tx, err := a.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	a.tx = tx
	if err := tx.beginRecordJournal(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func projectLinkKeys(labels, dependencies []string, relations []domain.ProjectDependencyRelationInput) []RecordKey {
	var keys []RecordKey
	add := func(kind, id string) {
		if id = strings.TrimSpace(id); id != "" {
			keys = append(keys, RecordKey{kind, id})
		}
	}
	for _, id := range labels {
		add("labels", id)
	}
	for _, id := range dependencies {
		add("projects", id)
	}
	for _, relation := range relations {
		add("projects", relation.ProjectID)
	}
	return keys
}

// Share only the rows selected for the link. Inline collections have no
// separate rows and continue to use the root document's revision.
func checkProjectLinks(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey) error {
	if len(keys) == 0 {
		return nil
	}
	missing, err := lockReferencedRecords(ctx, tx, workspace, keys)
	if err != nil {
		return err
	}
	for _, key := range missing {
		backed, err := metadataFieldRecordBacked(ctx, tx, workspace, key.Kind, reflect.TypeFor[[]string]())
		if err != nil {
			return err
		}
		if backed {
			return errMutationCopyStale
		}
	}
	return nil
}
