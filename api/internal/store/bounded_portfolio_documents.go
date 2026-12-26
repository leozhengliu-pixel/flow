package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// UpdatePortfolioProject owns project edits that need content, dependent
// document headers, or native references outside the record-key format.
func (s *SQLiteStore) UpdatePortfolioProject(ctx context.Context, workspace, id string, input domain.ProjectMutationInput, mutate func(*domain.Bootstrap) error) error {
	profile := &portfolioProjectImage{ref: id, input: input}
	if !s.BoundedMetadataEnabled() {
		ctx = WithMutationScope(context.WithValue(ctx, portfolioProjectWriteKey{}, profile), profile.mutationScope())
		return s.MutateWorkspace(ctx, workspace, "project.updated", id, input, mutate)
	}
	return s.writePortfolioImage(ctx, workspace, "project.updated", id, input, profile, func(data *domain.Bootstrap) (string, error) {
		return id, mutate(data)
	})
}

func (s *SQLiteStore) writePortfolioImage(ctx context.Context, workspace, event, id string, payload any, profile scopedImageWriteProfile, mutate func(*domain.Bootstrap) (string, error)) (err error) {
	ctx, trace := startMutationTrace(ctx)
	defer func() { trace.report(workspace, event, err) }()
	ctx = withMutationAggregateID(ctx, id)
	// The event transaction commits the staged audit, resetting it on retry.
	ctx, _, callback := collectMutationAudit(ctx, workspace, mutate)
	return s.mutateBoundedScopedImage(ctx, workspace, event, payload, profile, callback)
}

type portfolioProjectImage struct {
	ref                          string
	input                        domain.ProjectMutationInput
	projectIndex, projectOrdinal int
	documentOrdinals             []int
	initiativeOrdinals           []int
}

func (*portfolioProjectImage) kind() scopedImageWriteKind { return scopedImagePortfolioProject }

// The project edit replaces its project's row at its ordinal, and the project
// lists of the initiatives it joins or leaves at theirs.
func (p *portfolioProjectImage) pointFields() []string {
	if p.input.Initiatives != nil {
		return []string{"projects", "initiatives"}
	}
	return []string{"projects"}
}
func (*portfolioProjectImage) extraFields() []string {
	return []string{"documents", "projectRelations"}
}

func (p *portfolioProjectImage) resolve(context.Context, *ResourceRead, *metadataLogicalSource) (MutationScope, error) {
	return p.mutationScope(), nil
}

func (p *portfolioProjectImage) mutationScope() MutationScope {
	if p.input.StartDate != nil || p.input.UpdateSchedule != nil {
		return MutationScope{Resources: []string{p.ref}}
	}
	return MutationScope{}
}

func portfolioReadFields(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, data *domain.Bootstrap, names ...string) error {
	out := reflect.ValueOf(data).Elem()
	for _, name := range names {
		index, _, _ := metadataLogicalField(name)
		value, err := cycleScheduleNativeValue(ctx, owner, source.fields[index])
		if err != nil {
			return err
		}
		out.Field(index).Set(value)
	}
	return nil
}

func (p *portfolioProjectImage) inputFields() []string {
	fields := []string{}
	if p.input.LabelIDs != nil || p.input.TeamIDs != nil {
		fields = append(fields, "teams", "teamSettings", "teamParents")
	}
	if p.input.LabelIDs != nil {
		fields = append(fields, "labels", "labelGroups")
	}
	if p.input.StatusID != nil {
		fields = append(fields, "projectStatuses")
	}
	if len(p.input.Initiatives) != 0 || len(p.input.Customers) != 0 {
		fields = append(fields, "workspaceSettings")
	}
	if p.input.DependencyIDs != nil || p.input.DependencyRelations != nil {
		// The callback canonically moves replaced relations to the tail.
		fields = append(fields, "projectRelations")
	}
	return fields
}

