package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"

	"flow/api/internal/domain"
)

type ScaleSnapshot struct {
	Data     domain.Bootstrap
	Revision string
	Versions map[string]map[string]string
}

// ReadScaleSnapshot pairs summary inputs with record versions at one SQL
// revision. Delivery must validate the caller's access after using the data.
func (s *SQLiteStore) ReadScaleSnapshot(ctx context.Context, workspace, principal string, unfiltered bool) (ScaleSnapshot, error) {
	return s.readScaleSnapshot(ctx, workspace, principal, unfiltered, false)
}

// ReadProjectsManifestSnapshot puts a smaller ceiling on optional startup
// metadata and leaves per-record versions to the query endpoint.
func (s *SQLiteStore) ReadProjectsManifestSnapshot(ctx context.Context, workspace, principal string, unfiltered bool) (ScaleSnapshot, error) {
	return s.readScaleSnapshot(ctx, workspace, principal, unfiltered, true)
}

func (s *SQLiteStore) readScaleSnapshot(ctx context.Context, workspace, principal string, unfiltered, projectsManifest bool) (ScaleSnapshot, error) {
	if s.BoundedMetadataEnabled() {
		if !metadataOutputOwnerPresent(ctx) {
			return ScaleSnapshot{}, ErrBoundedMetadataCoverage
		}
		read, err := s.beginSnapshotRead(ctx, workspace, principal, unfiltered, projectsManifest)
		if err != nil {
			return ScaleSnapshot{}, err
		}
		if !registerMetadataOutputClose(ctx, read.Close) {
			read.Close()
			return ScaleSnapshot{}, ErrBoundedMetadataCoverage
		}
		return read.Snapshot, nil
	}
	for attempt := 1; ; attempt++ {
		tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return ScaleSnapshot{}, err
		}
		stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, workspace)
		if err != nil {
			_ = tx.Rollback()
			return ScaleSnapshot{}, err
		}
		accessChangedReadHook(ctx, attempt)
		data, err := s.scaleMetadataAt(ctx, workspace, principal, unfiltered, tx, stamp, epoch, projectsManifest)
		if errors.Is(err, ErrResourceAccessChanged) {
			_ = tx.Rollback()
			if err := s.accessChangedReread(ctx, workspace, attempt); err != nil {
				return ScaleSnapshot{}, err
			}
			continue
		}
		if err != nil {
			_ = tx.Rollback()
			return ScaleSnapshot{}, err
		}
		result := ScaleSnapshot{Data: data, Revision: strconv.FormatInt(stamp.revision, 10)}
		if !projectsManifest {
			result.Versions = map[string]map[string]string{"projects": {}, "initiatives": {}}
		}
		if s.db.journalReady.Load() {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				_ = tx.Rollback()
				return ScaleSnapshot{}, err
			}
			if projectsManifest {
				_ = tx.Rollback()
				return result, ctx.Err()
			}
			rows, err := tx.QueryContext(ctx, `SELECT field,record_key,version FROM record_versions WHERE workspace_key=? AND deleted=0 AND field IN ('projects','initiatives')`, workspace)
			if err != nil {
				_ = tx.Rollback()
				return ScaleSnapshot{}, err
			}
			for rows.Next() {
				var kind, id string
				var version int64
				if err = rows.Scan(&kind, &id, &version); err != nil {
					break
				}
				result.Versions[kind][id] = strconv.FormatInt(version, 10)
			}
			if err == nil {
				err = rows.Err()
			}
			_ = rows.Close()
			if err != nil {
				_ = tx.Rollback()
				return ScaleSnapshot{}, err
			}
		}
		_ = tx.Rollback()
		return result, nil
	}
}

// ScaleMetadata preserves the established viewer projection while copying
// list inputs before bodies. Global ordering and hierarchy aggregates still
// scan summaries; they never copy unrelated descriptions or update histories.
func (s *SQLiteStore) ScaleMetadata(ctx context.Context, workspace, principal string, unfiltered bool) (domain.Bootstrap, error) {
	snapshot, err := s.ReadScaleSnapshot(ctx, workspace, principal, unfiltered)
	return snapshot.Data, err
}

func (s *SQLiteStore) scaleMetadataAt(ctx context.Context, workspace, principal string, unfiltered bool, tx *sqlTx, stamp copyStamp, epoch string, projectsManifest bool) (domain.Bootstrap, error) {
	const projectsLimit = (projectsManifestMaxWork - snapshotFixedWork) / 2 / snapshotHeaderBaseWork
	// Past the header budget the projects manifest keeps only the projects
	// its other collections reference (projects_manifest_references.go).
	var defaults []string
	if projectsManifest {
		s.mu.RLock()
		over := len(s.workspaces[workspace].Projects) > projectsLimit
		s.mu.RUnlock()
		if over {
			var err error
			if defaults, err = teamDefaultFavoriteProjects(ctx, tx, workspace); err != nil {
				return domain.Bootstrap{}, err
			}
		}
	}
	s.mu.RLock()
	source, ok := s.workspaces[workspace]
	known, exact := s.copyRevisionLocked(workspace)
	current := ok && exact && known.workspaceID == stamp.workspaceID && known.revision == stamp.revision
	var data domain.Bootstrap
	if current {
		if projectsManifest && len(source.Projects) > projectsLimit {
			if defaults == nil {
				// The directory grew past the budget after the check above.
				s.mu.RUnlock()
				return data, ErrScaleSnapshotLimit
			}
			source.Projects = referencedProjects(source.Projects, projectsManifestReferences(&source, defaults))
		}
		data = scaleSnapshotInputs(source, projectsManifest)
	}
	s.mu.RUnlock()
	if !current {
		if epoch == "" {
			return domain.Bootstrap{}, ErrResourceAccessChanged
		}
		recovered, err := s.legacyProjectMetadataAt(ctx, tx, workspace)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		if projectsManifest && len(recovered.Projects) > projectsLimit {
			if defaults == nil {
				if defaults, err = teamDefaultFavoriteProjects(ctx, tx, workspace); err != nil {
					return domain.Bootstrap{}, err
				}
			}
			recovered.Projects = referencedProjects(recovered.Projects, projectsManifestReferences(&recovered, defaults))
		}
		normalizeStoredMetadata(&recovered)
		data = scaleSnapshotInputs(recovered, projectsManifest)
	}
	normalizeStoredMetadata(&data)
	if unfiltered {
		data.ViewerRole = "admin"
		return data, nil
	}
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{s.db, workspace, tx, data})
	return s.PagedWorkspaceMetadata(ctx, workspace, principal)
}

