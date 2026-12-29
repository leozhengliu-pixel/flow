package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// Project and initiative queries compute global hierarchy and filter aggregates.
// Their complete summary graph is request-owned and charged to the replica work pool.
const snapshotMaxWork = 128 << 20

// Startup only needs the navigation core. Defer large directories to paged
// reads rather than building their global query-window projection up front.
const projectsManifestMaxWork = 16 << 20

const (
	snapshotFixedWork      = 2 << 20
	snapshotHeaderBaseWork = 2048
)

var ErrScaleSnapshotLimit = fmt.Errorf("%w: scale snapshot ceiling", ErrMetadataWorkBudget)

var snapshotFields = []string{
	"workspace", "viewer", "viewerRole",
	"teams", "teamSettings", "cycleSettings", "workspaceSettings", "userSettings",
	"settings", "labels", "labelGroups", "projectStatuses", "projectTemplates",
	"projectRelations", "initiativeRelations", "projects", "initiatives",
	"projectUpdates", "initiativeUpdates", "savedViews", "favorites",
	"favoriteFolders", "subscriptions", "agentSkills", "customers",
	"customerStatuses", "customerTiers", "customerRequests", "cycles", "documents",
	"releases", "releasePipelines", "reviews", "users", "members", "teamMembers",
	"invitations",
}

var projectsManifestFields = slices.DeleteFunc(slices.Clone(snapshotFields), omittedFromProjectsManifest)

// Recovery uses workflow states to normalize missing team settings.
var snapshotRecoveryFields = append(slices.Clone(snapshotFields), "states")
var projectsManifestRecoveryFields = append(slices.Clone(projectsManifestFields), "states")

// Project references are needed for visibility checks and favorite navigation.
// The directory page supplies the fields used to render and sort its rows.
var projectsManifestProjectFields = []string{"ID", "Name", "SlugID", "PreviousSlugIDs", "Icon", "Color", "TeamIDs", "LabelIDs", "ArchivedAt"}
var projectsManifestInitiativeFields = []string{"ID", "Name", "SlugID", "Icon", "Color", "Status", "ParentInitiativeIDs", "LeadTeamID", "ContributingTeamIDs", "ProjectIDs", "LabelIDs"}

func omittedFromProjectsManifest(field string) bool {
	return slices.Contains([]string{"projectUpdates", "initiativeUpdates", "projectRelations", "customerRequests"}, field)
}

var snapshotInitiativeFields = directoryOutputFields(reflect.TypeFor[domain.Initiative](),
	"Description", "DescriptionHistory", "Resources", "Comments", "CommentAttachments")
var snapshotDocumentFields = directoryOutputFields(reflect.TypeFor[domain.Document](),
	"Content", "ContentState", "ContentData", "Revisions")

// SnapshotRead retains native summary values, their processing allowance and
// all projection children through the final response use.
type SnapshotRead struct {
	Snapshot ScaleSnapshot
	owner    *ResourceRead
	work     uint64
}

func (r *SnapshotRead) Close() {
	if r != nil {
		r.Snapshot = ScaleSnapshot{}
		r.owner.Close()
	}
}

func (r *SnapshotRead) reserve(ctx context.Context, cost uint64) error {
	if cost > snapshotMaxWork-r.work {
		return ErrScaleSnapshotLimit
	}
	if err := r.owner.reserve(ctx, cost); err != nil {
		return err
	}
	r.work += cost
	return nil
}

// BeginSnapshotRead pairs summary inputs with versions from one SQL snapshot.
// A stale installed generation takes snapshot recovery when policy is tracked.
func (s *SQLiteStore) BeginSnapshotRead(ctx context.Context, workspace, principal string, unfiltered bool) (*SnapshotRead, error) {
	return s.beginSnapshotRead(ctx, workspace, principal, unfiltered, false)
}