func (p *portfolioProjectImage) inputs(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource) (domain.Bootstrap, error) {
	data := domain.Bootstrap{}
	p.projectIndex, p.projectOrdinal, p.documentOrdinals, p.initiativeOrdinals = -1, -1, nil, nil
	if err := portfolioReadFields(ctx, owner, source, &data, "workspace", "viewer", "viewerRole"); err != nil {
		return data, err
	}
	if err := p.readUsers(ctx, owner, source, &data); err != nil {
		return data, err
	}
	if err := portfolioReadFields(ctx, owner, source, &data, p.inputFields()...); err != nil {
		return data, err
	}
	wanted := map[string]bool{}
	add := func(id string) error {
		if wanted[id] {
			return nil
		}
		if err := owner.reserve(ctx, uint64(len(id))+128); err != nil {
			return err
		}
		wanted[id] = true
		return nil
	}
	for _, id := range p.input.DependencyIDs {
		if err := add(strings.TrimSpace(id)); err != nil {
			return data, err
		}
	}
	for _, relation := range p.input.DependencyRelations {
		if err := add(strings.TrimSpace(relation.ProjectID)); err != nil {
			return data, err
		}
	}
	if p.input.TeamIDs != nil {
		names := []string{"ID", "IssueID", "IssueTeamID", "ProjectIDs", "InheritedTeamIDs"}
		err := scopedImageVisit(ctx, source, "documents", func(ordinal int, node metadataLogicalNode) error {
			var linked bool
			err := owner.withHeader(ctx, node, []string{"ProjectIDs"}, func(value reflect.Value) error {
				linked = slices.Contains(value.Interface().(domain.Document).ProjectIDs, p.ref)
				return nil
			})
			if err != nil || !linked {
				return err
			}
			value, err := cycleScheduleProjectNode(ctx, owner, node, names...)
			if err != nil {
				return err
			}
			doc := value.Interface().(domain.Document)
			for _, id := range doc.ProjectIDs {
				if err := add(id); err != nil {
					return err
				}
			}
			data.Documents = append(data.Documents, doc)
			p.documentOrdinals = append(p.documentOrdinals, ordinal)
			return nil
		})
		if err != nil {
			return data, err
		}
	}
	field, _, _ := metadataLogicalField("projects")
	wanted[p.ref] = true
	visit := func(ordinal int, node metadataLogicalNode) error {
		return owner.withHeader(ctx, node, []string{"ID"}, func(value reflect.Value) error {
			id := value.Interface().(domain.Project).ID
			if id == p.ref && p.projectIndex < 0 {
				selected, err := cycleScheduleNativeValue(ctx, owner, node)
				if err != nil {
					return err
				}
				p.projectIndex, p.projectOrdinal = len(data.Projects), ordinal
				data.Projects = append(data.Projects, selected.Interface().(domain.Project))
			} else if wanted[id] {
				selected, err := cycleScheduleProjectNode(ctx, owner, node, "ID", "TeamIDs")
				if err != nil {
					return err
				}
				data.Projects = append(data.Projects, selected.Interface().(domain.Project))
			}
			return nil
		})
	}
	if err := source.fields[field].visitProjectIDs(ctx, wanted, visit); err != nil {
		return data, err
	}
	if err := p.readInitiatives(ctx, owner, source, &data); err != nil {
		return data, err
	}
	// An unlink needs to know which other projects are still live.
	clear(wanted)
	for _, item := range data.Initiatives {
		if slices.Contains(item.ProjectIDs, p.ref) && !slices.Contains(p.input.Initiatives, item.ID) {
			for _, id := range item.ProjectIDs {
				if err := add(id); err != nil {
					return data, err
				}
			}
		}
	}
	for _, project := range data.Projects {
		delete(wanted, project.ID)
	}
	if err := source.fields[field].visitProjectIDs(ctx, wanted, visit); err != nil {
		return data, err
	}
	if p.input.UpdateSchedule != nil && p.input.UpdateSchedule.Mode == "never" {
		index, _, _ := metadataLogicalField("projectUpdates")
		updates := source.fields[index]
		isNil, err := updates.isNil(ctx)
		if err != nil {
			return data, err
		}
		if !isNil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
			err := updates.MapEntries(ctx, func(key, node metadataLogicalNode) error {
				match, err := key.StringEqual(ctx, p.ref)
				if err != nil || !match {
					return err
				}
				value, err := cycleScheduleNativeValue(ctx, owner, node)
				if err == nil {
					data.ProjectUpdates[p.ref] = value.Interface().([]domain.ProjectUpdate)
				}
				return err
			})
			if err != nil {
				return data, err
			}
		}
	}
	return data, nil
}

