package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"

	"flow/api/internal/domain"
)

// Unproven or oversized defaults require reloading before a viewer
// change can be certified. A count of zero proves all creators explicit.
type initiativeCreatorDefaults struct {
	offset, size int64
	ordinals     [16]int
	count        int
}

func (frame metadataLogicalNode) rememberInitiativeDefaults(d initiativeCreatorDefaults) {
	d.offset, d.size = frame.offset, frame.size
	frame.source.memoMu.Lock()
	frame.source.initiativeDefaults = &d
	frame.source.memoMu.Unlock()
}

func (frame metadataLogicalNode) initiativeCreatorDefaults() *initiativeCreatorDefaults {
	frame.source.memoMu.Lock()
	defer frame.source.memoMu.Unlock()
	d := frame.source.initiativeDefaults
	if d == nil || frame.offset != d.offset || frame.size != d.size {
		return nil
	}
	return d
}

type metadataLogicalNormalizer struct {
	store    *SQLiteStore
	source   *metadataLogicalSource
	stage    *migrationStage
	base     domain.Bootstrap
	work     *metadataLogicalNormalizeWork
	baseWork int
	// limit is the per-record work limit (metadataRecordWorkLimit); zero
	// reads it from the store.
	limit  int
	values *metadataLogicalBuilder
}

func (n *metadataLogicalNormalizer) workLimit() int {
	if n.limit > 0 {
		return n.limit
	}
	return n.store.metadataRecordWorkLimit()
}

// Cold normalization runs the original normalizer on one owned record and its
// dependencies. Cross-record lookup/count/uniqueness state lives in a bounded
// disk index, rather than another complete Bootstrap.
func (s *SQLiteStore) normalizeMetadataLogicalSource(ctx context.Context, source *metadataLogicalSource) (_ *metadataLogicalSource, err error) {
	return s.normalizeMetadataLogicalSourceIn(ctx, source, nil, false)
}

// normalizeMetadataLogicalSourceIn writes the normalized source in lineage,
// the spool group of the workspace's installed generation when it replaces
// one (logical_spool_group.go), else in a new group.
func (s *SQLiteStore) normalizeMetadataLogicalSourceIn(ctx context.Context, source *metadataLogicalSource, lineage *metadataLogicalSpoolGroup, preparation bool) (_ *metadataLogicalSource, err error) {
	ctx = metadataLogicalSourceScratchContext(ctx, source)
	n, ctx, done, err := s.newMetadataLogicalNormalizer(ctx, source, preparation)
	if err != nil {
		return nil, err
	}
	defer done()
	builder, err := newMetadataLogicalBuilderIn(ctx, lineage)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			builder.Close()
		}
	}()
	err = source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		return n.field(ctx, builder, name, node)
	})
	if err != nil {
		return nil, err
	}
	return builder.Finish(source.Stamp())
}