func (s *SQLiteStore) beginSnapshotRead(ctx context.Context, workspace, principal string, unfiltered, projectsManifest bool) (*SnapshotRead, error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	for attempt := 1; ; attempt++ {
		tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, workspace)
		var read *SnapshotRead
		if err == nil {
			accessChangedReadHook(ctx, attempt)
			read, err = s.snapshotAt(ctx, workspace, principal, unfiltered, tx, stamp, epoch, projectsManifest)
		}
		_ = tx.Rollback()
		if errors.Is(err, ErrResourceAccessChanged) {
			if err := s.accessChangedReread(ctx, workspace, attempt); err != nil {
				return nil, err
			}
			continue
		}
		return read, err
	}
}

func (s *SQLiteStore) snapshotAt(ctx context.Context, workspace, principal string, unfiltered bool, tx *sqlTx, stamp copyStamp, epoch string, projectsManifest bool) (_ *SnapshotRead, err error) {
	r := &SnapshotRead{owner: &ResourceRead{store: s}}
	fields, recoveryFields := snapshotFields, snapshotRecoveryFields
	limit := uint64(snapshotMaxWork)
	if projectsManifest {
		fields, recoveryFields = projectsManifestFields, projectsManifestRecoveryFields
		limit = projectsManifestMaxWork
	}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	// Covers fixed projection state and the logical iterator's one bounded
	// map-key scratch value before the selected graph preflight.
	if err = r.reserve(ctx, snapshotFixedWork); err != nil {
		return nil, err
	}
	s.mu.RLock()
	data, exists := s.workspaces[workspace]
	if !exists {
		s.mu.RUnlock()
		return nil, ErrResourceAccessChanged
	}
	nextIssueNumber := data.NextIssueNumber
	s.metadataResidency.mu.Lock()
	source := s.metadataResidency.logical[workspace]
	if source != nil && source.Stamp() == stamp && !source.behind.Load() {
		err = source.Retain()
		if err == nil {
			r.owner.source = source
		}
	}
	s.metadataResidency.mu.Unlock()
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if r.owner.source == nil {
		if epoch == "" {
			if source == nil {
				return nil, ErrBoundedMetadataCoverage
			}
			return nil, ErrResourceAccessChanged
		}
		if err = r.owner.recoverSnapshotSource(ctx, tx, workspace, stamp, recoveryFields); err != nil {
			return nil, err
		}
	}
	if projectsManifest {
		fields, err = r.seedEmptyManifestCollections(ctx, fields)
		if err != nil {
			return nil, err
		}
	}
	// The native readers admit the decoded graph. Reserve one more allowance
	// for normalization and projection, including the viewer's snapshot copy.
	// Sync response encoding is admitted by the server's JSON writer.
	preflight := telemetry.Begin(ctx, telemetry.ScaleSnapshotPreflight)
	projected, err := r.projectedWork(ctx, fields, (limit-r.work)/2, projectsManifest)
	var measured []string
	if !projectsManifest && errors.Is(err, ErrScaleSnapshotLimit) {
		measured = []string{"projects", "initiatives", "documents", "users", "members", "teamMembers", "userSettings"}
		fields = slices.DeleteFunc(slices.Clone(fields), func(name string) bool { return slices.Contains(measured, name) })
		projected, err = r.projectedWork(ctx, fields, (limit-r.work)/2, false)
	}
	referenced := false
	if projectsManifest && errors.Is(err, ErrScaleSnapshotLimit) && slices.Contains(fields, "projects") {
		// Past the header budget the manifest keeps only the projects its
		// other collections reference (projects_manifest_references.go).
		others := slices.DeleteFunc(slices.Clone(fields), func(name string) bool { return name == "projects" })
		if projected, err = r.projectedWork(ctx, others, (limit-r.work)/2, true); err == nil {
			fields, referenced = others, true
		}
	}
	if errors.Is(err, ErrScaleSnapshotLimit) {
		preflight.EndKind("snapshot_ceiling")
	} else {
		preflight.End()
	}
	if err != nil {
		return nil, err
	}
	if err = r.owner.reserve(ctx, projected); err != nil {
		return nil, err
	}
	r.work += projected * 2
	for _, name := range measured {
		if err = r.loadMeasuredRows(ctx, name); err != nil {
			return nil, err
		}
	}
	if err = r.load(ctx, fields, projectsManifest); err != nil {
		return nil, err
	}
	if referenced {
		if err = r.loadReferencedProjects(ctx, tx, workspace, limit); err != nil {
			return nil, err
		}
	}
	// load owns all decoded containers, so defaults can be applied in place.
	r.Snapshot.Data.NextIssueNumber = nextIssueNumber
	normalizeStoredMetadata(&r.Snapshot.Data)
	snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx, metadata: r.Snapshot.Data})
	snapshot = r.owner.metadataOutputContext(snapshot)
	if unfiltered {
		r.Snapshot.Data.ViewerRole = "admin"
	} else {
		r.Snapshot.Data, err = s.PagedWorkspaceMetadata(snapshot, workspace, principal)
		if err != nil {
			return nil, err
		}
		if err = metadataOutputError(snapshot); err != nil {
			return nil, err
		}
	}
	r.Snapshot.Revision = strconv.FormatInt(stamp.revision, 10)
	journalReady := s.db.journalReady.Load()
	if journalReady {
		if err = checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
			return nil, err
		}
	}
	if !projectsManifest {
		r.Snapshot.Versions = map[string]map[string]string{"projects": {}, "initiatives": {}}
		if journalReady {
			if err = r.versions(ctx, tx, workspace); err != nil {
				return nil, err
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return r, nil
}

// Recreate empty native containers from their headers. The fixed snapshot
// allowance covers these allocations, so they need no decode reservation.
func (r *SnapshotRead) seedEmptyManifestCollections(ctx context.Context, fields []string) ([]string, error) {
	selected := make([]string, 0, len(fields))
	target := reflect.ValueOf(&r.Snapshot.Data).Elem()
	for _, name := range fields {
		index, field, _ := metadataLogicalField(name)
		node := r.owner.source.fields[index]
		kind := field.Type.Kind()
		if node.generic || node.blocked || node.unavailable || node.size > metadataLogicalCollectionHeaderBytes ||
			(kind != reflect.Slice && kind != reflect.Map) || name == "projects" {
			selected = append(selected, name)
			continue
		}
		count, present, err := metadataLogicalCollectionSize(ctx, node)
		if err != nil {
			return nil, err
		}
		if count != 0 {
			selected = append(selected, name)
		} else if present {
			value := target.Field(field.Index[0])
			if kind == reflect.Slice {
				value.Set(reflect.MakeSlice(field.Type, 0, 0))
			} else {
				value.Set(reflect.MakeMap(field.Type))
			}
		}
	}
	return selected, ctx.Err()
}

func snapshotHeaderWork(ctx context.Context, node metadataLogicalNode, fields []string) (uint64, error) {
	cost := uint64(snapshotHeaderBaseWork)
	err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if slices.Contains(fields, key.String()) {
			if child.cost > (snapshotMaxWork-cost)/8 {
				return ErrScaleSnapshotLimit
			}
			cost += child.cost * 8
		}
		return nil
	})
	return cost, err
}

