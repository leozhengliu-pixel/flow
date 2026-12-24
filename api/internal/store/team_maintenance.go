package store

import (
	"context"
	"reflect"
	"sync"
	"time"

	"flow/api/internal/domain"
)

// TeamMaintenanceRead owns the ticker's partial installed teams/settings view.
// Includes only the team and project headers used by the scheduler.
// Keep the read open through the entire sweep, including issue mutations.
type TeamMaintenanceRead struct {
	Data    domain.Bootstrap
	release []func()
	once    sync.Once
}

func (r *TeamMaintenanceRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Data = domain.Bootstrap{}
			for _, release := range r.release {
				release()
			}
			r.release = nil
		})
	}
}

// BeginTeamMaintenanceRead preserves the installed accessor's physical/default
// workspace selection. It never reloads or normalizes canonical metadata.
func (s *SQLiteStore) BeginTeamMaintenanceRead(ctx context.Context, workspace string) (_ *TeamMaintenanceRead, found bool, err error) {
	if !s.BoundedMetadataEnabled() {
		data, found := s.WorkspaceMetadataFields(workspace, "teams", "teamSettings", "projects")
		if !found {
			return nil, false, nil
		}
		return &TeamMaintenanceRead{Data: data}, true, nil
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	owner, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		return nil, found, err
	}
	defer owner.Close()
	source, err := owner.retainSource(ctx, owner.workspace)
	if err != nil {
		return nil, true, err
	}
	defer source.Release()
	read := &TeamMaintenanceRead{}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	reserve := func(cost uint64) error {
		if cost > uint64(metadataWorkBytes()) {
			return ErrMetadataWorkBudget
		}
		_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(cost))
		if err == nil {
			read.release = append(read.release, release)
		}
		return err
	}
	if err := reserve(64 << 10); err != nil {
		return nil, true, err
	}
	needed := map[string]string{}
	var maxKeyCost uint64
	teams, _, _ := metadataLogicalField("teams")
	err = source.fields[teams].Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		return record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
			if key.String() != "ID" {
				return nil
			}
			if node.cost > (uint64(metadataWorkBytes())-4096)/8 {
				return ErrMetadataWorkBudget
			}
			if err := reserve(node.cost*8 + 4096); err != nil {
				return err
			}
			value, err := node.Value(ctx, int(node.cost))
			if err != nil {
				return err
			}
			id := value.String()
			read.Data.Teams = append(read.Data.Teams, domain.Team{ID: id})
			needed[id] = id
			maxKeyCost = max(maxKeyCost, node.cost)
			return nil
		})
	})
	if err != nil {
		return nil, true, err
	}
	if len(needed) == 0 {
		return read, true, nil
	}
	settings, _, _ := metadataLogicalField("teamSettings")
	fields := []string{"AutoCloseStale", "StaleMonths", "AutoArchiveMonths", "StaleStatusID", "TriageEnabled"}
	err = source.fields[settings].MapEntries(ctx, func(key, record metadataLogicalNode) error {
		if key.cost > maxKeyCost {
			return nil
		}
		if key.cost > (uint64(metadataWorkBytes())-4096)/4 {
			return ErrMetadataWorkBudget
		}
		_, releaseKey, err := s.tryAdmitAdditionalMetadataWork(ctx, int(key.cost)*4+4096)
		if err != nil {
			return err
		}
		defer releaseKey()
		decoded, err := key.Value(ctx, int(key.cost))
		if err != nil {
			return err
		}
		id, wanted := needed[decoded.String()]
		if wanted {
			cost := uint64(4096)
			if err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
				for _, name := range fields {
					if key.String() == name {
						if node.cost > (uint64(metadataWorkBytes())-cost)/8 {
							return ErrMetadataWorkBudget
						}
						cost += node.cost * 8
					}
				}
				return nil
			}); err != nil {
				return err
			}
			if err := reserve(cost); err != nil {
				return err
			}
			value := domain.TeamSettings{}
			target := reflect.ValueOf(&value).Elem()
			if err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
				for _, name := range fields {
					if key.String() == name {
						value, err := node.Value(ctx, int(cost))
						if err != nil {
							return err
						}
						target.FieldByName(name).Set(value)
					}
				}
				return nil
			}); err != nil {
				return err
			}
			if read.Data.TeamSettings == nil {
				read.Data.TeamSettings = map[string]domain.TeamSettings{}
			}
			read.Data.TeamSettings[id] = value
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, true, err
	}
	for _, settings := range read.Data.TeamSettings {
		if settings.AutoArchiveMonths <= 0 {
			continue
		}
		projects := &ResourceRead{store: s}
		read.release = append(read.release, projects.Close)
		err := scopedImageVisit(ctx, source, "projects", func(_ int, node metadataLogicalNode) error {
			value, err := cycleScheduleProjectNode(ctx, projects, node, "ID", "Status", "TeamIDs", "UpdatedAt", "ArchivedAt")
			if err == nil {
				read.Data.Projects = append(read.Data.Projects, value.Interface().(domain.Project))
			}
			return err
		})
		if err != nil {
			return nil, true, err
		}
		break
	}
	return read, true, nil
}