// newMetadataLogicalNormalizer prepares the normalizer of source: its stage,
// its admitted base work, the normalized base (workspaceSettings and the core
// fields) and the cross-record index of source's index fields. It returns the
// context the normalization runs in and the function that releases it all.
func (s *SQLiteStore) newMetadataLogicalNormalizer(ctx context.Context, source *metadataLogicalSource, preparation bool) (_ *metadataLogicalNormalizer, _ context.Context, done func(), err error) {
	stage, err := newMigrationStage(ctx)
	if err != nil {
		return nil, ctx, nil, err
	}
	cleanup := []func(){func() { stage.Close() }}
	cleanupAll := func() {
		for i := len(cleanup) - 1; i >= 0; i-- {
			if cleanup[i] != nil {
				cleanup[i]()
			}
		}
	}
	defer func() {
		if err != nil {
			cleanupAll()
		}
	}()
	// This private index is consumed on the same connection and discarded.
	// Keep its writes in one transaction so the scratch pages can stay dirty
	// in SQLite's bounded page cache between index inserts.
	if _, err := stage.db.ExecContext(ctx, "BEGIN"); err != nil {
		return nil, ctx, nil, err
	}
	for _, query := range []string{
		`CREATE TABLE logical_values(kind TEXT NOT NULL,key TEXT NOT NULL,ordinal INTEGER NOT NULL,value BLOB,frame_offset INTEGER,frame_size INTEGER,frame_cost INTEGER,frame_unavailable INTEGER,frame_blocked INTEGER,PRIMARY KEY(kind,key))`,
		`CREATE INDEX logical_values_order ON logical_values(kind,ordinal)`,
		`CREATE TABLE logical_counts(kind TEXT NOT NULL,key TEXT NOT NULL,total INTEGER NOT NULL,PRIMARY KEY(kind,key))`,
		`CREATE TABLE logical_states(ordinal INTEGER PRIMARY KEY,team TEXT NOT NULL,id TEXT NOT NULL,is_default INTEGER NOT NULL,is_backlog INTEGER NOT NULL)`,
		`CREATE TABLE logical_issues(ordinal INTEGER PRIMARY KEY,id TEXT NOT NULL,parent TEXT)`,
		`CREATE INDEX logical_issue_ids ON logical_issues(id,ordinal)`,
		`CREATE INDEX logical_issue_parents ON logical_issues(parent,ordinal)`,
	} {
		if _, err := stage.exec(ctx, 4096, query); err != nil {
			return nil, ctx, nil, err
		}
	}
	n := &metadataLogicalNormalizer{store: s, source: source, stage: stage, limit: s.metadataRecordWorkLimit()}
	baseCost := uint64(64 << 10)
	if err := source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		if name == "workspace" || name == "viewer" || name == "viewerRole" || name == "workspaceSettings" {
			if err := checkMetadataRecordWork(name, node.cost, 4, 0, int(baseCost), n.limit); err != nil {
				return err
			}
			baseCost += node.cost * 4
		}
		return nil
	}); err != nil {
		return nil, ctx, nil, err
	}
	n.baseWork = int(baseCost)
	var releaseBase func()
	if preparation || workspaceReadPinned(ctx) {
		// The allowance holder may need this very reader. Record the demand
		// and unwind the attempt before its work retry waits for room.
		ctx, releaseBase, err = s.tryAdmitSnapshotWork(ctx, n.baseWork, true)
	} else {
		ctx, releaseBase, err = s.admitPublicationWork(ctx, n.baseWork)
	}
	if err != nil {
		return nil, ctx, nil, err
	}
	cleanup = append(cleanup, releaseBase)
	n.values, err = newMetadataLogicalBuilder(ctx)
	if err != nil {
		return nil, ctx, nil, err
	}
	values := n.values
	cleanup = append(cleanup, values.Close)
	n.base, err = source.Select(ctx, MetadataRecordScope{Fields: []string{"workspaceSettings"}}, metadataPolicyBytes)
	if err != nil {
		return nil, ctx, nil, err
	}
	normalizeStoredMetadata(&n.base)
	if err := n.index(ctx); err != nil {
		return nil, ctx, nil, err
	}
	return n, ctx, cleanupAll, nil
}