func (r *SnapshotRead) summaryUpdate(ctx context.Context, updates metadataLogicalNode, visit func(metadataLogicalNode) error) error {
	var selected metadataLogicalNode
	var latest time.Time
	updates.sparse = true
	err := r.owner.nativeArray(ctx, updates, func(i int, update metadataLogicalNode) error {
		if update.typ == reflect.TypeFor[domain.InitiativeUpdate]() {
			selected = update // Initiative pages only check whether a post exists.
			return ErrMetadataIterationDone
		}
		// The fixed snapshot allowance covers one timestamp at a time.
		update.sparse = true
		field, err := legacyMetadataRecordField(ctx, update, "CreatedAt")
		if err != nil {
			return err
		}
		var at time.Time
		if field.typ != nil {
			value, err := field.WireValue(ctx, snapshotHeaderBaseWork)
			if err != nil {
				return err
			}
			at = value.Interface().(time.Time)
		}
		if i == 0 || at.After(latest) {
			selected, latest = update, at
		}
		return nil
	})
	if errors.Is(err, ErrMetadataIterationDone) {
		err = nil
	}
	if err == nil && selected.typ != nil {
		return visit(selected)
	}
	return err
}

func snapshotSummaryFields(collection string, projectsManifest bool) []string {
	switch collection {
	case "projects":
		if projectsManifest {
			return projectsManifestProjectFields
		}
		return projectDirectoryListFields
	case "initiatives":
		if projectsManifest {
			return projectsManifestInitiativeFields
		}
		return snapshotInitiativeFields
	default:
		return snapshotDocumentFields
	}
}

