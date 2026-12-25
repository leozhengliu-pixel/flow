package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"flow/api/internal/domain"
)

// ProjectDirectoryScope derives the directory and customer filters from the
// same authority that protects delivery of their results.
func (s *SQLiteStore) ProjectDirectoryScope(access AccessContext) (IssueRecordAccess, string, error) {
	if err := access.checkBinding(s); err != nil {
		return IssueRecordAccess{}, "", err
	}
	p := access.policy
	role := p.metadata.ViewerRole
	return issueAccessFromPolicy(p.metadata, p.principal, role), role, nil
}

// CountProjectPage fills an already selected page before its live access check.
func (s *SQLiteStore) CountProjectPage(ctx context.Context, access AccessContext, projects []domain.Project) error {
	if len(projects) == 0 {
		return nil
	}
	scope, _, err := s.ProjectDirectoryScope(access)
	if err != nil {
		return err
	}
	p := access.policy
	query := IssueRecordQuery{Workspace: p.workspace, Access: &scope}
	if p.selected() {
		// Keep an empty selection distinct from unrestricted team access.
		query.AllowedTeamIDs = append([]string{}, p.key.TeamIDs...)
	}
	if held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && held.database == s.db {
		if held.workspace != query.Workspace || held.reader == nil {
			return ErrResourceAccessChanged
		}
		return refreshProjectPageIssueCounts(ctx, held.reader, query, projects)
	}
	return s.RefreshProjectPageIssueCounts(ctx, query, projects)
}

// ProjectDirectoryMetadata projects the same SQL generation for team
// visibility, project filters, and page content. Bounded callers use it only
// for compatibility lookup in the cold lane.
func (s *SQLiteStore) ProjectDirectoryMetadata(ctx context.Context, workspace, principal string) (domain.Bootstrap, error) {
	if s.BoundedMetadataEnabled() {
		if !coldCapable(ctx) {
			return domain.Bootstrap{}, ErrBoundedMetadataCoverage
		}
		lane := s.metadataResidency.accessorLane()
		if err := s.metadataResidency.waitLegacyViewLane(ctx, lane, "ProjectDirectoryMetadata"); err != nil {
			return domain.Bootstrap{}, err
		}
		defer func() { <-lane }()
		return s.coldReceiver().ProjectDirectoryMetadata(ctx, workspace, principal)
	}
	if held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && held.database == s.db && held.workspace == workspace {
		return s.PagedWorkspaceMetadata(ctx, workspace, principal)
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return domain.Bootstrap{}, err
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	var data domain.Bootstrap
	if err := s.withLegacyProjectSource(ctx, tx, workspace, stamp, func(source domain.Bootstrap) error {
		data = CloneHydratedReadSnapshot(ctx, source)
		return nil
	}); err != nil {
		return domain.Bootstrap{}, err
	}
	snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx, metadata: data})
	return s.PagedWorkspaceMetadata(snapshot, workspace, principal)
}

// QueryProjectDirectoryWithAccess retains the legacy directory representation
// while invalidating an in-flight indexed read when its policy changes.
func (s *SQLiteStore) QueryProjectDirectoryWithAccess(ctx context.Context, access AccessContext, query ProjectRecordQuery) (ProjectRecordPage, error) {
	read, err := s.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
	if err != nil {
		return ProjectRecordPage{}, err
	}
	if err := s.ValidateAccess(ctx, access); err != nil {
		read.Close()
		return ProjectRecordPage{}, err
	}
	if s.BoundedMetadataEnabled() {
		if !registerMetadataOutputClose(ctx, read.Close) {
			read.Close()
			return ProjectRecordPage{}, recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
		}
	} else {
		defer read.Close()
	}
	return read.Page, nil
}

func (s *SQLiteStore) queryProjectDirectoryAdapter(ctx context.Context, query ProjectRecordQuery) (ProjectRecordPage, error) {
	// The installed legacy copy includes display normalization and live counts.
	// Keep using it until those overlays have their own indexed contracts.
	if _, installed := s.projectSnapshot(query.Workspace); installed || s.db == nil || s.db.projectSplitReads.Load() {
		return s.queryProjectDirectoryLegacy(ctx, query)
	}
	status, err := s.MetadataCatalogStatus(ctx, query.Workspace, "projects")
	if err != nil || !status.Ready {
		return s.queryProjectDirectoryLegacy(ctx, query)
	}
	candidate, candidateErr := s.readProjectDirectoryCatalog(ctx, query)
	if candidateErr == nil {
		after, statusErr := s.MetadataCatalogStatus(ctx, query.Workspace, "projects")
		if statusErr == nil && after.Revision == status.Revision && after.Ready {
			return candidate, nil
		}
	}
	return s.queryProjectDirectoryLegacy(ctx, query)
}

// Preserve the old offset token and the canonical predicates, including
// customer-only fields and null/empty team scopes. This compatibility adapter
// streams summaries; exact totals still scan matching summary rows.
func (s *SQLiteStore) readProjectDirectoryCatalog(ctx context.Context, query ProjectRecordQuery) (ProjectRecordPage, error) {
	page := ProjectRecordPage{Items: []domain.Project{}, Total: -1}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	var phase int
	var omissions int64
	if err := tx.QueryRowContext(ctx, `SELECT phase,omissions FROM metadata_catalog_collections WHERE workspace_key=? AND field='projects'`, query.Workspace).Scan(&phase, &omissions); err != nil {
		return page, err
	}
	if phase != 2 || omissions != 0 {
		return page, ErrMetadataCatalogGap
	}
	rows, err := tx.QueryContext(ctx, `SELECT summary FROM metadata_catalog WHERE workspace_key=? AND field='projects' ORDER BY collection_order,record_key`, query.Workspace)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	limit := query.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	offset, matched := decodeProjectCursor(query.Cursor), 0
	predicate := query
	predicate.Cursor, predicate.Limit, predicate.IncludeTotal = "", 1, false
	for rows.Next() {
		var raw []byte
		var project domain.Project
		if err := rows.Scan(&raw); err != nil {
			return page, err
		}
		if err := json.Unmarshal(raw, &project); err != nil {
			return page, err
		}
		if len(filterProjectDirectory([]domain.Project{project}, predicate).Items) == 0 {
			continue
		}
		matched++
		if matched <= offset {
			continue
		}
		if len(page.Items) < limit {
			page.Items = append(page.Items, ProjectListProjection(project))
		} else {
			page.HasMore = true
			if !query.IncludeTotal {
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if query.IncludeTotal {
		page.Total = int64(matched)
	}
	if page.HasMore {
		page.NextCursor = encodeProjectCursor(offset + len(page.Items))
	}
	return page, nil
}
