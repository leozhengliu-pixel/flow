package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

// InternalProjectIDUnambiguous preserves MCP's earlier friendly-name match
// when a project is named after another project's canonical ID.
func (s *SQLiteStore) InternalProjectIDUnambiguous(access AccessContext, ref string) bool {
	if access.checkBinding(s) != nil {
		return false
	}
	p := access.policy
	s.mu.RLock()
	defer s.mu.RUnlock()
	source, ok := s.workspaces[p.workspace]
	stamp, certified := s.copyRevisionLocked(p.workspace)
	if !ok || !certified || stamp.workspaceID != p.stamp.workspaceID || stamp.revision != p.stamp.revision {
		return false
	}
	for _, project := range source.Projects {
		if !p.projectVisible(project) || !p.projectAllowed(project) || p.selected() && !slices.ContainsFunc(project.TeamIDs, p.teamAllowed) {
			continue
		}
		if strings.EqualFold(ref, project.ID) || strings.EqualFold(ref, project.Name) || strings.EqualFold(ref, project.SlugID) {
			return ref == project.ID
		}
	}
	return false
}

func internalProjectFilterMetadata(p *resourceAccessPolicy, source domain.Bootstrap) domain.Bootstrap {
	data := domain.Bootstrap{Viewer: p.metadata.Viewer, Users: source.Users}
	for _, team := range source.Teams {
		if p.teamAllowed(team.ID) {
			data.Teams = append(data.Teams, domain.Team{ID: team.ID, Name: team.Name, Key: team.Key})
		}
	}
	for _, item := range source.Initiatives {
		if p.initiativeVisible(source, item) && (!p.selected() && (p.key == nil || p.key.Actor != "app") || p.initiativeReadable(source, item)) {
			data.Initiatives = append(data.Initiatives, domain.Initiative{ID: item.ID, Name: item.Name, SlugID: item.SlugID})
		}
	}
	return data
}

// projectReadStamp certifies the data source independently of retained policy.
func (s *SQLiteStore) projectReadStamp(ctx context.Context, tx *sqlTx, access AccessContext) (copyStamp, error) {
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, access.policy.workspace)
	if err != nil {
		return stamp, err
	}
	if stamp.workspaceID != access.WorkspaceID || epoch != "" && epoch != access.AuthzEpoch {
		return stamp, ErrAuthForbidden
	}
	if epoch == "" && stamp != access.policy.stamp {
		return stamp, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return stamp, nil
}

// InternalProjectPage reads filter identities and page values from one
// generation, preserving MCP collection order and the offset cursor.
func (s *SQLiteStore) InternalProjectPage(ctx context.Context, access AccessContext, start, limit int, prepareMatch func(domain.Bootstrap) func(domain.Project) bool) ([]domain.Project, string, error) {
	if err := access.checkBinding(s); err != nil {
		return nil, "", err
	}
	p := access.policy
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	stamp, err := s.projectReadStamp(ctx, tx, access)
	if err != nil {
		return nil, "", err
	}
	read := &ResourceRead{store: s}
	owned := false
	defer func() {
		if !owned {
			read.Close()
		}
	}()
	snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: p.workspace, reader: tx})
	var items []domain.Project
	var next string
	limit = min(max(limit, 1), 250)
	if s.BoundedMetadataEnabled() {
		fields := append(slices.Clone(resourceReadCanonicalFields), "workspace", "viewer", "teams")
		if err := read.recoverSnapshotSource(snapshot, tx, p.workspace, stamp, fields); err != nil {
			return nil, "", err
		}
		items, next, err = read.internalProjectPage(snapshot, p, start, limit, prepareMatch)
	} else {
		err = s.withLegacyProjectSource(snapshot, tx, p.workspace, stamp, func(source domain.Bootstrap) error {
			items, next, err = legacyInternalProjectPage(snapshot, p, source, start, limit, prepareMatch)
			return err
		})
	}
	if err == nil {
		data := domain.Bootstrap{Projects: items}
		err = read.filterRestrictedDocumentLinks(snapshot, p, &data, nil)
	}
	if err != nil {
		return nil, "", err
	}
	if err := tx.Rollback(); err != nil {
		return nil, "", err
	}
	if err := s.ValidateAccess(ctx, access); err != nil {
		return nil, "", err
	}
	if s.BoundedMetadataEnabled() {
		owned = registerMetadataOutputClose(ctx, read.Close)
		if !owned {
			return nil, "", recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
		}
	}
	return items, next, nil
}

func (s *SQLiteStore) withLegacyProjectSource(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, selectPage func(domain.Bootstrap) error) error {
	s.mu.RLock()
	source, ok := s.workspaces[workspace]
	known, certified := s.copyRevisionLocked(workspace)
	if ok && certified && known.workspaceID == stamp.workspaceID && known.revision == stamp.revision {
		defer s.mu.RUnlock()
		return selectPage(source)
	}
	s.mu.RUnlock()
	source, err := s.legacyProjectMetadataAt(ctx, tx, workspace)
	if err != nil {
		return err
	}
	// A directory returns the actors stored on each project record.
	projects := source.Projects
	source.Projects = nil
	normalizeStoredMetadata(&source)
	source.Projects = projects
	return selectPage(source)
}