func (s *SQLiteStore) legacyProjectMetadataAt(ctx context.Context, tx *sqlTx, workspace string) (domain.Bootstrap, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		return domain.Bootstrap{}, err
	}
	if len(raw) > s.maxStateBytes {
		return domain.Bootstrap{}, fmt.Errorf("workspace state exceeds %d bytes", s.maxStateBytes)
	}
	ctx = context.WithValue(ctx, metadataRecordScopeKey{}, nil)
	return s.decodeWorkspaceMetadata(ctx, workspace, raw, tx)
}

func scaleSnapshotInputs(source domain.Bootstrap, projectsManifest bool) domain.Bootstrap {
	fields := []string{"teams", "teamSettings", "cycleSettings", "workspaceSettings", "userSettings", "settings", "labels", "labelGroups", "projectStatuses", "projectTemplates", "projectRelations", "initiativeRelations", "projects", "initiatives", "projectUpdates", "initiativeUpdates", "savedViews", "favorites", "favoriteFolders", "subscriptions", "agentSkills", "customers", "customerStatuses", "customerTiers", "customerRequests", "cycles", "documents", "releases", "releasePipelines", "reviews"}
	if projectsManifest {
		fields = slices.DeleteFunc(fields, omittedFromProjectsManifest)
		source.Projects = selectSnapshotHeaders(source.Projects, projectsManifestProjectFields)
		source.Initiatives = selectSnapshotHeaders(source.Initiatives, projectsManifestInitiativeFields)
	} else {
		source = scaleSnapshotQueryInputs(source)
	}
	source.Documents = slices.Clone(source.Documents)
	for i := range source.Documents {
		item := &source.Documents[i]
		item.Content = ""
		item.ContentState = ""
		item.ContentData = nil
		item.Revisions = nil
	}
	data := metadataFieldSnapshot(source, fields)
	directory := cloneBootstrap(domain.Bootstrap{Users: source.Users, Members: source.Members, TeamMembers: source.TeamMembers, Invitations: source.Invitations})
	data.Users, data.Members, data.TeamMembers, data.Invitations = directory.Users, directory.Members, directory.TeamMembers, directory.Invitations
	return data
}

func selectSnapshotHeaders[T any](items []T, fields []string) []T {
	if items == nil {
		return nil
	}
	headers := make([]T, len(items))
	for i := range items {
		source := reflect.ValueOf(&items[i]).Elem()
		target := reflect.ValueOf(&headers[i]).Elem()
		for _, field := range fields {
			target.FieldByName(field).Set(source.FieldByName(field))
		}
	}
	return headers
}

func scaleSnapshotQueryInputs(source domain.Bootstrap) domain.Bootstrap {
	projects := make([]domain.Project, 0, len(source.Projects))
	for _, project := range source.Projects {
		projects = append(projects, ProjectListProjection(project))
	}
	source.Projects = projects
	source.Initiatives = slices.Clone(source.Initiatives)
	for i := range source.Initiatives {
		item := &source.Initiatives[i]
		item.Description = ""
		item.DescriptionHistory = nil
		item.Resources = nil
		item.Comments = nil
		item.CommentAttachments = nil
	}
	projectUpdates := make(map[string][]domain.ProjectUpdate, len(source.ProjectUpdates))
	for id, updates := range source.ProjectUpdates {
		projectUpdates[id] = []domain.ProjectUpdate{}
		if len(updates) > 0 {
			u := slices.MaxFunc(updates, func(a, b domain.ProjectUpdate) int { return a.CreatedAt.Compare(b.CreatedAt) })
			projectUpdates[id] = []domain.ProjectUpdate{{ID: u.ID, ProjectID: u.ProjectID, CreatedAt: u.CreatedAt, Health: u.Health}}
		}
	}
	source.ProjectUpdates = projectUpdates
	initiativeUpdates := make(map[string][]domain.InitiativeUpdate, len(source.InitiativeUpdates))
	for id, updates := range source.InitiativeUpdates {
		initiativeUpdates[id] = []domain.InitiativeUpdate{}
		if len(updates) > 0 {
			u := updates[0]
			initiativeUpdates[id] = []domain.InitiativeUpdate{{ID: u.ID, InitiativeID: u.InitiativeID, CreatedAt: u.CreatedAt, Health: u.Health}}
		}
	}
	source.InitiativeUpdates = initiativeUpdates
	return source
}