func (r *SnapshotRead) milestoneWork(ctx context.Context, item metadataLogicalNode, add func(uint64, error) error) error {
	return item.Children(ctx, func(key reflect.Value, milestones metadataLogicalNode) error {
		if key.String() != "Milestones" {
			return nil
		}
		return r.owner.nativeArray(ctx, milestones, func(_ int, milestone metadataLogicalNode) error {
			return add(snapshotHeaderWork(ctx, milestone, directoryOutputFields(reflect.TypeFor[domain.ProjectMilestone](), "Description", "DescriptionRevisions")))
		})
	})
}

func (r *SnapshotRead) projectedWork(ctx context.Context, fields []string, limit uint64, projectsManifest bool) (uint64, error) {
	cost := uint64(4096)
	add := func(part uint64, err error) error {
		if err != nil {
			return err
		}
		if part > limit-cost {
			return ErrScaleSnapshotLimit
		}
		cost += part
		return nil
	}
	for _, name := range fields {
		index, _, _ := metadataLogicalField(name)
		node := r.owner.source.fields[index]
		var err error
		switch name {
		case "projects", "initiatives", "documents":
			if projectsManifest && name == "projects" && !node.generic && !node.blocked {
				// The native collection header gives a lower bound without
				// walking every project and milestone header.
				count, _, err := metadataLogicalCollectionSize(ctx, node)
				if err != nil {
					return 0, err
				}
				if uint64(count) > (limit-cost)/snapshotHeaderBaseWork {
					return 0, ErrScaleSnapshotLimit
				}
			}
			summaryFields := snapshotSummaryFields(name, projectsManifest)
			err = r.owner.nativeArray(ctx, node, func(_ int, item metadataLogicalNode) error {
				if err := add(snapshotHeaderWork(ctx, item, summaryFields)); err != nil {
					return err
				}
				if name != "projects" || projectsManifest {
					return nil
				}
				return r.milestoneWork(ctx, item, add)
			})
		case "projectUpdates", "initiativeUpdates":
			err = node.Children(ctx, func(key reflect.Value, updates metadataLogicalNode) error {
				if err := add(uint64(key.Len())*16+1024, nil); err != nil {
					return err
				}
				field := "ProjectID"
				if name == "initiativeUpdates" {
					field = "InitiativeID"
				}
				return r.summaryUpdate(ctx, updates, func(update metadataLogicalNode) error {
					return add(snapshotHeaderWork(ctx, update, []string{"ID", field, "CreatedAt", "Health"}))
				})
			})
		default:
			if node.cost > (snapshotMaxWork-(128<<10))/8 {
				return 0, ErrScaleSnapshotLimit
			}
			err = add(node.cost*8+128<<10, nil)
		}
		if err != nil {
			return 0, err
		}
	}
	return cost, ctx.Err()
}