// readInitiatives selects the initiatives an edit of the project's links can
// name: the ones it sends and the ones the project has.
func (p *portfolioProjectImage) readInitiatives(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, data *domain.Bootstrap) error {
	if p.input.Initiatives == nil {
		return nil
	}
	wanted := map[string]bool{}
	for _, id := range p.input.Initiatives {
		wanted[strings.TrimSpace(id)] = true
	}
	if p.projectIndex >= 0 {
		for _, id := range data.Projects[p.projectIndex].Initiatives {
			wanted[id] = true
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	return scopedImageVisit(ctx, source, "initiatives", func(ordinal int, node metadataLogicalNode) error {
		return owner.withHeader(ctx, node, []string{"ID"}, func(value reflect.Value) error {
			if !wanted[value.Interface().(domain.Initiative).ID] {
				return nil
			}
			selected, err := cycleScheduleProjectNode(ctx, owner, node, "ID", "ProjectIDs")
			if err != nil {
				return err
			}
			data.Initiatives = append(data.Initiatives, selected.Interface().(domain.Initiative))
			p.initiativeOrdinals = append(p.initiativeOrdinals, ordinal)
			return nil
		})
	})
}

func (p *portfolioProjectImage) readUsers(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, data *domain.Bootstrap) error {
	ids := slices.Clone(p.input.MemberIDs)
	if p.input.LeadID != nil && *p.input.LeadID != "" {
		ids = append(ids, *p.input.LeadID)
	}
	if len(ids) == 0 {
		return nil
	}
	index, _, _ := metadataLogicalField("users")
	visit := func(_ int, node metadataLogicalNode) error {
		value, err := cycleScheduleNativeValue(ctx, owner, node)
		if err == nil {
			data.Users = append(data.Users, value.Interface().(domain.User))
		}
		return err
	}
	if records, ok, err := scopedIndexedRecords(ctx, "users", source.fields[index], ids); err != nil {
		return err
	} else if ok {
		for _, record := range records {
			if err := visit(record.position, record.node); err != nil {
				return err
			}
		}
		return nil
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	return scopedImageVisit(ctx, source, "users", func(ordinal int, node metadataLogicalNode) error {
		return owner.withHeader(ctx, node, []string{"ID"}, func(value reflect.Value) error {
			if wanted[value.Interface().(domain.User).ID] {
				return visit(ordinal, node)
			}
			return nil
		})
	})
}

func (p *portfolioProjectImage) validate(before, after domain.Bootstrap) error {
	if len(before.Projects) != len(after.Projects) || len(before.Documents) != len(after.Documents) || len(before.Initiatives) != len(after.Initiatives) {
		return ErrBoundedMetadataCoverage
	}
	for i, initiative := range after.Initiatives {
		initiative.ProjectIDs = before.Initiatives[i].ProjectIDs
		if !reflect.DeepEqual(initiative, before.Initiatives[i]) {
			return ErrBoundedMetadataCoverage
		}
	}
	for i, project := range before.Projects {
		if project.ID != after.Projects[i].ID || i != p.projectIndex && !reflect.DeepEqual(project, after.Projects[i]) {
			return ErrBoundedMetadataCoverage
		}
	}
	for i, doc := range after.Documents {
		doc.InheritedTeamIDs, doc.IssueTeamID = before.Documents[i].InheritedTeamIDs, before.Documents[i].IssueTeamID
		if !reflect.DeepEqual(doc, before.Documents[i]) {
			return ErrBoundedMetadataCoverage
		}
	}
	return nil
}

func (*portfolioProjectImage) reserveCallback(ctx context.Context, owner *ResourceRead, data domain.Bootstrap, payload any) error {
	return (&boundedDiscussionAttempt{owner: owner}).reserveCallback(ctx, data, payload)
}

func (p *portfolioProjectImage) changedProjectStartDates(before, after domain.Bootstrap) []string {
	if p.projectIndex >= 0 && optionalValue(before.Projects[p.projectIndex].StartDate) != optionalValue(after.Projects[p.projectIndex].StartDate) {
		return []string{p.ref}
	}
	return nil
}

func (p *portfolioProjectImage) image(ctx context.Context, _ *ResourceRead, source *metadataLogicalSource, before, after domain.Bootstrap) (*metadataLogicalSource, error) {
	return source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		switch name {
		case "projects":
			if p.projectIndex >= 0 {
				value := legacyMetadataWriteNativeRecord{reflect.ValueOf(after.Projects[p.projectIndex])}
				return documentUpdateCollection{base: original, ordinals: []int{p.projectOrdinal}, nodes: []metadataAggregateNode{value}}, true, nil
			}
		case "documents":
			patches := map[int]map[string]reflect.Value{}
			for i, doc := range after.Documents {
				old := before.Documents[i]
				if old.IssueTeamID != doc.IssueTeamID || !reflect.DeepEqual(old.InheritedTeamIDs, doc.InheritedTeamIDs) {
					patches[p.documentOrdinals[i]] = map[string]reflect.Value{
						"InheritedTeamIDs": reflect.ValueOf(doc.InheritedTeamIDs),
						"IssueTeamID":      reflect.ValueOf(doc.IssueTeamID),
					}
				}
			}
			if len(patches) > 0 {
				return portfolioCollection{base: original, fields: patches}, true, nil
			}
		case "initiatives":
			patches := map[int]map[string]reflect.Value{}
			for i, initiative := range after.Initiatives {
				if !slices.Equal(before.Initiatives[i].ProjectIDs, initiative.ProjectIDs) {
					patches[p.initiativeOrdinals[i]] = map[string]reflect.Value{"ProjectIDs": reflect.ValueOf(initiative.ProjectIDs)}
				}
			}
			if len(patches) > 0 {
				return portfolioCollection{base: original, fields: patches}, true, nil
			}
		case "projectUpdates":
			old, existed := before.ProjectUpdates[p.ref]
			value, present := after.ProjectUpdates[p.ref]
			if present && (!existed || !reflect.DeepEqual(old, value)) {
				return metadataLogicalPatchedCollection{base: metadataAggregateStoredNode{original}, shape: original, key: p.ref, value: metadataAggregateNativeNode{reflect.ValueOf(value)}}, true, nil
			}
		case "projectRelations":
			if !reflect.DeepEqual(before.ProjectRelations, after.ProjectRelations) {
				return metadataAggregateNativeNode{reflect.ValueOf(after.ProjectRelations)}, true, nil
			}
		}
		return metadataAggregateStoredNode{original}, false, nil
	})
}

// portfolioCollection overlays selected fields or drops selected occurrences
// without re-encoding the bodies of untouched records.
type portfolioCollection struct {
	base   metadataLogicalNode
	shape  metadataLogicalNode
	fields map[int]map[string]reflect.Value
	remove map[int]bool
	first  []metadataAggregateNode
	last   []metadataAggregateNode
}

func (n portfolioCollection) logicalBase() metadataLogicalNode {
	if n.shape.typ != nil {
		return n.shape
	}
	return n.base
}
func (n portfolioCollection) nodeType() reflect.Type { return n.base.typ }
func (n portfolioCollection) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}
func (n portfolioCollection) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	next := 0
	for _, node := range n.first {
		if err := visit(reflect.ValueOf(next), node); err != nil {
			return err
		}
		next++
	}
	if err := n.base.Children(ctx, func(ordinal reflect.Value, node metadataLogicalNode) error {
		i := int(ordinal.Int())
		if n.remove[i] {
			return nil
		}
		var value metadataAggregateNode = metadataAggregateStoredNode{node}
		if fields := n.fields[i]; len(fields) != 0 {
			value = legacyDiscussionNativeDelta{base: node, changed: fields}
		}
		err := visit(reflect.ValueOf(next), value)
		next++
		return err
	}); err != nil {
		return err
	}
	for _, node := range n.last {
		if err := visit(reflect.ValueOf(next), node); err != nil {
			return err
		}
		next++
	}
	return nil
}

// PortfolioDocumentCreate declares the rows named by the document create
// callback. The resulting ID and document are created inside the transaction.
type PortfolioDocumentCreate struct {
	TemplateID    string
	IssueIDs      []string
	ProjectIDs    []string
	SubscriberIDs []string
}