func projectAutoArchiveDue(project domain.Project, settings map[string]domain.TeamSettings, now time.Time) bool {
	if project.ArchivedAt != nil || (project.Status.Type != "completed" && project.Status.Type != "canceled") || len(project.TeamIDs) == 0 {
		return false
	}
	months := 0
	for _, id := range project.TeamIDs {
		value := settings[id].AutoArchiveMonths
		if value <= 0 {
			return false
		}
		months = max(months, value)
	}
	return project.UpdatedAt.Before(now.AddDate(0, -months, 0))
}

// ArchiveStaleProjects takes one batch from the maintenance snapshot and
// rechecks both the project and its teams against the write generation.
func (s *SQLiteStore) ArchiveStaleProjects(ctx context.Context, workspace string, snapshot domain.Bootstrap, now time.Time) error {
	const event = "settings.project_archive"
	const batch = 100
	ids := map[string]bool{}
	for _, project := range snapshot.Projects {
		if projectAutoArchiveDue(project, snapshot.TeamSettings, now) {
			ids[project.ID] = true
			if len(ids) == batch {
				break
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if !s.BoundedMetadataEnabled() {
		return s.MutateWorkspace(WithMetadataFields(ctx, "projects", "teamSettings"), workspace, event, "workspace", nil, func(data *domain.Bootstrap) error {
			changed := false
			for i := range data.Projects {
				project := &data.Projects[i]
				if ids[project.ID] && projectAutoArchiveDue(*project, data.TeamSettings, now) {
					project.ArchivedAt, project.UpdatedAt = &now, now
					changed = true
				}
			}
			if !changed {
				return ErrNoMutation
			}
			return nil
		})
	}
	return s.smallRecordWrite(ctx, workspace, false, func(ctx context.Context, a *smallRecordAttempt) error {
		if s.SmallRecordWritesEnabled() && s.RecordJournalReady() {
			if handled, err := a.archiveProjectBatch(ctx, event, ids, now); handled || err != nil {
				return err
			}
		}
		// An inline collection needs the exact-image writer to preserve
		// duplicate IDs. In a mixed collection it would treat a missing
		// canonical row for a prefix project as a peer deletion.
		if err := a.current(ctx); err != nil {
			return err
		}
		if err := a.checkArchiveLayout(ctx); err != nil {
			return err
		}
		image, _, err := a.archiveProjectImage(ctx, a.source, ids, now)
		if err != nil {
			return err
		}
		defer image.Release()
		candidate, err := s.persistLegacyMetadataImage(ctx, a.tx, a.workspace, a.source, image)
		if err != nil {
			return err
		}
		return a.commitEvent(ctx, candidate, event, "workspace", nil)
	})
}

// The maintenance list is only a set of candidates. Re-evaluate the entire
// predicate using the normalized projects and settings of one generation.
func (a *smallRecordAttempt) archiveProjectImage(ctx context.Context, source *metadataLogicalSource, ids map[string]bool, now time.Time) (*metadataLogicalSource, []RecordKey, error) {
	if err := source.Retain(); err != nil {
		return nil, nil, err
	}
	inputs := &issueHotInputs{store: a.store, source: source}
	defer inputs.close()
	teams := map[string]bool{}
	projects := map[int]domain.Project{}
	visit := func(ordinal int, node metadataLogicalNode) error {
		value, err := cycleScheduleProjectNode(ctx, a.owner, node, "ID", "Status", "TeamIDs", "UpdatedAt", "ArchivedAt")
		if err != nil {
			return err
		}
		project := value.Interface().(domain.Project)
		for _, id := range project.TeamIDs {
			if err := inputs.addKey(ctx, teams, id); err != nil {
				return err
			}
		}
		projects[ordinal] = project
		return nil
	}
	field, _, _ := metadataLogicalField("projects")
	if index := source.fields[field].documentProjectIndex(); index != nil {
		for id := range ids {
			for _, ordinal := range index.projects[id] {
				if err := visit(ordinal, index.rows[ordinal].node); err != nil {
					return nil, nil, err
				}
			}
		}
	} else if err := scopedImageVisit(ctx, source, "projects", func(ordinal int, node metadataLogicalNode) error {
		match, err := issueHotMatches(ctx, node, "ID", ids)
		if err != nil || !match {
			return err
		}
		return visit(ordinal, node)
	}); err != nil {
		return nil, nil, err
	}
	if err := inputs.selectMap(ctx, "teamSettings", teams, "AutoArchiveMonths"); err != nil {
		return nil, nil, err
	}
	var keys []RecordKey
	patch := map[int]map[string]reflect.Value{}
	for ordinal, project := range projects {
		if projectAutoArchiveDue(project, inputs.data.TeamSettings, now) {
			patch[ordinal] = map[string]reflect.Value{"ArchivedAt": reflect.ValueOf(&now), "UpdatedAt": reflect.ValueOf(now)}
			keys = append(keys, RecordKey{Kind: "projects", ID: project.ID})
		}
	}
	if len(patch) == 0 {
		return nil, nil, ErrNoMutation
	}
	image, err := source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "projects" {
			return portfolioCollection{base: node, fields: patch}, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
	return image, keys, err
}

// Archive sweeps can move the journal by hundreds of entries without
// changing the metadata revision. Keep the local proof within reach of
// the next writer. This is a hint, never an acknowledgement of delivery.
type archiveCheckpointKey struct{}

// TryArchiveCheckpoint runs between independent, already committed issue
// writes. Never queue for a workspace lock, retry, or start a full rebuild.
// The normal incremental verifier checks all intervening transactions;
// the number of candidates says nothing about their contents or order.
func (s *SQLiteStore) TryArchiveCheckpoint(ctx context.Context, workspace string, completed int) bool {
	const interval = 64
	r := s.metadataResidency
	if completed <= 0 || completed%interval != 0 || r == nil || !r.requireCoverage || !s.RecordJournalReady() ||
		!s.db.projectSplitReads.Load() || coldIncrementalDisabled.Load() || ctx.Err() != nil ||
		workspaceReadPinned(ctx) || ctx.Value(authorizationSnapshotKey{}) != nil || ctx.Value(metadataRecordScopeKey{}) != nil {
		return false
	}
	key := coldLabelCacheKey{r, workspace}
	known, ok := knownColdPublication(key)
	if !ok {
		return false
	}
	base := coldPublishBase{workspace: workspace, source: known.source, state: known.state}
	exact := base.exactProjectBase()
	base.release()
	if !exact {
		return false
	}
	ctx, release, ok := r.reloadBuilds.tryReload(ctx, workspace, "checkpoint")
	if !ok {
		return false
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	ctx = context.WithValue(ctx, archiveCheckpointKey{}, true)
	ctx = context.WithValue(ctx, refreshWithoutWaitKey{}, true)
	return s.prepareAndInstallKnown(ctx, workspace, true, false) == nil
}

// A sweep retains its maintenance read. Both the parser and the subsequent
// normalizer need independent allowances, without waiting for that read.
// An optional save refresh also gives up the build slot if work is busy.
func (s *SQLiteStore) admitPublicationWork(ctx context.Context, bytes int) (context.Context, func(), error) {
	if ctx.Value(archiveCheckpointKey{}) != nil || ctx.Value(documentSaveCatchUpKey{}) != nil && ctx.Value(refreshWithoutWaitKey{}) != nil {
		return s.tryMetadataWork(ctx, bytes, true)
	}
	return s.admitMetadataWork(ctx, bytes)
}