// field writes the normalized value of one raw field (node) into builder.
func (n *metadataLogicalNormalizer) field(ctx context.Context, builder *metadataLogicalBuilder, name string, node metadataLogicalNode) error {
	index, _, ok := metadataLogicalField(name)
	if !ok || name == "-" {
		return nil
	}
	if err := builder.inheritLocations(node.source); err != nil {
		return err
	}
	if node.typ.Kind() != reflect.Map && (node.typ.Kind() != reflect.Slice || node.typ.Elem().Kind() == reflect.Uint8) {
		value := reflect.ValueOf(n.base).Field(index)
		// The normalizer only modifies workspaceSettings among scalar
		// metadata fields. Keep all other actual stored scalar values.
		if name != "workspaceSettings" {
			owned, release, err := n.value(ctx, name, node)
			if err != nil {
				return err
			}
			defer release()
			value = owned
		}
		if err := builder.auditJSONLocations(value); err != nil {
			return err
		}
		return builder.Field(name, value)
	}
	nilValue, err := node.isNil(ctx)
	if err != nil {
		return err
	}
	emptyDefault := reflect.ValueOf(n.base).Field(index)
	if name == "integrationDeliveries" || name == "integrationConnections" {
		if nilValue {
			return builder.Field(name, emptyDefault)
		}
		var normalized metadataAggregateNode = metadataAggregateStoredNode{value: node}
		if name == "integrationConnections" {
			normalized = integrationConnectionDefaultsNode{base: node}
		}
		written, err := builder.writeAggregateNode(normalized, 0)
		if err == nil {
			builder.source.fields[index] = written
		}
		return err
	}
	if nilValue && !emptyDefault.IsNil() || name == "projectStatuses" {
		// Empty project statuses synthesize the standard ordered list.
		empty := true
		err := node.Children(ctx, func(reflect.Value, metadataLogicalNode) error {
			empty = false
			return errMetadataAggregateStop
		})
		if err != nil && !errors.Is(err, errMetadataAggregateStop) {
			return err
		}
		if empty && emptyDefault.Len() > 0 && name != "userSettings" && name != "notificationPreferences" && name != "teamSettings" {
			return builder.Field(name, emptyDefault)
		}
		nilValue = false
	}
	if err := builder.BeginCollection(name, nilValue); err != nil {
		return err
	}
	var defaults *initiativeCreatorDefaults
	if name == "initiatives" {
		defaults = &initiativeCreatorDefaults{}
	}
	ordinal := 0
	if err := node.Children(ctx, func(key reflect.Value, item metadataLogicalNode) error {
		owned, release, err := n.value(ctx, name, item)
		if err != nil {
			return err
		}
		defer release()
		// Capture provenance before normalization substitutes the viewer.
		if defaults != nil && owned.Interface().(domain.Initiative).Creator.ID == "" {
			if defaults.count == len(defaults.ordinals) {
				defaults = nil
			} else {
				defaults.ordinals[defaults.count] = ordinal
				defaults.count++
			}
		}
		normalized, err := n.record(ctx, name, key, owned, ordinal)
		ordinal++
		if err != nil {
			return err
		}
		if node.typ.Kind() == reflect.Slice {
			key = reflect.Value{}
		}
		if err := builder.auditJSONLocations(normalized); err != nil {
			return err
		}
		if err := builder.Append(key, normalized); err != nil {
			return err
		}
		if name == "userSettings" || name == "notificationPreferences" || name == "teamSettings" {
			return n.put(ctx, "seen:"+name, key.String(), ordinal, []byte("true"))
		}
		return nil
	}); err != nil {
		return err
	}
	if err := n.missing(ctx, builder, name); err != nil {
		return err
	}
	if err := builder.EndCollection(); err != nil {
		return err
	}
	if defaults != nil {
		builder.source.fields[index].rememberInitiativeDefaults(*defaults)
	}
	return nil
}

// item normalizes one raw collection item (item, under key) of field name at
// ordinal. release ends the record's work allowance; the caller holds it
// until the normalized value is written.
func (n *metadataLogicalNormalizer) item(ctx context.Context, name string, key reflect.Value, item metadataLogicalNode, ordinal int) (reflect.Value, func(), error) {
	owned, release, err := n.value(ctx, name, item)
	if err != nil {
		return reflect.Value{}, nil, err
	}
	normalized, err := n.record(ctx, name, key, owned, ordinal)
	if err != nil {
		release()
		return reflect.Value{}, nil, err
	}
	return normalized, release, nil
}

// metadataRecordWorkFactor is the work a normalized record reserves per
// byte of decode cost (logical_capacity.go): eight. Tests raise it to give a
// record of a few megabytes the work of one of tens of megabytes.
var metadataRecordWorkFactorOverride atomic.Int64