func (s *SQLiteStore) CreatePortfolioDocument(ctx context.Context, workspace string, selection PortfolioDocumentCreate, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if !s.BoundedMetadataEnabled() {
		ctx = WithMutationScope(context.WithValue(ctx, portfolioDocumentCreateKey{}, selection), MutationScope{IssueIDs: selection.IssueIDs})
		return s.MutateWorkspaceWithAggregate(ctx, workspace, "document.created", payload, mutate)
	}
	if request, ok := documentUpdateWriteFromContext(ctx); ok && request.EditorSave && s.DocumentPointSaveEnabled() &&
		selection.TemplateID == "" && !validatesDocumentSubscribers(ctx) && len(selection.SubscriberIDs) == 0 {
		profile := &documentUpdateImageProfile{request: request, scope: MutationScope{IssueIDs: selection.IssueIDs}}
		return s.writePortfolioImage(ctx, workspace, "document.created", "", payload, profile, mutate)
	}
	profile := &portfolioDocumentImage{create: &selection}
	return s.writePortfolioImage(ctx, workspace, "document.created", "", payload, profile, mutate)
}

func (s *SQLiteStore) DeletePortfolioDocument(ctx context.Context, workspace, ref string, prepareRecipients func(context.Context, string, []string) error, mutate func(*domain.Bootstrap, string) error) error {
	profile := &portfolioDocumentImage{ref: ref, prepareRecipients: prepareRecipients}
	return s.writePortfolioImage(ctx, workspace, "document.deleted", ref, nil, profile, func(data *domain.Bootstrap) (string, error) {
		return ref, mutate(data, profile.documentID)
	})
}