func legacyInternalProjectPage(ctx context.Context, p *resourceAccessPolicy, source domain.Bootstrap, start, limit int, prepareMatch func(domain.Bootstrap) func(domain.Project) bool) ([]domain.Project, string, error) {
	var items []domain.Project
	if source.Projects != nil {
		items = []domain.Project{}
	}
	if start < 0 {
		return items, "", nil
	}
	var match func(domain.Project) bool
	if prepareMatch != nil {
		match = prepareMatch(internalProjectFilterMetadata(p, source))
	}
	next, seen := "", 0
	for index, project := range source.Projects {
		if index%64 == 0 && ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if !p.projectAllowed(project) || p.selected() && !slices.ContainsFunc(project.TeamIDs, p.teamAllowed) {
			continue
		}
		if match != nil {
			filter := domain.Project{ID: project.ID, Name: project.Name, Summary: project.Summary, Description: project.Description, Status: project.Status, TeamIDs: project.TeamIDs, MemberIDs: project.MemberIDs, Initiatives: project.Initiatives}
			filter.TeamIDs = slices.DeleteFunc(slices.Clone(filter.TeamIDs), func(id string) bool { return !p.teamAllowed(id) })
			if p.selected() || p.key != nil && p.key.Actor == "app" {
				filter.Initiatives = slices.DeleteFunc(slices.Clone(filter.Initiatives), func(id string) bool {
					return !slices.ContainsFunc(source.Initiatives, func(item domain.Initiative) bool { return item.ID == id && p.initiativeReadable(source, item) })
				})
			}
			if !match(filter) {
				continue
			}
		}
		seen++
		if seen <= start {
			continue
		}
		if len(items) == limit {
			next = strconv.Itoa(start + limit)
			break
		}
		projected, _, err := resourceReadMetadata(p, source, "projects", project.ID)
		if err != nil {
			return nil, "", err
		}
		if len(projected.Projects) != 0 {
			items = append(items, projected.Projects[0])
		}
	}
	return items, next, ctx.Err()
}

func (r *ResourceRead) internalProjectPage(ctx context.Context, p *resourceAccessPolicy, start, limit int, prepareMatch func(domain.Bootstrap) func(domain.Project) bool) ([]domain.Project, string, error) {
	index, _, _ := metadataLogicalField("projects")
	missing, err := r.source.fields[index].isNil(ctx)
	if err != nil {
		return nil, "", err
	}
	if missing {
		return nil, "", nil
	}
	items := []domain.Project{}
	if start < 0 {
		return items, "", nil
	}
	var match func(domain.Project) bool
	var filterData domain.Bootstrap
	fields := []string{"ID", "TeamIDs"}
	if prepareMatch != nil {
		filterData, err = r.internalProjectFilterIdentities(ctx, p)
		if err != nil {
			return nil, "", err
		}
		match = prepareMatch(filterData)
		fields = append(fields, "Name", "Summary", "Description", "Status", "MemberIDs", "Initiatives")
	}
	next, seen := "", 0
	err = r.visitNative(ctx, "projects", func(_ int, node metadataLogicalNode) error {
		return r.withHeader(ctx, node, fields, func(value reflect.Value) error {
			project := value.Interface().(domain.Project)
			if !p.projectAllowed(project) || p.selected() && !slices.ContainsFunc(project.TeamIDs, p.teamAllowed) {
				return nil
			}
			if match != nil {
				project.TeamIDs = slices.DeleteFunc(project.TeamIDs, func(id string) bool { return !p.teamAllowed(id) })
				if p.selected() || p.key != nil && p.key.Actor == "app" {
					project.Initiatives = slices.DeleteFunc(project.Initiatives, func(id string) bool {
						return !slices.ContainsFunc(filterData.Initiatives, func(item domain.Initiative) bool { return item.ID == id })
					})
				}
				if !match(project) {
					return nil
				}
			}
			seen++
			if seen <= start {
				return nil
			}
			if len(items) == limit {
				next = strconv.Itoa(start + limit)
				return ErrMetadataIterationDone
			}
			body, err := r.projectDetailNode(ctx, node)
			if err != nil {
				return err
			}
			source := domain.Bootstrap{Projects: []domain.Project{body.Interface().(domain.Project)}}
			if err := r.nativeReferences(ctx, p, &source); err != nil {
				return err
			}
			projected, _, err := resourceReadMetadata(p, source, "projects", project.ID)
			if len(projected.Projects) != 0 {
				items = append(items, projected.Projects[0])
			}
			return err
		})
	})
	return items, next, err
}

func (r *ResourceRead) internalProjectFilterIdentities(ctx context.Context, p *resourceAccessPolicy) (domain.Bootstrap, error) {
	data := domain.Bootstrap{Viewer: p.metadata.Viewer}
	for _, field := range []struct {
		kind  string
		names []string
	}{
		{"teams", []string{"ID", "Name", "Key"}},
		{"users", []string{"ID", "Name", "DisplayName", "Email"}},
		{"initiatives", []string{"ID", "Name", "SlugID", "LeadTeamID", "ContributingTeamIDs", "ProjectIDs"}},
	} {
		err := r.visitNative(ctx, field.kind, func(_ int, node metadataLogicalNode) error {
			value, err := r.projectNode(ctx, node, field.names...)
			if err != nil {
				return err
			}
			switch item := value.Interface().(type) {
			case domain.Team:
				if p.teamAllowed(item.ID) {
					data.Teams = append(data.Teams, item)
				}
			case domain.User:
				data.Users = append(data.Users, item)
			case domain.Initiative:
				visible, _, readable, err := r.nativeInitiativeFlags(ctx, p, item)
				if visible && (!p.selected() && (p.key == nil || p.key.Actor != "app") || readable) {
					data.Initiatives = append(data.Initiatives, item)
				}
				return err
			}
			return nil
		})
		if err != nil {
			return domain.Bootstrap{}, err
		}
	}
	return data, nil
}