// Charge each container and its referenced storage twice for projection.
// The native readers reserve their full decode estimates one row at a time.
func (r *SnapshotRead) loadMeasuredRows(ctx context.Context, name string) error {
	index, field, _ := metadataLogicalField(name)
	node := r.owner.source.fields[index]
	if node.blocked {
		return ErrBoundedMetadataCoverage
	}
	count, present, err := metadataLogicalCollectionSize(ctx, node)
	if err != nil || !present && name != "projects" {
		return err
	}
	stride := uint64(field.Type.Elem().Size())
	if uint64(count) > (snapshotMaxWork-r.work)/stride {
		return ErrScaleSnapshotLimit
	}
	container := bootstrapNativeAllocation(uint64(count) * stride)
	if field.Type.Kind() == reflect.Map {
		container = decodedMapBytes(count, field.Type.Key().Size()+field.Type.Elem().Size())
	}
	if err := r.reserve(ctx, 2*container+256); err != nil {
		return err
	}
	rows := reflect.ValueOf(&r.Snapshot.Data).Elem().Field(field.Index[0])
	if rows.Kind() == reflect.Map {
		rows.Set(reflect.MakeMapWithSize(field.Type, count))
	} else {
		rows.Set(reflect.MakeSlice(field.Type, count, count))
	}
	scratch := &ResourceRead{store: r.owner.store}
	defer scratch.Close()
	header := &DocumentDirectoryRead{owner: scratch}
	return node.children(ctx, false, func(key reflect.Value, item metadataLogicalNode) error {
		var cost uint64
		add := func(part uint64, err error) error {
			if err != nil {
				return err
			}
			if part > snapshotMaxWork-r.work-cost {
				return ErrScaleSnapshotLimit
			}
			cost += part
			return nil
		}
		var row reflect.Value
		var err error
		switch name {
		case "projects", "initiatives", "documents":
			fields := snapshotSummaryFields(name, false)
			if err := add(snapshotHeaderWork(ctx, item, fields)); err != nil {
				return err
			}
			if name == "projects" {
				if err := r.milestoneWork(ctx, item, add); err != nil {
					return err
				}
				var project domain.Project
				project, err = projectDirectoryNative(ctx, scratch, item, fields, true)
				row = reflect.ValueOf(project)
			} else {
				row, err = header.header(ctx, item, fields)
			}
		default:
			available := snapshotMaxWork - r.work
			if available < 128<<10 || item.cost > (available-(128<<10))/8 {
				return ErrScaleSnapshotLimit
			}
			cost = item.cost*8 + 128<<10
			row, err = scratch.node(ctx, item, false)
		}
		if err != nil {
			return err
		}
		// Admit the retained work while the decode reservation still covers
		// the value. Include bookkeeping for the lease and projection indexes.
		keep := 2 * (uint64(decodedValueBytes(row)) + uint64(decodedValueBytes(key)) + 512)
		if keep > snapshotMaxWork-r.work-cost {
			return ErrScaleSnapshotLimit
		}
		if err := r.reserve(ctx, keep); err != nil {
			return err
		}
		if rows.Kind() == reflect.Map {
			rows.SetMapIndex(key, row)
		} else {
			rows.Index(int(key.Int())).Set(row)
		}
		for _, release := range scratch.release {
			release()
		}
		clear(scratch.release)
		scratch.release = scratch.release[:0]
		return nil
	})
}

