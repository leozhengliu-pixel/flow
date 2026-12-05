package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"reflect"
	"strings"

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
	if !s.SmallRecordWritesEnabled() {
		return legacy()
	}
	err := s.smallRecordWrite(ctx, workspace, false, func(ctx context.Context, a *smallRecordAttempt) error {
		if resourceID != "" {
			present, err := a.projectResourcePresent(ctx, id, resourceID)
			if err != nil {
				return err
			}
			if !present {
				return mutate(&domain.Bootstrap{})
			}
		}
		var data domain.Bootstrap
		if actor, found := actorFromContext(ctx); found {
			if err := a.loadActorRole(ctx, &data, actor); err != nil {
				return PreWriteDatabaseError(err)
			}
		}
		err := a.tx.measureWriteLock(ctx, func() error { return a.lockRecord(ctx, "projects", id) })
		if errors.Is(err, sql.ErrNoRows) {
			inline, err := metadataFieldStoredInline(ctx, a.tx, a.tx.dialect, a.workspace, "projects")
			if err != nil {
				return err
			}
			if inline {
				return ErrMetadataFieldInline
			}
			return mutate(&domain.Bootstrap{})
		}
		if err != nil {
			return err
		}
		if err := a.current(ctx); err != nil {
			return err
		}
		ordinal, node, err := findProjectWriteNode(ctx, a.source, id)
		if err != nil {
			return err
		}
		value, err := a.owner.projectNode(ctx, node, "ID", "SlugID", "Position", "Resources", "UpdatedAt")
		if err != nil {
			return err
		}
		data.Projects = []domain.Project{value.Interface().(domain.Project)}
		if err := mutate(&data); err != nil {
			return err
		}
		updated := data.Projects[0]
		if err := a.patchRecordJSON(ctx, "projects", id, []string{"resources", "updatedAt"}, []any{updated.Resources, updated.UpdatedAt}); err != nil {
			return err
		}
		changes := map[string]reflect.Value{
			"Resources": reflect.ValueOf(updated.Resources), "UpdatedAt": reflect.ValueOf(updated.UpdatedAt),
		}
		candidate, err := a.replaceFields(ctx, "projects", ordinal, changes)
		if err != nil {
			return err
		}
		field, _, _ := metadataLogicalField("projects")
		if prior := a.source.fields[field].documentProjectIndex(); prior != nil {
			if _, err := buildDocumentProjectIndex(ctx, candidate, prior, []residentRecordChange{{field: "projects", ordinal: ordinal, after: updated}}, false); err != nil {
				candidate.Release()
				return err
			}
		}
		// Realtime uses the project header; legacy progress arrays have their
		// own history endpoint. Leave them in SQL and the installed source.
		before := make(map[string]reflect.Value, len(legacyProgressHistoryFields))
		for _, name := range legacyProgressHistoryFields {
			field, _ := node.typ.FieldByName(name)
			before[name] = reflect.Zero(field.Type)
		}
		after := maps.Clone(before)
		maps.Copy(after, changes)
		return a.commitResolvedEvent(ctx, candidate, event, id, payload, func(prior bool) (metadataAggregateNode, error) {
			if prior {
				return legacyDiscussionNativeDelta{base: node, changed: before}, nil
			}
			return legacyDiscussionNativeDelta{base: node, changed: after}, nil
		})
	})
	if errors.Is(err, ErrMetadataFieldInline) {
		return legacy()
	}
	return err
}

// Probe only the requested project so a missing resource can return before
// taking a row lock or walking the installed project collection.
func (a *smallRecordAttempt) projectResourcePresent(ctx context.Context, id, resourceID string) (bool, error) {
	match := `EXISTS (SELECT 1 FROM json_each(data,'$.resources') r WHERE json_extract(r.value,'$.id')=?)`
	switch a.tx.dialect {
	case "mysql":
		match = `JSON_CONTAINS(JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.resources'),JSON_OBJECT('id',?))`
	case "postgres":
		match = `flow_utf8(data)::jsonb->'resources' @> jsonb_build_array(jsonb_build_object('id',?::text))`
	}
	var found int
	err := a.tx.QueryRowContext(ctx, `SELECT CASE WHEN `+match+` THEN 1 ELSE 0 END FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND `+a.store.metadataRecordKeyEquals("record_key", "?"),
		resourceID, a.workspace, id).Scan(&found)
	if !errors.Is(err, sql.ErrNoRows) {
		return found != 0, err
	}
	inline, err := metadataFieldStoredInline(ctx, a.tx, a.tx.dialect, a.workspace, "projects")
	if inline && err == nil {
		return false, ErrMetadataFieldInline
	}
	return false, err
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
	if !s.SmallRecordWritesEnabled() || input.TemplateID != "" {
		return legacy()
	}
	err := s.smallRecordWrite(ctx, workspace, true, func(ctx context.Context, a *smallRecordAttempt) error {
		index, err := buildDocumentProjectIndex(ctx, a.source, nil, nil, false)
		if err != nil {
			return err
		}
		if index == nil {
			return ErrMetadataFieldInline
		}
		data, err := a.projectCreateInputs(ctx, input, index)
		if err != nil {
			return err
		}
		position := index.nextPosition
		id, err := mutate(&data, &position)
		if err != nil {
			return err
		}
		if len(data.Projects) == 0 || id == "" || data.Projects[0].ID != id {
			return ErrBoundedMetadataCoverage
		}
		newProject := data.Projects[0]
		if err := a.insertProjectArray(ctx, "projects", id, newProject, true); err != nil {
			return err
		}
		for _, relation := range data.ProjectRelations {
			if err := a.insertProjectArray(ctx, "projectRelations", relation.ID, relation, false); err != nil {
				return err
			}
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
		return a.commitEvent(ctx, candidate, event, id, input)
	})
	if errors.Is(err, ErrMetadataFieldInline) {
		return legacy()
	}
	return err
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
	a.measureActor = true
	if err := a.loadActor(ctx, &data); err != nil {
		return data, err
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

func (a *smallRecordAttempt) insertProjectArray(ctx context.Context, kind, id string, value any, prepend bool) error {
	var shape sql.NullString
	if err := a.tx.QueryRowContext(ctx, `SELECT `+a.store.jsonText("data", metadataCollectionsKey+"."+kind)+` FROM workspace_states WHERE workspace_key=?`, a.workspace).Scan(&shape); err != nil {
		return err
	}
	if shape.String != "array" {
		if err := ensureOAuthMetadataShape(ctx, a.tx, a.workspace, kind, "array", a.lock); err != nil {
			return err
		}
	}
	order, step := "DESC", 1
	if prepend {
		order, step = "ASC", -1
	}
	var boundary int
	err := a.tx.QueryRowContext(ctx, `SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? ORDER BY collection_order `+order+` LIMIT 1`, a.workspace, kind).Scan(&boundary)
	if errors.Is(err, sql.ErrNoRows) {
		// The first record starts at zero, as in the full writer.
		step = 0
	} else if err != nil {
		return err
	}
	if err := (&boundedDiscussionAttempt{owner: a.owner}).reserveValue(ctx, value); err != nil {
		return err
	}
	raw, err := marshalMetadataRecord(value)
	if err != nil {
		return err
	}
	return writeOwnedMetadataRecordRow(ctx, a.store, a.tx, a.workspace, metadataRecordKey{kind, id}, metadataRecord{order: boundary + step, data: raw}, nil)
}