func metadataRecordWorkFactor() int {
	if factor := metadataRecordWorkFactorOverride.Load(); factor > 0 {
		return int(factor)
	}
	return 8
}

// SetMetadataRecordWorkFactorForTesting sets the work a normalized record
// reserves per byte of decode cost and returns the function that restores
// it.
func SetMetadataRecordWorkFactorForTesting(factor int) func() {
	previous := metadataRecordWorkFactorOverride.Swap(int64(factor))
	return func() { metadataRecordWorkFactorOverride.Store(previous) }
}

// value decodes the record node of collection name under its own work
// operation: eight times its decode cost plus 64 KiB beside the base work,
// checked against the per-record limit before any of it is reserved.
func (n *metadataLogicalNormalizer) value(ctx context.Context, name string, node metadataLogicalNode) (reflect.Value, func(), error) {
	factor := metadataRecordWorkFactor()
	if err := checkMetadataRecordWork(name, node.cost, factor, 64<<10, n.baseWork, n.workLimit()); err != nil {
		return reflect.Value{}, nil, err
	}
	operation, err := startMetadataLogicalNormalizeWork(ctx, n.store, n.baseWork, int(node.cost)*factor+64<<10)
	if err != nil {
		return reflect.Value{}, nil, err
	}
	previous := n.work
	n.work = operation
	release := func() {
		operation.Close()
		n.work = previous
	}
	value, err := node.Value(ctx, int(node.cost))
	if err != nil {
		release()
		return reflect.Value{}, nil, err
	}
	return value, release, nil
}

func (n *metadataLogicalNormalizer) put(ctx context.Context, kind, key string, ordinal int, raw []byte) error {
	_, err := n.stage.exec(ctx, int64(len(raw)+len(key)+len(kind)+256),
		`INSERT INTO logical_values(kind,key,ordinal,value) VALUES(?,?,?,?) ON CONFLICT(kind,key) DO UPDATE SET ordinal=excluded.ordinal,value=excluded.value,frame_offset=NULL,frame_size=NULL,frame_cost=NULL,frame_unavailable=NULL,frame_blocked=NULL`,
		kind, key, ordinal, raw)
	return err
}

func (n *metadataLogicalNormalizer) get(ctx context.Context, kind, key string, output any) (bool, error) {
	found, release, err := n.getAdmitted(ctx, kind, key, output)
	if err != nil {
		return false, err
	}
	if _, scalar := output.(*bool); scalar {
		release()
	} else if n.work != nil {
		n.work.keep(release)
	} else {
		release()
	}
	return found, nil
}

func (n *metadataLogicalNormalizer) count(ctx context.Context, kind, key string) (int, error) {
	var result int
	err := n.stage.db.QueryRowContext(ctx, `SELECT total FROM logical_counts WHERE kind=? AND key=?`, kind, key).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return result, err
}