func (r *SnapshotRead) load(ctx context.Context, fields []string, projectsManifest bool) error {
	target := reflect.ValueOf(&r.Snapshot.Data).Elem()
	header := &DocumentDirectoryRead{owner: r.owner}
	for _, name := range fields {
		index, field, _ := metadataLogicalField(name)
		node := r.owner.source.fields[index]
		switch name {
		case "projects", "initiatives", "documents":
			value := target.Field(field.Index[0])
			if name == "projects" {
				value.Set(reflect.MakeSlice(value.Type(), 0, 0))
			} else {
				absent, err := node.isNil(ctx)
				if err != nil {
					return err
				}
				if !absent {
					value.Set(reflect.MakeSlice(value.Type(), 0, 0))
				}
			}
			summaryFields := snapshotSummaryFields(name, projectsManifest)
			if err := r.owner.nativeArray(ctx, node, func(_ int, item metadataLogicalNode) error {
				var result reflect.Value
				var err error
				if name == "projects" && !projectsManifest {
					var project domain.Project
					project, err = projectDirectoryNative(ctx, r.owner, item, summaryFields, true)
					result = reflect.ValueOf(project)
				} else {
					result, err = header.header(ctx, item, summaryFields)
				}
				if err == nil {
					value.Set(reflect.Append(value, result))
				}
				return err
			}); err != nil {
				return err
			}
		case "projectUpdates", "initiativeUpdates":
			value := target.Field(field.Index[0])
			value.Set(reflect.MakeMap(value.Type()))
			if err := node.Children(ctx, func(key reflect.Value, updates metadataLogicalNode) error {
				if err := r.owner.reserve(ctx, uint64(key.Len())*16+1024); err != nil {
					return err
				}
				selected := reflect.MakeSlice(value.Type().Elem(), 0, 0)
				field := "ProjectID"
				if name == "initiativeUpdates" {
					field = "InitiativeID"
				}
				if err := r.summaryUpdate(ctx, updates, func(update metadataLogicalNode) error {
					item, err := header.header(ctx, update, []string{"ID", field, "CreatedAt", "Health"})
					if err == nil {
						selected = reflect.Append(selected, item)
					}
					return err
				}); err != nil {
					return err
				}
				value.SetMapIndex(key, selected)
				return nil
			}); err != nil {
				return err
			}
		default:
			value, err := r.owner.node(ctx, node, false)
			if err != nil {
				return err
			}
			target.Field(field.Index[0]).Set(value)
		}
	}
	return ctx.Err()
}

// loadReferencedProjects reads the manifest headers of only the projects the
// loaded collections reference, each admitted against the manifest budget.
func (r *SnapshotRead) loadReferencedProjects(ctx context.Context, tx *sqlTx, workspace string, limit uint64) error {
	defaults, err := teamDefaultFavoriteProjects(ctx, tx, workspace)
	if err != nil {
		return err
	}
	ids := projectsManifestReferences(&r.Snapshot.Data, defaults)
	index, field, _ := metadataLogicalField("projects")
	value := reflect.ValueOf(&r.Snapshot.Data).Elem().Field(field.Index[0])
	value.Set(reflect.MakeSlice(value.Type(), 0, 0))
	header := &DocumentDirectoryRead{owner: r.owner}
	return r.owner.nativeArray(ctx, r.owner.source.fields[index], func(_ int, item metadataLogicalNode) error {
		if found, err := r.owner.nativeIDIn(ctx, item, ids); err != nil || !found {
			return err
		}
		cost, err := snapshotHeaderWork(ctx, item, projectsManifestProjectFields)
		if err != nil {
			return err
		}
		if cost > (limit-r.work)/2 {
			return ErrScaleSnapshotLimit
		}
		if err := r.owner.reserve(ctx, cost); err != nil {
			return err
		}
		r.work += cost * 2
		project, err := header.header(ctx, item, projectsManifestProjectFields)
		if err == nil {
			value.Set(reflect.Append(value, project))
		}
		return err
	})
}

func (r *SnapshotRead) versions(ctx context.Context, tx *sqlTx, workspace string) error {
	var count, keyBytes int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(LENGTH(field)+LENGTH(record_key)),0) FROM record_versions WHERE workspace_key=? AND deleted=0 AND field IN ('projects','initiatives')`, workspace).Scan(&count, &keyBytes); err != nil {
		return err
	}
	// LENGTH can count characters on external databases; four bytes per
	// character plus map/number/encoding overhead bounds the transfer.
	if count < 0 || keyBytes < 0 || count > snapshotMaxWork/512 || keyBytes > snapshotMaxWork/64 {
		return ErrScaleSnapshotLimit
	}
	if err := r.reserve(ctx, uint64(count)*512+uint64(keyBytes)*64+4096); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT field,record_key,version FROM record_versions WHERE workspace_key=? AND deleted=0 AND field IN ('projects','initiatives')`, workspace)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id string
		var version int64
		if err := rows.Scan(&kind, &id, &version); err != nil {
			return err
		}
		r.Snapshot.Versions[kind][id] = strconv.FormatInt(version, 10)
	}
	return rows.Err()
}