// DocumentTrashRestoreCandidate only dispatches the mixed trash route. The
// writer selects the entry again and checks policy against its own preimage.
func (s *SQLiteStore) DocumentTrashRestoreCandidate(ctx context.Context, workspace, id string) (bool, error) {
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	// Use the canonical row so a stale replica can dispatch without loading
	// the workspace. Legacy inline trash uses the installed generation.
	var match bool
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN `+s.jsonText("data", "resourceType")+`='document' THEN 1 ELSE 0 END
		FROM workspace_metadata_records WHERE workspace_key=? AND field='trash' AND `+s.metadataRecordKeyEquals("record_key", "?"), workspace, id).Scan(&match)
	if !errors.Is(err, sql.ErrNoRows) {
		return match, err
	}
	inline, err := metadataFieldStoredInline(ctx, s.db, s.dialect, workspace, "trash")
	if err != nil || !inline {
		return false, err
	}
	if err := s.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
		return false, err
	}
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return false, err
	}
	defer source.Release()
	var document bool
	err = visitTrashRestoreEntry(ctx, source, id, func(_ int, node metadataLogicalNode) error {
		kind, err := issueHotField(ctx, node, "ResourceType")
		if err == nil {
			document, err = kind.StringEqual(ctx, "document")
		}
		if err != nil {
			return err
		}
		return errMetadataAggregateStop
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return document, err
}

func visitTrashRestoreEntry(ctx context.Context, source *metadataLogicalSource, id string, visit func(int, metadataLogicalNode) error) error {
	return scopedImageVisit(ctx, source, "trash", func(ordinal int, node metadataLogicalNode) error {
		key, err := issueHotField(ctx, node, "ID")
		if err != nil {
			return err
		}
		match, err := key.StringEqual(ctx, id)
		if err != nil || !match {
			return err
		}
		return visit(ordinal, node)
	})
}

func (s *SQLiteStore) RestorePortfolioDocument(ctx context.Context, workspace, entryID string, mutate func(*domain.Bootstrap, *domain.Document) error) error {
	profile := &portfolioDocumentImage{ref: entryID, restore: &portfolioDocumentRestore{}}
	return s.writePortfolioImage(ctx, workspace, "trash.restored", entryID, nil, profile, func(data *domain.Bootstrap) (string, error) {
		return entryID, mutate(data, profile.restore.document)
	})
}

type portfolioDocumentRestore struct {
	entry    domain.TrashEntry
	document *domain.Document
	ordinals []int
}

type portfolioDocumentImage struct {
	create            *PortfolioDocumentCreate
	restore           *portfolioDocumentRestore
	point             bool
	ref, documentID   string
	documentOrdinal   int
	ordinals          map[string][]int
	prepareRecipients func(context.Context, string, []string) error
}

func (*portfolioDocumentImage) kind() scopedImageWriteKind { return scopedImagePortfolioDocument }

// Linking a document patches the resources of its projects' rows in place.
func (*portfolioDocumentImage) pointFields() []string { return []string{"projects"} }

func (p *portfolioDocumentImage) extraFields() []string {
	if p.create != nil {
		return []string{"documents"}
	}
	return []string{"documents", "drafts", "favorites", "subscriptions", "trash"}
}

func (p *portfolioDocumentImage) standaloneCreate() bool {
	return p.create != nil && p.create.TemplateID == "" && len(p.create.ProjectIDs) == 0 &&
		len(p.create.IssueIDs) == 0 && len(p.create.SubscriberIDs) == 0
}

var portfolioDocumentCreateFields = []string{"workspace", "viewer", "teams"}

func cloneStandaloneDocumentCreateSource(ctx context.Context, source *metadataLogicalSource) (*metadataLogicalSource, error) {
	// Clone the callback inputs and share the rest of the installed frames.
	ctx = metadataLogicalSourceScratchContext(ctx, source)
	return source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if slices.Contains(portfolioDocumentCreateFields, name) {
			return metadataLogicalSnapshotCloneNode(ctx, node)
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
}

func (p *portfolioDocumentImage) resolve(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource) (MutationScope, error) {
	if p.create != nil {
		return MutationScope{IssueIDs: p.create.IssueIDs}, nil
	}
	defer telemetry.Begin(ctx, telemetry.DocumentWriteSelection).End()
	if p.restore != nil {
		return MutationScope{}, p.resolveRestore(ctx, owner, source)
	}
	p.documentOrdinal, p.documentID = -1, p.ref
	if p.point {
		field, _, _ := metadataLogicalField("documents")
		if index := source.fields[field].documentPointIndex(); index != nil {
			ordinal, matches := index.resolve(p.ref)
			if ordinal >= 0 {
				p.documentID = index.rows[ordinal].id
				p.documentOrdinal = ordinal
				if len(matches) > 1 && index.rows[ordinal].slug != p.ref && p.documentID != p.ref {
					p.documentOrdinal = matches[0]
				}
			}
			return MutationScope{Resources: []string{p.documentID}}, nil
		}
	}
	rank := 0
	err := scopedImageVisit(ctx, source, "documents", func(ordinal int, node metadataLogicalNode) error {
		if rank == 2 {
			return nil
		}
		return owner.withHeader(ctx, node, []string{"ID", "SlugID", "PreviousSlugIDs"}, func(value reflect.Value) error {
			doc := value.Interface().(domain.Document)
			next := 0
			switch {
			case doc.ID == p.ref || doc.SlugID == p.ref:
				next = 2
			case p.ref != "" && slices.Contains(doc.PreviousSlugIDs, p.ref):
				next = 1
			}
			if next > rank {
				if err := owner.reserve(ctx, uint64(len(doc.ID))+128); err != nil {
					return err
				}
				p.documentOrdinal, p.documentID, rank = ordinal, doc.ID, next
			}
			return nil
		})
	})
	if err == nil && rank == 1 {
		// A historical slug yields an ID. The legacy delete then takes the
		// first occurrence of that ID, which may be an older imported row.
		err = scopedImageVisit(ctx, source, "documents", func(ordinal int, node metadataLogicalNode) error {
			if ordinal >= p.documentOrdinal {
				return nil
			}
			id, err := issueHotField(ctx, node, "ID")
			if err != nil {
				return err
			}
			match, err := id.StringEqual(ctx, p.documentID)
			if match {
				p.documentOrdinal = ordinal
			}
			return err
		})
	}
	return MutationScope{Resources: []string{p.documentID}}, err
}

func (p *portfolioDocumentImage) resolveRestore(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource) error {
	input := p.restore
	*input = portfolioDocumentRestore{}
	err := visitTrashRestoreEntry(ctx, source, p.ref, func(ordinal int, node metadataLogicalNode) error {
		if err := owner.reserve(ctx, 16); err != nil {
			return err
		}
		input.ordinals = append(input.ordinals, ordinal)
		if len(input.ordinals) != 1 {
			return nil
		}
		kind, err := issueHotField(ctx, node, "ResourceType")
		if err != nil {
			return err
		}
		match, err := kind.StringEqual(ctx, "document")
		if err != nil {
			return err
		}
		if !match {
			return sql.ErrNoRows
		}
		value, err := cycleScheduleNativeValue(ctx, owner, node)
		if err == nil {
			input.entry = value.Interface().(domain.TrashEntry)
		}
		return err
	})
	if err != nil {
		return err
	}
	if len(input.ordinals) == 0 {
		return sql.ErrNoRows
	}
	work, err := resourceWindowTypedJSONWork(ctx, input.entry.Payload, reflect.TypeFor[domain.Document]())
	if documentAuxiliaryInvalidJSON(err) {
		return nil // The callback reports the invalid payload after checking the actor.
	}
	if err != nil {
		return err
	}
	if err := owner.reserve(ctx, work+4096); err != nil {
		return err
	}
	var document domain.Document
	if json.Unmarshal(input.entry.Payload, &document) == nil {
		input.document = &document
	}
	return nil
}

func (p *portfolioDocumentImage) inputs(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource) (domain.Bootstrap, error) {
	selection := telemetry.Begin(ctx, telemetry.DocumentWriteSelection)
	defer func() { selection.End() }()
	p.ordinals = map[string][]int{}
	data := domain.Bootstrap{}
	if p.restore != nil {
		return p.restoreInputs(ctx, owner, source)
	}
	if p.create != nil {
		if err := portfolioReadFields(ctx, owner, source, &data, portfolioDocumentCreateFields...); err != nil {
			return data, err
		}
		if id := p.create.TemplateID; id != "" {
			if err := portfolioSelectRows(ctx, owner, source, "documentTemplates", "ID", []string{id}, &data.DocumentTemplates, nil); err != nil {
				return data, err
			}
		}
		if err := portfolioSelectRows(ctx, owner, source, "users", "ID", p.create.SubscriberIDs, &data.Users, nil); err != nil {
			return data, err
		}
		err := p.selectProjects(ctx, owner, source, &data, p.create.ProjectIDs)
		return data, err
	}
	if p.documentOrdinal < 0 {
		return data, nil
	}
	if err := portfolioReadFields(ctx, owner, source, &data, "workspace", "viewer", "viewerRole", "teams", "teamSettings", "workspaceSettings"); err != nil {
		return data, err
	}
	readDocument := func(ordinal int, node metadataLogicalNode) error {
		if ordinal != p.documentOrdinal {
			return nil
		}
		value, err := cycleScheduleNativeValue(ctx, owner, node)
		if err == nil {
			data.Documents = append(data.Documents, value.Interface().(domain.Document))
		}
		return err
	}
	field, _, _ := metadataLogicalField("documents")
	var err error
	if index := source.fields[field].documentPointIndex(); p.point && index != nil {
		err = readDocument(p.documentOrdinal, index.rows[p.documentOrdinal].node)
	} else {
		err = scopedImageVisit(ctx, source, "documents", readDocument)
	}
	if err != nil {
		return data, err
	}
	if len(data.Documents) != 1 {
		return data, ErrBoundedMetadataCoverage
	}
	recipients := data.Documents[0].SubscriberIDs
	if p.prepareRecipients != nil {
		// Resolve recipients for the document selected by this attempt. A retry
		// may load a new document generation with different subscribers.
		selection.End()
		err := p.prepareRecipients(ctx, data.Workspace.ID, recipients)
		selection = telemetry.Begin(ctx, telemetry.DocumentWriteSelection)
		if err != nil {
			return data, err
		}
	} else {
		if err := portfolioReadFields(ctx, owner, source, &data, "members", "teamMembers"); err != nil {
			return data, err
		}
		if err := portfolioSelectRows(ctx, owner, source, "users", "ID", recipients, &data.Users, nil); err != nil {
			return data, err
		}
	}
	if err := portfolioSelectRows(ctx, owner, source, "pushSubscriptions", "UserID", recipients, &data.PushSubscriptions, nil); err != nil {
		return data, err
	}
	if len(recipients) != 0 {
		index, _, _ := metadataLogicalField("notificationPreferences")
		data.NotificationPreferences = map[string]domain.NotificationPreferences{}
		if err := source.fields[index].MapEntries(ctx, func(key, node metadataLogicalNode) error {
			for _, id := range recipients {
				match, err := key.StringEqual(ctx, id)
				if err != nil {
					return err
				}
				if match {
					value, err := cycleScheduleNativeValue(ctx, owner, node)
					if err == nil {
						data.NotificationPreferences[id] = value.Interface().(domain.NotificationPreferences)
					}
					return err
				}
			}
			return nil
		}); err != nil {
			return data, err
		}
	}
	id := []string{p.documentID}
	if err := portfolioSelectRows(ctx, owner, source, "drafts", "ResourceID", id, &data.Drafts, p.ordinals); err != nil {
		return data, err
	}
	if err := portfolioSelectRows(ctx, owner, source, "favorites", "ResourceID", id, &data.Favorites, p.ordinals); err != nil {
		return data, err
	}
	if err := portfolioSelectRows(ctx, owner, source, "subscriptions", "ResourceID", id, &data.Subscriptions, p.ordinals); err != nil {
		return data, err
	}
	err = p.selectProjects(ctx, owner, source, &data, nil)
	return data, err
}

func (p *portfolioDocumentImage) restoreInputs(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource) (domain.Bootstrap, error) {
	data := domain.Bootstrap{Trash: []domain.TrashEntry{p.restore.entry}}
	if err := portfolioReadFields(ctx, owner, source, &data, "workspace", "viewer", "viewerRole", "teams", "teamSettings"); err != nil {
		return data, err
	}
	document := p.restore.document
	if document == nil {
		return data, nil
	}
	p.documentID = document.ID
	projects := slices.Clone(document.ProjectIDs)
	if links := p.restore.entry.Links; links != nil {
		for _, resource := range links.ProjectResources {
			projects = append(projects, resource.ProjectID)
		}
		if err := portfolioRestorePreferences(ctx, owner, source, &data, links); err != nil {
			return data, err
		}
	}
	err := p.selectProjects(ctx, owner, source, &data, projects)
	return data, err
}

func portfolioRestorePreferences(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, data *domain.Bootstrap, links *domain.TrashLinks) error {
	var folders, drafts []string
	favorites, subscriptions := map[string][]string{"ID": nil, "ResourceID": nil}, map[string][]string{"ID": nil, "ResourceID": nil}
	for _, item := range links.Favorites {
		favorites["ID"] = append(favorites["ID"], item.ID)
		favorites["ResourceID"] = append(favorites["ResourceID"], item.ResourceID)
		folders = append(folders, item.FolderID)
	}
	for _, item := range links.Subscriptions {
		subscriptions["ID"] = append(subscriptions["ID"], item.ID)
		subscriptions["ResourceID"] = append(subscriptions["ResourceID"], item.ResourceID)
	}
	for _, item := range links.Drafts {
		drafts = append(drafts, item.ID)
	}
	if err := portfolioSelectRowsMatching(ctx, owner, source, "favorites", favorites, &data.Favorites, nil); err != nil {
		return err
	}
	if err := portfolioSelectRowsMatching(ctx, owner, source, "subscriptions", subscriptions, &data.Subscriptions, nil); err != nil {
		return err
	}
	if err := portfolioSelectRows(ctx, owner, source, "drafts", "ID", drafts, &data.Drafts, nil); err != nil {
		return err
	}
	return portfolioSelectRows(ctx, owner, source, "favoriteFolders", "ID", folders, &data.FavoriteFolders, nil)
}

func (p *portfolioDocumentImage) pointInputs(ctx context.Context, a *smallRecordAttempt, data *domain.Bootstrap) error {
	if p.create == nil && p.restore == nil && p.documentOrdinal < 0 {
		return nil
	}
	policy := telemetry.Begin(ctx, telemetry.DocumentWritePolicy)
	err := a.loadActor(ctx, data)
	policy.End()
	if err != nil {
		return err
	}
	if p.create != nil && slices.Contains(p.create.SubscriberIDs, data.Viewer.ID) {
		index := slices.IndexFunc(data.Users, func(user domain.User) bool { return user.ID == data.Viewer.ID })
		if index < 0 {
			data.Users = append(data.Users, data.Viewer)
		} else {
			data.Users[index] = data.Viewer
		}
	}
	return nil
}

func (*portfolioDocumentImage) documentContentChangesOnly(before, after domain.Bootstrap) bool {
	return reflect.DeepEqual(before.Issues, after.Issues) && reflect.DeepEqual(before.Comments, after.Comments) && reflect.DeepEqual(before.Activities, after.Activities)
}

// A document trash callback can update an existing grouped notice as well as
// insert new notices. Comments, activities and issue rows keep their preimages.
func persistPortfolioDocumentNotices(ctx context.Context, tx *sqlTx, workspace string, before, after domain.Bootstrap) error {
	if len(after.Notifications) < len(before.Notifications) || len(after.NotificationDeliveries) < len(before.NotificationDeliveries) {
		return ErrBoundedMetadataCoverage
	}
	for i, notice := range after.Notifications {
		if i < len(before.Notifications) {
			old := before.Notifications[i]
			if old.ID != notice.ID || old.SourceID != notice.SourceID || old.IssueID != notice.IssueID {
				return ErrBoundedMetadataCoverage
			}
			if reflect.DeepEqual(old, notice) {
				continue
			}
		}
		resource := notice.IssueID
		if resource == "" {
			resource = notice.SourceID
		}
		if err := writeContentRecord(ctx, tx, workspace, "notification", resource, notice); err != nil {
			return err
		}
	}
	for i, delivery := range after.NotificationDeliveries {
		if i < len(before.NotificationDeliveries) {
			old := before.NotificationDeliveries[i]
			if old.ID != delivery.ID {
				return ErrBoundedMetadataCoverage
			}
			if reflect.DeepEqual(old, delivery) {
				continue
			}
		}
		if err := writeContentRecord(ctx, tx, workspace, "delivery", "", delivery); err != nil {
			return err
		}
	}
	return nil
}

func portfolioSelectRows[T any](ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, collection, field string, ids []string, selected *[]T, ordinals map[string][]int) error {
	return portfolioSelectRowsMatching(ctx, owner, source, collection, map[string][]string{field: ids}, selected, ordinals)
}

func portfolioSelectRowsMatching[T any](ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, collection string, keys map[string][]string, selected *[]T, ordinals map[string][]int) error {
	selectedKeys := false
	for _, ids := range keys {
		selectedKeys = selectedKeys || len(ids) > 0
	}
	if !selectedKeys {
		return nil
	}
	return scopedImageVisit(ctx, source, collection, func(ordinal int, node metadataLogicalNode) error {
		for field, ids := range keys {
			if len(ids) == 0 {
				continue
			}
			key, err := issueHotField(ctx, node, field)
			if err != nil {
				return err
			}
			for _, id := range ids {
				match, err := key.StringEqual(ctx, id)
				if err != nil {
					return err
				}
				if !match {
					continue
				}
				value, err := cycleScheduleNativeValue(ctx, owner, node)
				if err != nil {
					return err
				}
				if err := owner.reserve(ctx, uint64(node.typ.Size())*2+128); err != nil {
					return err
				}
				*selected = append(*selected, value.Interface().(T))
				if ordinals != nil {
					ordinals[collection] = append(ordinals[collection], ordinal)
				}
				return nil
			}
		}
		return nil
	})
}

func (p *portfolioDocumentImage) selectProjects(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, data *domain.Bootstrap, projectIDs []string) error {
	if p.create != nil && len(projectIDs) == 0 {
		return nil
	}
	read := func(ordinal int, node metadataLogicalNode) error {
		selected, err := cycleScheduleProjectNode(ctx, owner, node, documentUpdateProjectFields...)
		if err != nil {
			return err
		}
		data.Projects = append(data.Projects, selected.Interface().(domain.Project))
		p.ordinals["projects"] = append(p.ordinals["projects"], ordinal)
		return nil
	}
	field, _, _ := metadataLogicalField("projects")
	if index := source.fields[field].documentProjectIndex(); index != nil {
		var documents []string
		if p.create == nil {
			documents = []string{p.documentID}
		}
		for _, ordinal := range index.selected(projectIDs, documents) {
			if err := read(ordinal, index.rows[ordinal].node); err != nil {
				return err
			}
		}
		return nil
	}
	return scopedImageVisit(ctx, source, "projects", func(ordinal int, node metadataLogicalNode) error {
		var matched bool
		if len(projectIDs) != 0 {
			// The ID alone: a project header decode reads the whole record.
			id, err := legacyMetadataRecordField(ctx, node, "ID")
			if err != nil {
				return err
			}
			for _, want := range projectIDs {
				if matched, err = id.StringEqual(ctx, want); err != nil || matched {
					break
				}
			}
			if err != nil {
				return err
			}
		}
		if !matched && p.create == nil {
			// Include reverse resources even if the document no longer names
			// their project. Trash records keep the original link and pins.
			resources, err := legacyMetadataRecordField(ctx, node, "Resources")
			if err != nil {
				return err
			}
			if err := resources.Children(ctx, func(_ reflect.Value, resource metadataLogicalNode) error {
				if matched {
					return nil
				}
				id, err := legacyMetadataRecordField(ctx, resource, "ID")
				if err != nil {
					return err
				}
				matched, err = id.StringEqual(ctx, p.documentID)
				return err
			}); err != nil {
				return err
			}
		}
		if !matched {
			return nil
		}
		return read(ordinal, node)
	})
}

func (p *portfolioDocumentImage) reserveCallback(ctx context.Context, owner *ResourceRead, data domain.Bootstrap, payload any) error {
	budget := &boundedDiscussionAttempt{owner: owner}
	if err := budget.reserveCallback(ctx, data, payload); err != nil {
		return err
	}
	// Delete stages an encoded copy of the removed document and its links.
	if p.create == nil && p.restore == nil {
		for _, value := range []any{data.Documents, data.Projects, data.Drafts, data.Favorites, data.Subscriptions} {
			if err := budget.reserveValue(ctx, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *portfolioDocumentImage) validateAggregate(_ domain.Bootstrap, after domain.Bootstrap, aggregate string) error {
	if p.create != nil && (aggregate == "" || len(after.Documents) != 1 || aggregate != after.Documents[0].ID) ||
		p.create == nil && aggregate != p.ref {
		return ErrBoundedMetadataCoverage
	}
	return nil
}

func (p *portfolioDocumentImage) validate(before, after domain.Bootstrap) error {
	if len(before.Projects) != len(after.Projects) {
		return ErrBoundedMetadataCoverage
	}
	for i, project := range after.Projects {
		project.Resources = before.Projects[i].Resources
		if !reflect.DeepEqual(project, before.Projects[i]) {
			return ErrBoundedMetadataCoverage
		}
	}
	if p.create != nil {
		return portfolioValidateFields(before, after, "documents", "projects")
	}
	if p.restore != nil {
		if len(after.Documents) != 1 || after.Documents[0].ID != p.documentID || len(after.Trash) != 0 {
			return ErrBoundedMetadataCoverage
		}
		return portfolioValidateFields(before, after, "documents", "projects", "trash", "drafts", "favorites", "subscriptions")
	}
	if len(before.Documents) != 1 || len(after.Documents) != 0 || len(after.Trash) != 1 || after.Trash[0].ResourceID != p.documentID {
		return ErrBoundedMetadataCoverage
	}
	return portfolioValidateFields(before, after, "documents", "projects", "trash", "drafts", "favorites", "subscriptions", "notifications", "notificationDeliveries")
}

func portfolioValidateFields(before, after domain.Bootstrap, writable ...string) error {
	b, a := reflect.ValueOf(before), reflect.ValueOf(after)
	for _, field := range persistedMetadataFields() {
		if !slices.Contains(writable, field.name) && !metadataValueEqual(b.Field(field.index), a.Field(field.index)) {
			return ErrBoundedMetadataCoverage
		}
	}
	return nil
}

func (p *portfolioDocumentImage) image(ctx context.Context, _ *ResourceRead, source *metadataLogicalSource, before, after domain.Bootstrap) (*metadataLogicalSource, error) {
	frames, err := newMetadataLogicalBuilderIn(ctx, source.spoolGroup())
	if err != nil {
		return nil, err
	}
	defer frames.Close()
	return source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		overlay := portfolioCollection{base: original}
		switch name {
		case "documents":
			if p.create == nil && p.restore == nil {
				overlay.remove = map[int]bool{p.documentOrdinal: true}
				return overlay, true, nil
			}
			overlay.first = []metadataAggregateNode{legacyMetadataWriteNativeRecord{reflect.ValueOf(after.Documents[0])}}
		case "trash":
			if p.restore != nil {
				overlay.remove = make(map[int]bool, len(p.restore.ordinals))
				for _, ordinal := range p.restore.ordinals {
					overlay.remove[ordinal] = true
				}
				return overlay, true, nil
			}
			for _, entry := range after.Trash {
				overlay.first = append(overlay.first, legacyMetadataWriteNativeRecord{reflect.ValueOf(entry)})
			}
		case "projects":
			overlay.fields = map[int]map[string]reflect.Value{}
			for i, project := range after.Projects {
				if !reflect.DeepEqual(before.Projects[i].Resources, project.Resources) {
					overlay.fields[p.ordinals[name][i]] = map[string]reflect.Value{"Resources": reflect.ValueOf(project.Resources)}
				}
			}
			return overlay, len(overlay.fields) != 0, nil
		case "drafts", "favorites", "subscriptions":
			if p.restore != nil {
				index, _, _ := metadataLogicalField(name)
				prior, next := reflect.ValueOf(before).Field(index), reflect.ValueOf(after).Field(index)
				if next.Len() < prior.Len() || prior.Len() > 0 && !metadataValueEqual(prior, next.Slice(0, prior.Len())) {
					return nil, false, ErrBoundedMetadataCoverage
				}
				for i := prior.Len(); i < next.Len(); i++ {
					overlay.last = append(overlay.last, legacyMetadataWriteNativeRecord{next.Index(i)})
				}
			}
			if p.create == nil && p.restore == nil {
				index, _, _ := metadataLogicalField(name)
				removed, err := portfolioRemovedOrdinals(p.ordinals[name], reflect.ValueOf(before).Field(index), reflect.ValueOf(after).Field(index))
				overlay.remove = removed
				return overlay, len(removed) != 0, err
			}
		}
		if len(overlay.first)+len(overlay.last) != 0 {
			shape, err := legacyDiscussionShape(frames, original.typ, false)
			overlay.shape = shape
			return overlay, true, err
		}
		return metadataAggregateStoredNode{original}, false, nil
	})
}

func portfolioRemovedOrdinals(ordinals []int, before, after reflect.Value) (map[int]bool, error) {
	removed := map[int]bool{}
	next := 0
	for i, ordinal := range ordinals {
		if next < after.Len() && metadataValueEqual(before.Index(i), after.Index(next)) {
			next++
		} else {
			removed[ordinal] = true
		}
	}
	if next != after.Len() {
		return nil, ErrBoundedMetadataCoverage
	}
	return removed, nil
}