func (n *metadataLogicalNormalizer) index(ctx context.Context) error {
	return n.source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		if !slices.Contains([]string{"users", "teams", "states", "labels", "issues", "projectStatuses", "projects", "initiatives"}, name) {
			return nil
		}
		ordinal := 0
		err := node.Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
			owned, release, err := n.value(ctx, name, item)
			if err != nil {
				return err
			}
			defer release()
			if name == "projects" || name == "initiatives" || name == "issues" {
				ids := []string(nil)
				if name == "projects" {
					project := owned.Interface().(domain.Project)
					if project.ArchivedAt == nil {
						ids = project.LabelIDs
					}
				} else if name == "initiatives" {
					ids = owned.Interface().(domain.Initiative).LabelIDs
				} else {
					issue := owned.Interface().(domain.Issue)
					if _, err := n.stage.exec(ctx, int64(len(issue.ID)+256),
						`INSERT INTO logical_issues(ordinal,id,parent) VALUES(?,?,?)`, ordinal, issue.ID, issue.ParentID); err != nil {
						return err
					}
					ordinal++
					if issue.ArchivedAt == nil {
						ids = labelIDs(issue.Labels)
						if issue.Project != nil {
							if err := n.increment(ctx, "projects", issue.Project.ID); err != nil {
								return err
							}
						}
					}
				}
				seen := map[string]bool{}
				for _, id := range ids {
					if id == "" || seen[id] {
						continue
					}
					seen[id] = true
					if err := n.increment(ctx, "labels", id); err != nil {
						return err
					}
				}
				return nil
			}
			if name == "states" {
				mini := domain.Bootstrap{States: []domain.WorkflowState{owned.Interface().(domain.WorkflowState)}}
				normalizeStoredMetadata(&mini)
				owned = reflect.ValueOf(mini.States[0])
				state := mini.States[0]
				if _, err := n.stage.exec(ctx, int64(len(state.ID)+len(state.TeamID)+256),
					`INSERT INTO logical_states(ordinal,team,id,is_default,is_backlog) VALUES(?,?,?,?,?)`,
					ordinal, state.TeamID, state.ID, state.Default, state.Type == "backlog"); err != nil {
					return err
				}
			}
			if name == "projectStatuses" {
				mini := domain.Bootstrap{ProjectStatuses: []domain.ProjectStatus{owned.Interface().(domain.ProjectStatus)}}
				normalizeStoredMetadata(&mini)
				if mini.ProjectStatuses[0].Position == 0 && ordinal > 0 {
					mini.ProjectStatuses[0].Position = float64(ordinal)
				}
				owned = reflect.ValueOf(mini.ProjectStatuses[0])
			}
			id, ok := metadataRecordValueKey(owned)
			if !ok {
				return ErrMetadataRecordQuery
			}
			if err := n.putTyped(ctx, name, id, ordinal, owned, item.source); err != nil {
				return err
			}
			ordinal++
			return nil
		})
		if err != nil {
			return err
		}
		if name == "projectStatuses" && ordinal == 0 {
			for ordinal, status := range n.base.ProjectStatuses {
				if err := n.putTyped(ctx, name, status.ID, ordinal, reflect.ValueOf(status), nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (n *metadataLogicalNormalizer) increment(ctx context.Context, kind, key string) error {
	_, err := n.stage.exec(ctx, int64(len(key)+len(kind)+128),
		`INSERT INTO logical_counts(kind,key,total) VALUES(?,?,1) ON CONFLICT(kind,key) DO UPDATE SET total=total+1`, kind, key)
	return err
}

func (n *metadataLogicalNormalizer) record(ctx context.Context, name string, key reflect.Value, item reflect.Value, ordinal int) (reflect.Value, error) {
	mini := domain.Bootstrap{Viewer: n.base.Viewer}
	index, field, _ := metadataLogicalField(name)
	target := reflect.ValueOf(&mini).Elem().Field(index)
	isMap := field.Type.Kind() == reflect.Map
	if isMap {
		target.Set(reflect.MakeMap(field.Type))
		target.SetMapIndex(key, item)
	} else {
		target.Set(reflect.MakeSlice(field.Type, 1, 1))
		target.Index(0).Set(item)
	}
	user := func(value domain.User) error {
		var current domain.User
		found, err := n.get(ctx, "users", value.ID, &current)
		if found {
			mini.Users = append(mini.Users, current)
		}
		return err
	}
	restoreProjectStatus := false
	switch name {
	case "members":
		if err := user(mini.Members[0].User); err != nil {
			return item, err
		}
	case "projects":
		project := &mini.Projects[0]
		var status domain.ProjectStatus
		if found, err := n.get(ctx, "projectStatuses", project.Status.ID, &status); err != nil {
			return item, err
		} else if found {
			mini.ProjectStatuses = []domain.ProjectStatus{status}
		} else {
			restoreProjectStatus = true
		}
		if project.Lead != nil {
			if err := user(*project.Lead); err != nil {
				return item, err
			}
		}
		if project.Creator != nil {
			if err := user(*project.Creator); err != nil {
				return item, err
			}
		}
	case "initiatives":
		initiative := mini.Initiatives[0]
		if initiative.Creator.ID == "" {
			if err := user(n.base.Viewer); err != nil {
				return item, err
			}
		}
		if err := user(initiative.Creator); err != nil {
			return item, err
		}
		if initiative.Owner != nil {
			if err := user(*initiative.Owner); err != nil {
				return item, err
			}
		}
	case "projectUpdates":
		for _, update := range mini.ProjectUpdates[key.String()] {
			if err := user(update.User); err != nil {
				return item, err
			}
		}
	case "initiativeUpdates":
		for _, update := range mini.InitiativeUpdates[key.String()] {
			if err := user(update.User); err != nil {
				return item, err
			}
		}
	case "comments":
		for _, comment := range mini.Comments[key.String()] {
			if err := user(comment.User); err != nil {
				return item, err
			}
		}
	case "activities":
		for _, activity := range mini.Activities[key.String()] {
			if err := user(activity.Actor); err != nil {
				return item, err
			}
		}
	case "notifications":
		if err := user(mini.Notifications[0].Actor); err != nil {
			return item, err
		}
	case "teamSettings", "cycleSettings":
		var team domain.Team
		if found, err := n.get(ctx, "teams", key.String(), &team); err != nil {
			return item, err
		} else if found {
			mini.Teams = []domain.Team{team}
			var stateID string
			err := n.stage.db.QueryRowContext(ctx,
				`SELECT id FROM logical_states WHERE (team='' OR team=?) AND (is_default=1 OR is_backlog=1) ORDER BY is_default DESC,ordinal LIMIT 1`,
				team.ID).Scan(&stateID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return item, err
			}
			if err == nil {
				mini.States = []domain.WorkflowState{{ID: stateID, TeamID: team.ID, Default: true}}
			}
		}
	}
	normalizeStoredMetadata(&mini)
	target = reflect.ValueOf(mini).Field(index)
	if isMap {
		return target.MapIndex(key), nil
	}
	result := target.Index(0)
	switch name {
	case "projects":
		if restoreProjectStatus {
			mini.Projects[0].Status = item.Interface().(domain.Project).Status
			result = reflect.ValueOf(mini.Projects[0])
		}
		count, err := n.count(ctx, "projects", mini.Projects[0].ID)
		if err != nil {
			return item, err
		}
		mini.Projects[0].IssueCount = count
		result = reflect.ValueOf(mini.Projects[0])
	case "issues":
		issue := mini.Issues[0]
		original := item.Interface().(domain.Issue)
		if original.ParentID != nil {
			var parent int
			err := n.stage.db.QueryRowContext(ctx, `SELECT ordinal FROM logical_issues WHERE id=? ORDER BY ordinal DESC LIMIT 1`, *original.ParentID).Scan(&parent)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return item, err
			}
			if err == nil && parent != ordinal {
				issue.ParentID = original.ParentID
			}
		}
		var lastOrdinal int
		err := n.stage.db.QueryRowContext(ctx, `SELECT ordinal FROM logical_issues WHERE id=? ORDER BY ordinal DESC LIMIT 1`, issue.ID).Scan(&lastOrdinal)
		if err != nil {
			return item, err
		}
		if lastOrdinal == ordinal {
			last, started := -1, false
			for {
				var child string
				var childOrdinal int
				where := ""
				args := []any{issue.ID, ordinal}
				if started {
					where = " AND ordinal>?"
					args = append(args, last)
				}
				err := n.stage.db.QueryRowContext(ctx,
					`SELECT id,ordinal FROM logical_issues WHERE parent=? AND ordinal<>?`+where+` ORDER BY ordinal LIMIT 1`,
					args...).Scan(&child, &childOrdinal)
				if errors.Is(err, sql.ErrNoRows) {
					break
				}
				if err != nil {
					return item, err
				}
				last, started = childOrdinal, true
				if !slices.Contains(issue.SubIssueIDs, child) {
					issue.SubIssueIDs = append(issue.SubIssueIDs, child)
				}
			}
		}
		for i, label := range issue.Labels {
			var current domain.IssueLabel
			found, err := n.get(ctx, "labels", label.ID, &current)
			if err != nil {
				return item, err
			}
			if found {
				normalized, err := n.record(ctx, "labels", reflect.Value{}, reflect.ValueOf(current), 0)
				if err != nil {
					return item, err
				}
				issue.Labels[i] = normalized.Interface().(domain.IssueLabel)
			}
			issue.Labels[i].IssueCount = 0
		}
		result = reflect.ValueOf(issue)
	case "labels":
		count, err := n.count(ctx, "labels", mini.Labels[0].ID)
		if err != nil {
			return item, err
		}
		mini.Labels[0].IssueCount = count
		result = reflect.ValueOf(mini.Labels[0])
	case "projectStatuses":
		if mini.ProjectStatuses[0].Position == 0 && ordinal > 0 {
			mini.ProjectStatuses[0].Position = float64(ordinal)
		}
		result = reflect.ValueOf(mini.ProjectStatuses[0])
	case "releasePipelines":
		pipeline := mini.ReleasePipelines[0]
		original := item.Interface().(domain.ReleasePipeline)
		if original.SlugID == "" {
			base := legacyReleaseSlug(original.Name)
			if base == "" {
				base = fmt.Sprintf("pipeline-%d", ordinal+1)
			}
			candidate := base
			for suffix := 2; ; suffix++ {
				var exists bool
				if found, err := n.get(ctx, "pipelineSlugs", candidate, &exists); err != nil {
					return item, err
				} else if !found {
					break
				}
				candidate = fmt.Sprintf("%s-%d", base, suffix)
			}
			pipeline.SlugID = candidate
		}
		if err := n.put(ctx, "pipelineSlugs", pipeline.SlugID, ordinal, []byte("true")); err != nil {
			return item, err
		}
		result = reflect.ValueOf(pipeline)
	}
	return result, nil
}

func (n *metadataLogicalNormalizer) missing(ctx context.Context, builder *metadataLogicalBuilder, name string) error {
	kind := "users"
	if name == "teamSettings" {
		kind = "teams"
	} else if name != "userSettings" && name != "notificationPreferences" {
		return nil
	}
	last, started := "", false
	for {
		var key string
		var ordinal int
		where := ""
		args := []any{kind}
		if started {
			where = " AND key>?"
			args = append(args, last)
		}
		err := n.stage.db.QueryRowContext(ctx, `SELECT key,ordinal FROM logical_values WHERE kind=?`+where+` ORDER BY key LIMIT 1`, args...).Scan(&key, &ordinal)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		last, started = key, true
		var seen bool
		if found, err := n.get(ctx, "seen:"+name, key, &seen); err != nil {
			return err
		} else if found {
			continue
		}
		operation, err := startMetadataLogicalNormalizeWork(ctx, n.store, n.baseWork, 64<<10)
		if err != nil {
			return err
		}
		previous := n.work
		n.work = operation
		err = func() error {
			defer operation.Close()
			defer func() { n.work = previous }()
			_, field, _ := metadataLogicalField(name)
			value := reflect.Zero(field.Type.Elem())
			switch name {
			case "userSettings":
				value = reflect.ValueOf(defaultUserSettings(key))
			case "notificationPreferences":
				value = reflect.ValueOf(defaultNotificationPreferences(key))
			case "teamSettings":
				var err error
				value, err = n.record(ctx, name, reflect.ValueOf(key), value, ordinal)
				if err != nil {
					return err
				}
			}
			if err := builder.auditJSONLocations(value); err != nil {
				return err
			}
			return builder.Append(reflect.ValueOf(key), value)
		}()
		if err != nil {
			return err
		}
	}
}
